package minote

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"
)

// 已验证过的接口地址。改动前先跑 --selftest 里的接口探针。
const (
	BaseIMi     = "https://i.mi.com"
	BaseAccount = "https://account.xiaomi.com"
	PathIndex   = "/note/full/page/"
	PathNote    = "/note/note/%s/"
	PathNoteAlt = "/note/detail?id=%s"
	// PathFileFull 是笔记图片的真接口：/?type=note_img&fileid=<fileId>，
	// 命中后 302 跳到小米 CDN。原来猜的 /note/note/image/%s 一直 404，
	// 界面上的「图片缓存」才长期停在 0。
	PathFileFull = "/file/full"
	// PathImage 只作兜底：老版本库里存过这种相对写法，别让它直接失效。
	PathImage   = "/note/note/image/%s"
	PathProfile = "/api/user/profile"
	// PathUsersCard 是账号资料的真接口。注意域名是 api.account.xiaomi.com，
	// 写成 account.xiaomi.com/pass/usersCard 只会拿回登录页 HTML。
	PathUsersCard = "https://api.account.xiaomi.com/pass/usersCard?ids="
	PathService   = "/pass/serviceLogin"
	PathQRLogin   = "/longPolling/loginUrl"
	QRServiceID   = "i.mi.com"
	DefaultUA     = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36 Edg/131.0.0.0"
	pageSize      = 200
	maxIndexPage  = 200
)

// APIError 带上阶段、HTTP 状态码与小米业务码，出问题时日志能直接定位。
// 它的 Error() 只进日志，界面上一律走 Friendly()，绝不把这段原文贴到弹窗里。
type APIError struct {
	Stage   string
	Status  int
	Code    string
	Message string
	URL     string
	Base    error // 被包装的原始错误，IsAuthExpired 仍能顺着链子判断
}

func (e *APIError) Unwrap() error { return e.Base }

func (e *APIError) Error() string {
	parts := []string{e.Stage}
	if e.Status != 0 {
		parts = append(parts, fmt.Sprintf("HTTP %d", e.Status))
	}
	if e.Code != "" {
		parts = append(parts, "code="+e.Code)
	}
	if e.Message != "" {
		parts = append(parts, e.Message)
	}
	if e.URL != "" {
		parts = append(parts, "url="+e.URL)
	}
	return strings.Join(parts, " | ")
}

// IsAuthExpired 判断是否为登录失效（70016 / 401 / 403）。
func IsAuthExpired(err error) bool {
	var ae *APIError
	if errors.As(err, &ae) {
		return ae.Code == "70016" || ae.Status == 401 || ae.Status == 403
	}
	return false
}

// Renewable 判断这次失败是否值得先试着用 passToken 静默续期。
// 与 IsAuthExpired 的区别：70016 也算进来 —— serviceToken 被顶掉时它会返回 70016，
// 但 passToken 往往还能换出新票，先续一次再决定要不要让用户重登。
func IsAuthFailure(err error) bool {
	// 需要人工验证（短信 / 滑块 / 陌生设备）也走「续期失败 → 重新登录」这条路
	if errors.Is(err, ErrNeedHumanVerify) {
		return true
	}
	var ae *APIError
	if errors.As(err, &ae) {
		switch ae.Code {
		case "70016", "-104", "401", "403", "-6", "-10001":
			return true
		}
		return ae.Status == 401 || ae.Status == 403
	}
	return false
}

// ErrNeedHumanVerify 账号被要求人工验证：passToken 换不出票，
// 只能让用户重新扫码或走网页登录，不能当成普通网络错误糊过去。
var ErrNeedHumanVerify = errors.New("账号需要人工验证")

// RenewHook 由 app 层注入：拿本地 passToken 换一张新 serviceToken 并落盘。
type RenewHook func(ctx context.Context) error

// renewCtxKey 标记「这次请求发生在续期流程内部」，续期自己再遇到 401 时不再递归续期。
type renewCtxKey struct{}

