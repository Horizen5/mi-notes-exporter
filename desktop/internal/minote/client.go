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
	BaseIMi      = "https://i.mi.com"
	BaseAccount  = "https://account.xiaomi.com"
	PathIndex    = "/note/full/page/"
	PathNote     = "/note/note/%s/"
	PathNoteAlt  = "/note/detail?id=%s"
	PathImage    = "/note/note/image/%s"
	PathProfile  = "/api/user/profile"
	PathService  = "/pass/serviceLogin"
	PathQRLogin  = "/longPolling/loginUrl"
	QRServiceID  = "i.mi.com"
	DefaultUA    = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36 Edg/131.0.0.0"
	pageSize     = 200
	maxIndexPage = 200
)

// APIError 带上阶段、HTTP 状态码与小米业务码，出问题时日志能直接定位。
type APIError struct {
	Stage   string
	Status  int
	Code    string
	Message string
	URL     string
}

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

// Client 是带 Cookie 容器的小米 HTTP 客户端。
// Cookie 只按名字存（userId/cUserId/serviceToken/passToken），跨两个域共享。
type Client struct {
	hc      *http.Client
	baseIMi string
	baseAcc string

	mu      sync.RWMutex
	cookies map[string]string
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
		cookies: map[string]string{},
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

// Request 发起一次请求，自动带 Cookie 与浏览器头。
func (c *Client) Request(ctx context.Context, method, rawURL string, body io.Reader, headers map[string]string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, rawURL, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", DefaultUA)
	req.Header.Set("Accept-Language", "zh-CN,zh;q=0.9,en;q=0.8")
	req.Header.Set("Accept", "application/json, text/plain, */*")
	if h := c.CookieHeader(); h != "" {
		req.Header.Set("Cookie", h)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, &APIError{Stage: "network", Message: err.Error(), URL: rawURL}
	}
	c.absorb(resp)
	return resp, nil
}

// GetJSON 取 JSON，返回 body 与响应。
func (c *Client) GetJSON(ctx context.Context, rawURL string, headers map[string]string) (map[string]any, *http.Response, error) {
	resp, err := c.Request(ctx, http.MethodGet, rawURL, nil, headers)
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
