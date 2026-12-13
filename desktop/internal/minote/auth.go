package minote

import (
	"context"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strings"
	"sync"
	"time"

	"minotesoffline/internal/config"
)

// Notifier 由 app 层注入，用于把登录状态推给前端（runtime.EventsEmit）。
type Notifier func(event string, payload any)

// QRInfo 返回给登录弹窗。
type QRInfo struct {
	Image   string `json:"image"` // data:image/png;base64,... 或空
	ImageOK bool   `json:"imageOk"`
	Login   string `json:"login"` // 扫码后手机确认用的地址（兜底展示）
	Seq     int    `json:"seq"`
	Hint    string `json:"hint"`
	Silent  bool   `json:"silent"` // 服务端直接判定通行证有效，已免扫码完成登录
}

// RefreshInterval 是 serviceToken 的预刷新阈值。
//
// i.mi.com 的业务票只有 15~30 分钟寿命，等到接口回 401 再换票，用户就会看到一次
// 「同步失败」的闪烁。这里在 12 分钟时主动换票，把过期扼杀在发生之前。
const RefreshInterval = 12 * time.Minute

// Auth 负责 A 模式（扫码 + 纯 Go 换票）与会话生命周期。
// 长轮询协程单实例：每次 StartQR 先 cancel 上一轮，再用 seq 丢弃过期回包。
type Auth struct {
	Client *Client
	Store  *config.Store
	Notify Notifier

	mu     sync.Mutex
	cancel context.CancelFunc
	seq    int

	// renewMu 串行化「换票」这件事。续期钩子、预刷新、手动验票可能同时触发，
	// 并发换票会让两三个请求互相顶掉刚拿到的票。
	renewMu sync.Mutex
}

func NewAuth(c *Client, st *config.Store, n Notifier) *Auth {
	return &Auth{Client: c, Store: st, Notify: n}
}

func (a *Auth) emit(event string, v any) {
	if a.Notify != nil {
		a.Notify(event, v)
	}
}

// cancelPollLocked 必须在持有 a.mu 时调用。
func (a *Auth) cancelPollLocked() {
	if a.cancel != nil {
		a.cancel()
		a.cancel = nil
	}
	a.seq++
}

// StartQR 生成二维码并启动单实例长轮询。
// 有两种结局：正常出二维码；或者服务端判定通行证仍然有效，直接换票登录（Silent=true）。
func (a *Auth) StartQR(ctx context.Context) (QRInfo, error) {
	a.mu.Lock()
	a.cancelPollLocked()
	mySeq := a.seq
	a.mu.Unlock()

	// 握手最多两次：若第一次被服务端静默登录（code=0 但没有 callback）而换票又失败，
	// 再握一次，此时通常回到正常的 70016 + callback，仍能把二维码出出来。
	var p loginParams
	for attempt := 0; attempt < 2; attempt++ {
		var err error
		p, err = a.requestLoginParams(ctx)
		if err != nil {
			return QRInfo{}, err
		}
		if !p.Silent {
			break
		}
		sess, serr := a.ExchangeFromScan(ctx, p.asObject())
		if serr == nil {
			sess.LoginMode = "qr"
			a.finish(mySeq, sess)
			return QRInfo{Seq: mySeq, Silent: true, Hint: "本机凭据仍然有效，已直接登录"}, nil
		}
		fmt.Printf("[auth] 静默登录换票失败（第 %d 次）：%v\n", attempt+1, serr)
		if attempt == 1 {
			return QRInfo{}, serr
		}
	}

	qrURL, lpURL, loginURL, err := a.requestLoginURL(ctx, p)
	if err != nil {
		return QRInfo{}, err
	}

	info := QRInfo{Login: loginURL, Seq: mySeq, Hint: "用小米手机扫码并在手机上确认登录"}
	// 二维码图片单独拉一次，转成 data URL，避免前端再发跨域请求
	if png, err := a.fetchQRImage(ctx, qrURL); err == nil && len(png) > 0 {
		info.Image = "data:image/png;base64," + base64.StdEncoding.EncodeToString(png)
		info.ImageOK = true
	} else if err != nil {
		info.Hint = "二维码图片拉取失败（" + err.Error() + "），可改用网页登录"
	}

	pollCtx, cancel := context.WithCancel(context.Background())
	a.mu.Lock()
	// 期间如果又有人开了新二维码，放弃这一轮
	if a.seq != mySeq {
		a.mu.Unlock()
		cancel()
		return info, nil
	}
	a.cancel = cancel
	a.mu.Unlock()

	go a.pollLoop(pollCtx, mySeq, lpURL)
	return info, nil
}