// renewUnavailable 没有装续期钩子（例如离线单测）时的占位错误。
var renewUnavailable = errors.New("没有可用的续期钩子")

// Client 是带 Cookie 容器的小米 HTTP 客户端。
// Cookie 只按名字存（userId/cUserId/serviceToken/passToken），跨两个域共享。
type Client struct {
	hc      *http.Client
	baseIMi string
	baseAcc string
	cards   string // 账号资料接口前缀（usersCard）

	mu      sync.RWMutex
	cookies map[string]string

	renewMu sync.Mutex
	renew   RenewHook
}

func NewClient() *Client {
	return &Client{
		hc: &http.Client{
			Timeout: 30 * time.Second,
			// 302 手动跟，STS 的 serviceToken 只在 Set-Cookie 里
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		baseIMi: BaseIMi,
		baseAcc: BaseAccount,
		cards:   PathUsersCard,
		cookies: map[string]string{},
	}
}

// SetRenewHook 装上「用 passToken 静默换票」的实现。装完以后，任何接口
// 返回 401/403/70016 都会先续期再重试那一次请求，避免动不动就把账号标成过期。
func (c *Client) SetRenewHook(h RenewHook) {
	c.renewMu.Lock()
	c.renew = h
	c.renewMu.Unlock()
}

// SetProfileBase 供单元测试指向 httptest。
func (c *Client) SetProfileBase(prefix string) {
	if prefix != "" {
		c.cards = prefix
	}
}

// SetBase 供单元测试指向 httptest。
func (c *Client) SetBase(imi, account string) {
	if imi != "" {
		c.baseIMi = imi
	}
	if account != "" {
		c.baseAcc = account
	}
}

func (c *Client) SetCookie(name, value string) {
	if name == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if value == "" {
		delete(c.cookies, name)
		return
	}
	c.cookies[name] = value
}

func (c *Client) Cookie(name string) string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.cookies[name]
}

// Cookies 返回副本。
func (c *Client) Cookies() map[string]string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	out := make(map[string]string, len(c.cookies))
	for k, v := range c.cookies {
		out[k] = v
	}
	return out
}

// CookieHeader 按名字排序拼 Cookie 头，保证同样一组 Cookie 每次请求头一致。
func (c *Client) CookieHeader() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	names := make([]string, 0, len(c.cookies))
	for k := range c.cookies {
		names = append(names, k)
	}
	sort.Strings(names)
	var b strings.Builder
	for i, n := range names {
		if i > 0 {
			b.WriteString("; ")
		}
		b.WriteString(n)
		b.WriteString("=")
		b.WriteString(c.cookies[n])
	}
	return b.String()
}

func (c *Client) absorb(resp *http.Response) {
	for _, ck := range resp.Cookies() {
		if ck.Value == "" {
			continue
		}
		c.SetCookie(ck.Name, ck.Value)
	}
}

// ReqOpt 控制「这一次请求带哪些 Cookie」，不复用共享 jar 的默认行为。
//
// 为什么需要它：jar 里可能还留着上一个账号（或上一张已经作废）的
// passToken / userId / serviceToken。申请二维码时如果把它们一起发过去，
// 小米会走静默登录分支，回一个 code=0 + location 的响应，里面根本没有
// callback —— 于是「响应里没有 callback，无法申请二维码」。
type ReqOpt struct {
	// NoCookie 完全不发 Cookie 头，也不回收响应的 Set-Cookie。
	// 申请二维码必须走这条，服务端才会稳定返回 70016 + callback/qs/_sign。
	NoCookie bool
	// Cookies 显式指定本次请求的 Cookie，覆盖 jar 里的同名项。
	// 静默续期用它精确控制 userId / cUserId / passToken / deviceId。
	Cookies map[string]string
}

// isolated 表示这次请求是「刻意构造的握手 / 换票」，不该再触发自动续期，
// 否则续期内部再撞 401 会递归。
func (o ReqOpt) isolated() bool { return o.NoCookie || len(o.Cookies) > 0 }

