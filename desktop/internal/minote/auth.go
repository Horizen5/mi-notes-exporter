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
}

// Auth 负责 A 模式（扫码 + 纯 Go 换票）与会话生命周期。
// 长轮询协程单实例：每次 StartQR 先 cancel 上一轮，再用 seq 丢弃过期回包。
type Auth struct {
	Client *Client
	Store  *config.Store
	Notify Notifier

	mu     sync.Mutex
	cancel context.CancelFunc
	seq    int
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
func (a *Auth) StartQR(ctx context.Context) (QRInfo, error) {
	a.mu.Lock()
	a.cancelPollLocked()
	mySeq := a.seq
	a.mu.Unlock()

	qrURL, lpURL, loginURL, err := a.requestLoginURL(ctx)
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
// 未登录时这里同样返回 code=70016（登录验证失败），但 callback、qs、_sign 是齐的，
// 所以不能因为 code 非 0 就退出，只有缺 callback 才说明握手真失败。
func (a *Auth) requestLoginParams(ctx context.Context) (loginParams, error) {
	raw := withQuery(a.Client.baseAcc+PathService, map[string]string{
		"_json":   "true",
		"sid":     QRServiceID,
		"_locale": "zh_CN",
		"t":       fmt.Sprint(time.Now().UnixMilli()),
	})
	obj, resp, err := a.Client.GetJSON(ctx, raw, map[string]string{
		"Referer":          "https://i.mi.com/",
		"X-Requested-With": "XMLHttpRequest",
	})
	if err != nil {
		return loginParams{}, err
	}

	p := loginParams{
		Callback: decodeOnce(Str(obj["callback"])),
		QS:       decodeOnce(Str(obj["qs"])),
		Sign:     Str(obj["_sign"]),
		SID:      Str(obj["sid"]),
		Theme:    Str(obj["theme"]),
	}
	if p.SID == "" {
		p.SID = QRServiceID
	}
	if p.Callback == "" {
		code, msg := apiCode(obj)
		return loginParams{}, &APIError{Stage: "serviceLogin 握手", Status: resp.StatusCode,
			Code: code, Message: "响应里没有 callback，无法申请二维码（" + msg + "）", URL: raw}
	}
	if p.QS == "" {
		p.QS = "?sid=" + p.SID
	}
	return p, nil
}

// requestLoginURL 取二维码、长轮询地址与扫码落地页。
// 两步：先握手拿官方 callback/qs/_sign，再用它们申请二维码，规避 10025。
func (a *Auth) requestLoginURL(ctx context.Context) (qrURL, lpURL, loginURL string, err error) {
	p, err := a.requestLoginParams(ctx)
	if err != nil {
		return "", "", "", err
	}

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
	obj, _, err := a.Client.GetJSON(ctx, raw, map[string]string{
		"Referer": "https://account.xiaomi.com/",
	})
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
	resp, err := a.Client.Request(ctx, "GET", loginURL, nil, map[string]string{
		"Accept":  "image/avif,image/webp,image/png,image/*,*/*;q=0.8",
		"Referer": "https://account.xiaomi.com/",
	})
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
	raw := withQuery(a.Client.baseAcc+PathService, map[string]string{
		"_json":   "true",
		"sid":     QRServiceID,
		"_locale": "zh_CN",
	})
	obj, resp, err := a.Client.GetJSON(ctx, raw, map[string]string{
		"Referer":          "https://i.mi.com/",
		"X-Requested-With": "XMLHttpRequest",
		"Content-Type":     "application/x-www-form-urlencoded",
	})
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

	// clientSign = base64(sha1(nonce + ssecurity))，STS 需要的签名头
	nonce := fmt.Sprint(time.Now().UnixNano() / int64(time.Millisecond))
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
		UserID:       uid,
		CUserID:      cuid,
		ServiceToken: token,
		PassToken:    a.Client.Cookie("passToken"),
		Ssecurity:    ssecurity,
		LastSyncAt:   time.Now().Unix(),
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
		UserID:       uid,
		CUserID:      cuid,
		ServiceToken: token,
		PassToken:    a.Client.Cookie("passToken"),
		Ssecurity:    ssecurity,
		LastSyncAt:   time.Now().Unix(),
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
	cur := a.Store.Get()
	if cur.PassToken == "" {
		return cur, &APIError{Stage: "续期", Message: "本地没有 passToken，无法静默续期"}
	}
	if cur.UserID != "" {
		a.Client.SetCookie("userId", cur.UserID)
	}
	a.Client.SetCookie("passToken", cur.PassToken)
	if cur.CUserID != "" {
		a.Client.SetCookie("cUserId", cur.CUserID)
	}
	if cur.Ssecurity != "" {
		a.Client.SetCookie("ssecurity", cur.Ssecurity)
	}
	dev := cur.DeviceID
	if dev == "" {
		dev = NewDeviceID()
	}
	a.Client.SetCookie("deviceId", dev)

	fresh, err := a.Exchange(ctx)
	if err != nil {
		return cur, err
	}
	if fresh.ServiceToken == "" {
		return cur, &APIError{Stage: "续期", Message: "换票没有拿到 serviceToken"}
	}

	saved, cerr := a.Store.Patch(func(s *config.Session) {
		s.ServiceToken = fresh.ServiceToken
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
		return saved, cerr
	}
	a.Client.SetCookie("serviceToken", saved.ServiceToken)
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
		UserID:       cookies["userId"],
		CUserID:      cookies["cUserId"],
		ServiceToken: cookies["serviceToken"],
		PassToken:    cookies["passToken"],
		Ssecurity:    cookies["ssecurity"],
		LastSyncAt:   time.Now().Unix(),
		LoginMode:    "web",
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