// Cancelled 供前端关弹窗时调用。
func (a *Auth) StopQR() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.cancelPollLocked()
}

func (a *Auth) isCurrent(seq int) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.seq == seq
}

// loginParams 是 serviceLogin 下发的原装参数。
// callback 与 qs 必须成对使用，自己拼一个 callback（例如直接写 https://i.mi.com/note/h5）
// 会被 longPolling/loginUrl 判为 code=10025 Callback连接不合法。
type loginParams struct {
	Callback string
	QS       string
	Sign     string
	SID      string
	Theme    string

	// Silent 表示服务端没走「未登录」分支，而是直接回了 code=0 的静默登录结果
	// （带 location / ssecurity / nonce，没有 callback）。这时不用出二维码，
	// 拿 location 直接换 serviceToken 就能完成登录闭环。
	Silent    bool
	Location  string
	Ssecurity string
	Nonce     string
	UserID    string
	CUserID   string
}

// asObject 把校验过的字段还原成 ExchangeFromScan 认识的形状。
func (p loginParams) asObject() map[string]any {
	return map[string]any{
		"location":  p.Location,
		"ssecurity": p.Ssecurity,
		"nonce":     p.Nonce,
		"userId":    p.UserID,
		"cUserId":   p.CUserID,
	}
}

// decodeOnce 把服务端下发的百分号编码还原一层。
// qs 在响应里是 %3F... 这种形式，直接塞回 url.Values 会被二次编码，
// 和签名对不上，所以先解一层再交给 query 编码器。
func decodeOnce(s string) string {
	if s == "" || !strings.Contains(s, "%") {
		return s
	}
	if d, err := url.QueryUnescape(s); err == nil && d != "" {
		return d
	}
	return s
}

// requestLoginParams 第一步握手：向 serviceLogin 要官方原装的 callback / qs / _sign。
//
// 必须走无 Cookie 请求。jar 里只要还留着旧的 passToken / userId / serviceToken，
// 小米就把这次握手当成「已登录账号在续期」，直接回 code=0（带 ssecurity、location），
// 响应里没有 callback，二维码就申请不出来。清空 Cookie 后服务端稳定回 70016 +
// 完整的 callback/qs/_sign，这才是申请二维码需要的形态。
//
// 未登录时同样返回 code=70016（登录验证失败），但 callback 是齐的，
// 所以不能因为 code 非 0 就退出，只有缺 callback 才说明握手真失败。
func (a *Auth) requestLoginParams(ctx context.Context) (loginParams, error) {
	raw := withQuery(a.Client.baseAcc+PathService, map[string]string{
		"_json":   "true",
		"sid":     QRServiceID,
		"_locale": "zh_CN",
		"t":       fmt.Sprint(time.Now().UnixMilli()),
	})
	obj, resp, err := a.Client.GetJSONOpt(ctx, raw, map[string]string{
		"Referer":          "https://i.mi.com/",
		"X-Requested-With": "XMLHttpRequest",
	}, ReqOpt{NoCookie: true})
	if err != nil {
		return loginParams{}, err
	}

	p := loginParams{
		Callback:  decodeOnce(Str(obj["callback"])),
		QS:        decodeOnce(Str(obj["qs"])),
		Sign:      Str(obj["_sign"]),
		SID:       Str(obj["sid"]),
		Theme:     Str(obj["theme"]),
		Location:  Str(obj["location"]),
		Ssecurity: Str(obj["ssecurity"]),
		Nonce:     Str(obj["nonce"]),
		UserID:    Str(obj["userId"]),
		CUserID:   Str(obj["cUserId"]),
	}
	if p.SID == "" {
		p.SID = QRServiceID
	}

	code, msg := apiCode(obj)
	// code=0 且给了 location：通行证层已认可当前账号，直接换票即可，
	// 不能让「没有 callback」把这条路堵死。
	if p.Callback == "" && code == "0" && p.Location != "" {
		p.Silent = true
		return p, nil
	}
	if p.Callback == "" {
		return loginParams{}, &APIError{Stage: "serviceLogin 握手", Status: resp.StatusCode,
			Code: code, Message: "响应里没有 callback，无法申请二维码（" + msg + "）", URL: raw}
	}
	if p.QS == "" {
		p.QS = "?sid=" + p.SID
	}
	return p, nil
}