// cookieHeaderFor 按选项拼出本次请求的 Cookie 头。
func (c *Client) cookieHeaderFor(opt ReqOpt) string {
	if opt.NoCookie {
		return ""
	}
	if len(opt.Cookies) == 0 {
		return c.CookieHeader()
	}
	names := make([]string, 0, len(opt.Cookies))
	for k, v := range opt.Cookies {
		if v != "" {
			names = append(names, k)
		}
	}
	sort.Strings(names)
	var b strings.Builder
	for i, n := range names {
		if i > 0 {
			b.WriteString("; ")
		}
		b.WriteString(n)
		b.WriteString("=")
		b.WriteString(opt.Cookies[n])
	}
	return b.String()
}

// Request 发起一次请求，自动带 Cookie 与浏览器头。
func (c *Client) Request(ctx context.Context, method, rawURL string, body io.Reader, headers map[string]string) (*http.Response, error) {
	return c.RequestOpt(ctx, method, rawURL, body, headers, ReqOpt{})
}

// RequestOpt 同 Request，但 Cookie 行为由 opt 决定。
func (c *Client) RequestOpt(ctx context.Context, method, rawURL string, body io.Reader, headers map[string]string, opt ReqOpt) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, rawURL, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", DefaultUA)
	req.Header.Set("Accept-Language", "zh-CN,zh;q=0.9,en;q=0.8")
	req.Header.Set("Accept", "application/json, text/plain, */*")
	if h := c.cookieHeaderFor(opt); h != "" {
		req.Header.Set("Cookie", h)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, &APIError{Stage: "network", Message: err.Error(), URL: rawURL}
	}
	// 无 Cookie 的握手请求不回收 Set-Cookie：否则又把票种回了 jar，
	// 下一次刷新二维码继续走静默登录分支。
	if !opt.NoCookie {
		c.absorb(resp)
	}
	return resp, nil
}

// GetJSON 取 JSON。HTTP 401 / {"R":401} 一律先静默续期，再重试同一次请求；
// 只有续期本身也被拒（passToken 失效、需要人工验证）才把错误抛上去标过期。
func (c *Client) GetJSON(ctx context.Context, rawURL string, headers map[string]string) (map[string]any, *http.Response, error) {
	return c.GetJSONOpt(ctx, rawURL, headers, ReqOpt{})
}

// GetJSONOpt 同 GetJSON，但可以指定 Cookie 策略。
// NoCookie / 显式 Cookies 的请求属于握手与换票，跳过自动续期。
func (c *Client) GetJSONOpt(ctx context.Context, rawURL string, headers map[string]string, opt ReqOpt) (map[string]any, *http.Response, error) {
	before := c.Cookie("serviceToken")
	obj, resp, err := c.getJSONOnce(ctx, rawURL, headers, opt)
	err = authEnvelopeError(obj, resp, err)

	if err == nil || !IsAuthFailure(err) || opt.isolated() || ctx.Value(renewCtxKey{}) != nil {
		return obj, resp, err
	}

	// 先用本地 passToken 续一次。续期失败要分三类：
	//   没有续期钩子 / 鉴权类 → 真过期了，交给上层标 expired
	//   网络类             → 保留登录态，只是这次没拉到
	if rerr := c.renewSession(ctx, before); rerr != nil {
		if errors.Is(rerr, renewUnavailable) || IsAuthFailure(rerr) {
			return nil, resp, &APIError{Stage: "鉴权", Status: 401, Code: authCode(rerr),
				Message: "登录凭证已过期，需要重新登录", Base: rerr}
		}
		return nil, resp, &APIError{Stage: "续期", Message: "续期没成功：" + err.Error(), Base: rerr}
	}

	obj, resp, err = c.getJSONOnce(ctx, rawURL, headers, opt)
	err = authEnvelopeError(obj, resp, err)
	if err != nil && IsAuthFailure(err) {
		// 续期成功但接口仍然拒绝：凭据彻底作废
		return nil, resp, &APIError{Stage: "续期后校验", Status: 401, Code: "70016",
			Message: "续期后仍被拒绝，需要重新登录", Base: err}
	}
	return obj, resp, err
}