// requestLoginURL 取二维码、长轮询地址与扫码落地页。
// 参数来自 requestLoginParams 的握手结果，申请二维码这一步同样不带任何 Cookie，
// 否则服务端可能又按「已登录」处理，返回的 lp/qr 根本扫不了。
func (a *Auth) requestLoginURL(ctx context.Context, p loginParams) (qrURL, lpURL, loginURL string, err error) {
	q := url.Values{}
	q.Set("sid", p.SID)
	q.Set("callback", p.Callback)
	q.Set("qs", p.QS)
	if p.Sign != "" {
		q.Set("_sign", p.Sign)
	}
	q.Set("_json", "true")
	q.Set("_qrsize", "480")
	q.Set("_locale", "zh_CN")
	theme := p.Theme
	if theme == "" {
		theme = "light"
	}
	q.Set("theme", theme)

	raw := a.Client.baseAcc + PathQRLogin + "?" + q.Encode()
	obj, _, err := a.Client.GetJSONOpt(ctx, raw, map[string]string{
		"Referer": "https://account.xiaomi.com/",
	}, ReqOpt{NoCookie: true})
	if err != nil {
		return "", "", "", err
	}
	if code, msg := apiCode(obj); code != "" && code != "0" {
		return "", "", "", &APIError{Stage: "二维码生成", Code: code, Message: msg, URL: raw}
	}
	qrURL = Str(obj["qr"])
	lpURL = Str(obj["lp"])
	loginURL = Str(obj["loginUrl"])
	// 少数情况下接口只给 loginUrl，那就用它当图片地址再试
	if qrURL == "" {
		qrURL = loginURL
	}
	if qrURL == "" || lpURL == "" {
		return "", "", "", &APIError{Stage: "二维码生成", Message: "响应缺少 qr / lp 字段", URL: raw}
	}
	return qrURL, lpURL, loginURL, nil
}

func (a *Auth) fetchQRImage(ctx context.Context, loginURL string) ([]byte, error) {
	resp, err := a.Client.RequestOpt(ctx, "GET", loginURL, nil, map[string]string{
		"Accept":  "image/avif,image/webp,image/png,image/*,*/*;q=0.8",
		"Referer": "https://account.xiaomi.com/",
	}, ReqOpt{NoCookie: true})
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 2<<20))
}

// pollLoop 长轮询等待手机确认。ctx 被取消即退出。
func (a *Auth) pollLoop(ctx context.Context, seq int, lpURL string) {
	deadline := time.Now().Add(4 * time.Minute)
	for time.Now().Before(deadline) {
		if ctx.Err() != nil || !a.isCurrent(seq) {
			return
		}
		obj, _, err := a.Client.GetJSON(ctx, lpURL, map[string]string{
			"Referer": "https://account.xiaomi.com/",
		})
		if err != nil {
			if ctx.Err() != nil || !a.isCurrent(seq) {
				return
			}
			var ae *APIError
			if errors.As(err, &ae) && ae.Status == 0 {
				time.Sleep(2 * time.Second) // 网络抖动，继续等
				continue
			}
			a.fail(seq, "扫码轮询失败", err)
			return
		}

		code, msg := apiCode(obj)
		switch code {
		case "", "0":
			// 未确认时小米返回 code 0 + 空 userId 或 70020 之类的等待码
		case "70020", "70021":
			time.Sleep(1200 * time.Millisecond)
			continue
		default:
			a.fail(seq, "扫码登录未完成", &APIError{Stage: "扫码轮询", Code: code, Message: msg})
			return
		}

		uid := Str(obj["userId"])
		if uid == "" || uid == "0" {
			time.Sleep(1200 * time.Millisecond)
			continue
		}

		// 手机已确认：先落 Cookie，再走 serviceLogin + STS
		a.Client.SetCookie("userId", uid)
		if v := Str(obj["cUserId"]); v != "" {
			a.Client.SetCookie("cUserId", v)
		}
		if v := Str(obj["passToken"]); v != "" {
			a.Client.SetCookie("passToken", v)
		}
		if v := Str(obj["ssecurity"]); v != "" {
			a.Client.SetCookie("ssecurity", v)
		}
		a.emit("auth:scanned", map[string]any{"userId": uid})

		sess, err := a.ExchangeFromScan(ctx, obj)
		if err != nil {
			a.fail(seq, "换票失败", err)
			return
		}
		sess.LoginMode = "qr"
		a.finish(seq, sess)
		return
	}
	a.fail(seq, "二维码已过期，请刷新", errors.New("等待手机确认超时"))
}

func (a *Auth) fail(seq int, title string, err error) {
	if !a.isCurrent(seq) {
		return
	}
	// 换票失败必须留下具体状态码与业务码，不能静默 —— 但只写日志，
	// 给界面的是 friendly 那句人话，否则弹窗里又是一片 JSON 和 URL。
	fmt.Printf("[auth] %s: %v\n", title, err)
	a.emit("auth:fail", map[string]any{
		"title": title, "message": Friendly(err), "detail": err.Error(),
	})
}

// finish 在锁内原子翻转状态、落盘并通知前端。
func (a *Auth) finish(seq int, sess config.Session) config.Session {
	a.mu.Lock()
	if a.cancel != nil {
		a.cancel()
		a.cancel = nil
	}
	a.mu.Unlock()

	sess.Expired = false
	sess.LastError = ""
	sess.UpdatedAt = time.Now().Unix()
	if sess.ServiceToken != "" {
		sess.TokenUpdatedAt = sess.UpdatedAt
	}
	saved, err := a.Store.Commit(sess)
	if err != nil {
		a.emit("auth:fail", map[string]any{
			"title": "凭据保存失败", "message": "登录成功但凭据没存进去，重启后需要重新登录",
			"detail": err.Error(),
		})
		return saved
	}
	a.emit("auth:ok", map[string]any{"session": Public(saved)})
	return saved
}

// Exchange 用已有 Cookie 走 pass/serviceLogin → STS 302，拿到 serviceToken。
// 每一步失败都带 HTTP 状态码与小米 code，绝不吞。
func (a *Auth) Exchange(ctx context.Context) (config.Session, error) {
	return a.exchange(ctx, ReqOpt{})
}

// exchange 是 Exchange 的本体。opt 让续期能用「显式构造的 Cookie 头」发请求，
// 而不是被动继承 jar —— jar 里那些票正是这次的失败来源。
func (a *Auth) exchange(ctx context.Context, opt ReqOpt) (config.Session, error) {
	raw := withQuery(a.Client.baseAcc+PathService, map[string]string{
		"_json":   "true",
		"sid":     QRServiceID,
		"_locale": "zh_CN",
	})
	obj, resp, err := a.Client.GetJSONOpt(ctx, raw, map[string]string{
		"Referer":          "https://i.mi.com/",
		"X-Requested-With": "XMLHttpRequest",
		"Content-Type":     "application/x-www-form-urlencoded",
	}, opt)
	if err != nil {
		return config.Session{}, err
	}
	if code, msg := apiCode(obj); code != "" && code != "0" {
		// 带 notificationUrl 表示小米要求人工验证（短信 / 滑块），passToken 换不动票
		if nurl := Str(obj["notificationUrl"]); nurl != "" {
			return config.Session{}, &APIError{Stage: "serviceLogin", Status: resp.StatusCode,
				Code: code, Message: "账号需要人工验证，请重新扫码或网页登录", URL: raw,
				Base: ErrNeedHumanVerify}
		}
		return config.Session{}, &APIError{Stage: "serviceLogin", Status: resp.StatusCode,
			Code: code, Message: msg, URL: raw}
	}

	location := Str(obj["location"])
	if location == "" {
		if Str(obj["notificationUrl"]) != "" {
			return config.Session{}, &APIError{Stage: "serviceLogin", Status: resp.StatusCode,
				Message: "账号需要人工验证，请重新扫码或网页登录", URL: raw,
				Base: ErrNeedHumanVerify}
		}
		return config.Session{}, &APIError{Stage: "serviceLogin", Status: resp.StatusCode,
			Message: "响应没有 location，无法进入 STS 换票", URL: raw}
	}
	ssecurity := Str(obj["ssecurity"])
	if ssecurity == "" {
		ssecurity = a.Client.Cookie("ssecurity")
	}
	a.Client.SetCookie("ssecurity", ssecurity)

	// clientSign = base64(sha1("nonce=" + nonce + "&" + ssecurity))，STS 需要的签名头。
	// 服务端下发了 nonce 就用它的，没下发（passToken 续期常见）再自己生成一个毫秒时间戳。
	nonce := Str(obj["nonce"])
	if nonce == "" {
		nonce = fmt.Sprint(time.Now().UnixNano() / int64(time.Millisecond))
	}
	clientSign := SignNonce(ssecurity, nonce)

	if err := a.followSTS(ctx, location, nonce, clientSign); err != nil {
		return config.Session{}, err
	}

	token := a.Client.Cookie("serviceToken")
	if token == "" {
		return config.Session{}, &APIError{Stage: "STS 换票", Message: "302 链路走完仍未拿到 serviceToken，可能被风控拦截"}
	}
	uid := Str(obj["userId"])
	if uid == "" {
		uid = a.Client.Cookie("userId")
	}
	cuid := Str(obj["cUserId"])
	if cuid == "" {
		cuid = a.Client.Cookie("cUserId")
	}

	sess := config.Session{
		UserID:         uid,
		CUserID:        cuid,
		ServiceToken:   token,
		PassToken:      a.Client.Cookie("passToken"),
		Ssecurity:      ssecurity,
		LastSyncAt:     time.Now().Unix(),
		TokenUpdatedAt: time.Now().Unix(),
	}
	a.fillProfile(ctx, &sess)
	return sess, nil
}