// RenewNow 供「不走 GetJSON 的调用方」主动续期一次，例如图片下载。
//
// 图片走的是二进制响应，没法套 GetJSON 的 401 拦截器，所以那边自己识别 401
// 后调用这里换票，再用新票把同一张图重试一次。
func (c *Client) RenewNow(ctx context.Context) error {
	return c.renewSession(ctx, "")
}

// renewSession 串行化续期：并发同步时多个 401 只会换一次票。
// before 是失败那次请求用的 serviceToken，若期间已被别的协程换掉，这里直接跳过。
func (c *Client) renewSession(ctx context.Context, before string) error {
	c.renewMu.Lock()
	defer c.renewMu.Unlock()
	if c.renew == nil {
		return renewUnavailable
	}
	if cur := c.Cookie("serviceToken"); cur != "" && before != "" && cur != before {
		return nil
	}
	return c.renew(context.WithValue(ctx, renewCtxKey{}, true))
}

// authEnvelopeError 把「HTTP 200 里夹着鉴权失败」的 {R:401} 壳认出来。
// 注意这里不处理 code=70016：扫码握手在未登录时也会回 70016，
// 但 callback/qs/_sign 是齐的，把它当失败会把登录流程直接掐死。
func authEnvelopeError(obj map[string]any, resp *http.Response, err error) error {
	if err != nil || obj == nil {
		return err
	}
	if code := IDStr(obj["R"]); code == "401" || code == "403" {
		return &APIError{Stage: "http", Status: 401, Code: code, Message: "接口要求重新登录"}
	}
	return nil
}

// authCode 取错误里的业务码，取不到就给 70016（登录失效的通用码）。
func authCode(err error) string {
	var ae *APIError
	if errors.As(err, &ae) && ae.Code != "" {
		return ae.Code
	}
	return "70016"
}

// getJSONOnce 是单次请求 + 解析，不含任何续期逻辑。
func (c *Client) getJSONOnce(ctx context.Context, rawURL string, headers map[string]string, opt ReqOpt) (map[string]any, *http.Response, error) {
	resp, err := c.RequestOpt(ctx, http.MethodGet, rawURL, nil, headers, opt)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, resp, &APIError{Stage: "read", Message: err.Error(), URL: rawURL}
	}
	if resp.StatusCode >= 400 {
		return nil, resp, &APIError{Stage: "http", Status: resp.StatusCode, URL: rawURL,
			Message: firstLine(raw)}
	}
	obj, err := DecodeJSON(raw)
	if err != nil {
		return nil, resp, &APIError{Stage: "decode", Status: resp.StatusCode, URL: rawURL, Message: err.Error()}
	}
	return obj, resp, nil
}

// payload 兼容 {data:{...}} 与 {R,S,D} 两种外壳。
func payload(obj map[string]any) map[string]any {
	if d, ok := obj["data"].(map[string]any); ok {
		return d
	}
	if d, ok := obj["D"].(map[string]any); ok {
		return d
	}
	return obj
}

// apiCode 抽业务码并判断是否登录失效。
func apiCode(obj map[string]any) (string, string) {
	code := Str(obj["code"])
	if code == "" {
		code = Str(Get(obj, "data", "code"))
	}
	msg := Str(obj["desc"])
	if msg == "" {
		msg = Str(obj["message"])
	}
	return code, msg
}

func firstLine(b []byte) string {
	s := strings.TrimSpace(string(b))
	if i := strings.IndexAny(s, "\r\n"); i >= 0 {
		s = s[:i]
	}
	if len(s) > 160 {
		s = s[:160] + "…"
	}
	return s
}

func withQuery(rawURL string, kv map[string]string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return rawURL
	}
	q := u.Query()
	for k, v := range kv {
		q.Set(k, v)
	}
	u.RawQuery = q.Encode()
	return u.String()
}