// ExchangeFromScan 优先用扫码长轮询下发的 location / nonce / ssecurity 直接换票。
// 这条链路最短：location 里已经带 u/s 等票据参数，只差 clientSign。
// 服务端没下发 location 时退回 serviceLogin 链路。
func (a *Auth) ExchangeFromScan(ctx context.Context, obj map[string]any) (config.Session, error) {
	location := Str(obj["location"])
	if location == "" {
		return a.Exchange(ctx)
	}
	nonce := Str(obj["nonce"])
	ssecurity := Str(obj["ssecurity"])
	if ssecurity == "" {
		ssecurity = a.Client.Cookie("ssecurity")
	}
	if ssecurity != "" {
		a.Client.SetCookie("ssecurity", ssecurity)
	}
	if nonce == "" {
		nonce = fmt.Sprint(time.Now().UnixNano() / int64(time.Millisecond))
	}

	if err := a.followSTS(ctx, location, nonce, SignNonce(ssecurity, nonce)); err != nil {
		return config.Session{}, err
	}
	token := a.Client.Cookie("serviceToken")
	if token == "" {
		return config.Session{}, &APIError{Stage: "STS 换票",
			Message: "扫码换票链路走完仍未拿到 serviceToken，可能被风控拦截（location=" + location + "）"}
	}

	uid := Str(obj["userId"])
	if uid == "" {
		uid = a.Client.Cookie("userId")
	}
	cuid := Str(obj["cUserId"])
	if cuid == "" {
		cuid = a.Client.Cookie("cUserId")
	}
	sess := config.Session{
		UserID:         uid,
		CUserID:        cuid,
		ServiceToken:   token,
		PassToken:      a.Client.Cookie("passToken"),
		Ssecurity:      ssecurity,
		LastSyncAt:     time.Now().Unix(),
		TokenUpdatedAt: time.Now().Unix(),
	}
	a.fillProfile(ctx, &sess)
	return sess, nil
}

// followSTS 手动跟 302：每一跳都可能追加 Cookie，serviceToken 就藏在 Set-Cookie 里。
// 首跳必须把 clientSign 拼到 location 上，这是 STS 校验的必要参数。
func (a *Auth) followSTS(ctx context.Context, location, nonce, sign string) error {
	cur := withClientSign(location, sign)
	for hop := 0; hop < 6; hop++ {
		reqURL, err := url.Parse(cur)
		if err != nil {
			return &APIError{Stage: "STS 跳转", Message: "location 不是合法 URL: " + cur}
		}
		resp, err := a.Client.Request(ctx, "GET", reqURL.String(), nil, map[string]string{
			"Referer": "https://account.xiaomi.com/",
			"_nonce":  nonce,
			"_sign":   sign,
		})
		if err != nil {
			return err
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
		resp.Body.Close()

		if a.Client.Cookie("serviceToken") != "" {
			return nil
		}
		if resp.StatusCode >= 300 && resp.StatusCode < 400 {
			next := resp.Header.Get("Location")
			if next == "" {
				return &APIError{Stage: "STS 跳转", Status: resp.StatusCode,
					Message: "3xx 响应缺少 Location", URL: reqURL.String()}
			}
			if !strings.HasPrefix(next, "http") {
				next = reqURL.Scheme + "://" + reqURL.Host + next
			}
			cur = next
			continue
		}
		// 200 但没拿到票：把最终地址、状态码和响应片段一并报出来
		return &APIError{Stage: "STS 跳转", Status: resp.StatusCode, Message: firstLine(body), URL: reqURL.String()}
	}
	return &APIError{Stage: "STS 跳转", Message: "重定向次数超过 6 次，链路异常"}
}

// withClientSign 把 clientSign 拼到 location 上；location 可能已经带查询串。
func withClientSign(location, sign string) string {
	sep := "&"
	if !strings.Contains(location, "?") {
		sep = "?"
	}
	return location + sep + "clientSign=" + url.QueryEscape(sign)
}

// SignNonce 计算 STS 的 clientSign：base64(sha1("nonce=" + nonce + "&" + ssecurity))。
func SignNonce(ssecurity, nonce string) string {
	sum := sha1.Sum([]byte("nonce=" + nonce + "&" + ssecurity))
	return base64.StdEncoding.EncodeToString(sum[:])
}

// RefreshProfile 拉真实昵称与头像。
//
// 走 usersCard：https://api.account.xiaomi.com/pass/usersCard?ids=<userId>，
// 这个接口只要 userId 就能拿到 miliaoNick / miliaoIconOrig，不依赖 serviceToken。
// 以前打的是 i.mi.com/api/user/profile，那条路返回的是登录页或空对象，
// 于是界面上永远是「用户 8816」加一个字母头像。
func (a *Auth) RefreshProfile(ctx context.Context) (nickname, avatar, userID string, err error) {
	uid := firstNonEmpty(a.Client.Cookie("userId"), a.Store.Get().UserID)
	if uid != "" {
		obj, _, e := a.Client.GetJSON(ctx, a.Client.cards+url.QueryEscape(uid), map[string]string{
			"Referer": "https://account.xiaomi.com/",
			"Accept":  "application/json, text/plain, */*",
		})
		if e == nil {
			nickname, avatar = digUsersCard(obj)
			userID = uid
		}
		err = e
	}
	// 没有设置昵称的账号，接口会把 userId 原样回填，这种「昵称」等于没有
	if nickname == uid {
		nickname = ""
	}
	if nickname != "" && avatar != "" {
		return nickname, avatar, userID, nil
	}

	// 兜底：老接口字段名不一样，能捞多少算多少
	obj, _, e2 := a.Client.GetJSON(ctx, a.Client.baseIMi+PathProfile, map[string]string{
		"Referer": "https://i.mi.com/note/h5#/",
	})
	if e2 != nil {
		if err == nil {
			err = e2
		}
		return nickname, avatar, userID, err
	}
	p := payload(obj)
	if nickname == "" {
		nickname = firstNonEmpty(Str(p["nickname"]), Str(p["userName"]), Str(p["miliaoNick"]))
	}
	if avatar == "" {
		avatar = firstNonEmpty(Str(p["icon"]), Str(p["avatarUrl"]), Str(p["avatar"]), Str(p["miliaoIcon"]))
	}
	if userID == "" {
		userID = Str(p["userId"])
	}
	if nickname == userID {
		nickname = ""
	}
	if nickname == "" && avatar == "" {
		err = errors.New("账号资料里没有昵称与头像字段")
	}
	return nickname, avatar, userID, err
}

// digUsersCard 在 usersCard 的响应里挖昵称与头像。
// 结构是 {"data":{"list":[{miliaoNick,miliaoIcon,aliasNick,userId}]}}，
// 同一账号下字段偶尔缺省，所以除了按结构取，还会递归扫一遍同名键。
func digUsersCard(obj map[string]any) (nick, icon string) {
	for _, it := range Arr(obj, "data", "list") {
		m, ok := it.(map[string]any)
		if !ok {
			continue
		}
		if nick == "" {
			nick = firstNonEmpty(Str(m["miliaoNick"]), Str(m["aliasNick"]))
		}
		if icon == "" {
			icon = firstNonEmpty(Str(m["miliaoIconOrig"]), Str(m["miliaoIcon"]))
		}
	}
	if nick != "" && icon != "" {
		return nick, icon
	}
	var walk func(v any)
	walk = func(v any) {
		switch t := v.(type) {
		case map[string]any:
			if nick == "" {
				nick = firstNonEmpty(Str(t["miliaoNick"]), Str(t["aliasNick"]))
			}
			if icon == "" {
				icon = firstNonEmpty(Str(t["miliaoIconOrig"]), Str(t["miliaoIcon"]))
			}
			for _, child := range t {
				walk(child)
			}
		case []any:
			for _, child := range t {
				walk(child)
			}
		}
	}
	walk(obj)
	return nick, icon
}

// NewDeviceID 生成一个只在本机用的固定设备号。
// 续期时一直送同一个，避免每次换票都被当成新设备而触发人工验证。
func NewDeviceID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("minotes-%d", time.Now().UnixNano())
	}
	return "minotes-" + hex.EncodeToString(b[:])
}

// RenewSession 用本地 passToken 静默换一张新 serviceToken，并加密写回配置。
//
// 调用方是 Client 的续期钩子：任何接口返回 401/403/70016 都会先走这里，
// passToken 还有效就继续用，换不出来才算真的过期。
func (a *Auth) RenewSession(ctx context.Context) (config.Session, error) {
	a.renewMu.Lock()
	defer a.renewMu.Unlock()
	return a.renewLocked(ctx)
}

// RenewServiceToken 是 RenewSession 的对外名字，语义就是「换一张业务票」。
// 预刷新与 401 拦截器走同一个入口，保证同一时刻只有一个换票流程在跑。
func (a *Auth) RenewServiceToken(ctx context.Context) (config.Session, error) {
	return a.RenewSession(ctx)
}

// EnsureFresh 是预刷新：票龄超过 RefreshInterval 就先换票再发业务请求。
//
// 检查放在锁内做第二遍，避免并发时几个协程同时判定「该刷了」而重复换票。
// 失败只返回错误，绝不在这里翻过期 —— 是否真过期由 401 拦截器和验票决定。
func (a *Auth) EnsureFresh(ctx context.Context) error {
	cur := a.Store.Get()
	if cur.PassToken == "" || cur.ServiceToken == "" || cur.Expired {
		return nil
	}
	if cur.TokenAge() < RefreshInterval {
		return nil
	}

	a.renewMu.Lock()
	defer a.renewMu.Unlock()
	cur = a.Store.Get()
	if cur.PassToken == "" || cur.Expired {
		return nil
	}
	if cur.TokenUpdatedAt > 0 && cur.TokenAge() < RefreshInterval {
		return nil // 等锁期间别人已经换好了
	}
	_, err := a.renewLocked(ctx)
	return err
}

// renewLocked 是换票本体，调用方必须持有 a.renewMu。
//
// 关键三点：
//  1. Cookie 头按 sync_config.json 里的 userId / cUserId / passToken / deviceId 显式构造，
//     不沿用 jar（jar 里可能混着别的账号或上一张废票）。
//  2. 换票前必须把 jar 里的旧 serviceToken 清掉。followSTS 原来的成功条件是
//     「jar 里有 serviceToken」，旧票还在就会第一跳直接返回，等于拿废票当新票。
//  3. 换到新票后立刻写回 jar 与配置，前端下一次请求用的就是它。
func (a *Auth) renewLocked(ctx context.Context) (config.Session, error) {
	cur := a.Store.Get()
	if cur.PassToken == "" {
		return cur, &APIError{Stage: "续期", Message: "本地没有 passToken，无法静默续期"}
	}
	dev := cur.DeviceID
	if dev == "" {
		dev = NewDeviceID()
	}

	// 显式 Cookie（空值不发送，避免发出 userId= 这种半截头）
	opt := ReqOpt{Cookies: map[string]string{
		"userId":    cur.UserID,
		"cUserId":   cur.CUserID,
		"passToken": cur.PassToken,
		"deviceId":  dev,
		"uLocale":   "zh_CN",
	}}

	// 顺手同步回 jar：后续 STS 跳转与同步请求都靠它
	if cur.UserID != "" {
		a.Client.SetCookie("userId", cur.UserID)
	}
	if cur.CUserID != "" {
		a.Client.SetCookie("cUserId", cur.CUserID)
	}
	a.Client.SetCookie("passToken", cur.PassToken)
	if cur.Ssecurity != "" {
		a.Client.SetCookie("ssecurity", cur.Ssecurity)
	}
	a.Client.SetCookie("deviceId", dev)
	a.Client.SetCookie("uLocale", "zh_CN")
	// 旧票先清空，换票链路才算「真的换到新票」
	a.Client.SetCookie("serviceToken", "")

	fresh, err := a.exchange(ctx, opt)
	if err != nil {
		// 换票没成功（多为断网 / 限流）：把旧票放回去，别让客户端变成「无票」状态，
		// 上层会保留登录态并等下一次再续。
		a.Client.SetCookie("serviceToken", cur.ServiceToken)
		return cur, err
	}
	if fresh.ServiceToken == "" {
		a.Client.SetCookie("serviceToken", cur.ServiceToken)
		return cur, &APIError{Stage: "续期", Message: "换票没有拿到 serviceToken"}
	}

	now := time.Now().Unix()
	saved, cerr := a.Store.Patch(func(s *config.Session) {
		s.ServiceToken = fresh.ServiceToken
		s.TokenUpdatedAt = now
		if fresh.PassToken != "" {
			s.PassToken = fresh.PassToken
		}
		if fresh.Ssecurity != "" {
			s.Ssecurity = fresh.Ssecurity
		}
		if fresh.CUserID != "" {
			s.CUserID = fresh.CUserID
		}
		if s.UserID == "" {
			s.UserID = fresh.UserID
		}
		if s.DeviceID == "" {
			s.DeviceID = dev
		}
		if fresh.Nickname != "" {
			s.Nickname = fresh.Nickname
		}
		if fresh.Avatar != "" {
			s.Avatar = fresh.Avatar
		}
		s.Expired = false
		s.LastError = ""
	})
	if cerr != nil {
		a.Client.SetCookie("serviceToken", fresh.ServiceToken)
		return saved, cerr
	}
	// 内存 jar 立即换成新票，旧票据从此不再出现在任何请求里
	a.Client.SetCookie("serviceToken", saved.ServiceToken)
	a.Client.SetCookie("deviceId", dev)
	a.emit("auth:renewed", map[string]any{"session": Public(saved)})
	return saved, nil
}

// fillProfile 尽力补昵称与头像，失败不影响登录。
func (a *Auth) fillProfile(ctx context.Context, sess *config.Session) {
	nick, avatar, uid, err := a.RefreshProfile(ctx)
	if err != nil {
		return
	}
	if nick != "" {
		sess.Nickname = nick
	}
	if avatar != "" {
		sess.Avatar = avatar
	}
	if sess.UserID == "" && uid != "" {
		sess.UserID = uid
	}
}

// AdoptCookies 供网页登录模式接管：校验必填 Cookie 后走同一套换票与落盘。
func (a *Auth) AdoptCookies(ctx context.Context, cookies map[string]string) (config.Session, error) {
	for _, need := range []string{"userId", "serviceToken"} {
		if strings.TrimSpace(cookies[need]) == "" {
			return config.Session{}, &APIError{Stage: "网页登录", Message: "浏览器 Cookie 里没有 " + need + "，请确认已完成登录"}
		}
	}
	for k, v := range cookies {
		a.Client.SetCookie(k, v)
	}
	a.mu.Lock()
	a.cancelPollLocked()
	seq := a.seq
	a.mu.Unlock()

	sess := config.Session{
		UserID:         cookies["userId"],
		CUserID:        cookies["cUserId"],
		ServiceToken:   cookies["serviceToken"],
		PassToken:      cookies["passToken"],
		Ssecurity:      cookies["ssecurity"],
		LastSyncAt:     time.Now().Unix(),
		TokenUpdatedAt: time.Now().Unix(),
		LoginMode:      "web",
	}
	a.fillProfile(ctx, &sess)
	return a.finish(seq, sess), nil
}

// Verify 启动自检：只发一次轻量请求。
// 返回 (有效, 是否判定过期, 错误)。网络错误不算过期，保留凭据。
func (a *Auth) Verify(ctx context.Context) (bool, bool, error) {
	sess := a.Store.Get()
	if !sess.Valid() {
		return false, false, nil
	}
	url := withQuery(a.Client.baseIMi+PathIndex, map[string]string{
		"ts": fmt.Sprint(time.Now().UnixMilli()), "limit": "1", "syncTag": "",
	})
	obj, resp, err := a.Client.GetJSON(ctx, url, map[string]string{
		"Referer": "https://i.mi.com/note/h5#/",
	})
	if err != nil {
		if IsAuthExpired(err) {
			return false, true, err
		}
		return false, false, err // 断网等：不误判
	}
	code, msg := apiCode(obj)
	if code == "70016" || code == "-104" {
		return false, true, &APIError{Stage: "验票", Status: resp.StatusCode, Code: code, Message: msg}
	}
	if code != "" && code != "0" {
		// 其它业务码不代表登录失效，但要把错误带出去
		return false, false, &APIError{Stage: "验票", Status: resp.StatusCode, Code: code, Message: msg}
	}
	return true, false, nil
}

// PublicSession 是给前端的安全视图（不含 serviceToken）。
type PublicSession struct {
	LoggedIn   bool   `json:"loggedIn"`
	UserID     string `json:"userId"`
	Nickname   string `json:"nickname"`
	Avatar     string `json:"avatar"`
	Expired    bool   `json:"expired"`
	LastError  string `json:"lastError"`
	LastSyncAt int64  `json:"lastSyncAt"`
	LoginMode  string `json:"loginMode"`
}

func Public(s config.Session) PublicSession {
	return PublicSession{
		LoggedIn:   s.ServiceToken != "" || s.UserID != "",
		UserID:     s.UserID,
		Nickname:   s.Nickname,
		Avatar:     s.Avatar,
		Expired:    s.Expired,
		LastError:  s.LastError,
		LastSyncAt: s.LastSyncAt,
		LoginMode:  s.LoginMode,
	}
}

// MarshalJSON 只是为了在事件里稳定输出。
func (p PublicSession) MarshalJSON() ([]byte, error) {
	type alias PublicSession
	return json.Marshal(alias(p))
}
