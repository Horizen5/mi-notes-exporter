package minote

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"minotesoffline/internal/config"
)

// newRenewServer 造一个只会换票的最小通行证服务：
// serviceLogin 回 &&&START&&& 前缀 + code 0 + ssecurity/location，
// STS 两跳后 Set-Cookie 出新的 serviceToken。
func newRenewServer(t *testing.T) (*httptest.Server, *int32) {
	t.Helper()
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	var logins int32

	mux.HandleFunc("/pass/serviceLogin", func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&logins, 1)
		if c, err := r.Cookie("passToken"); err != nil || c.Value != "pt" {
			t.Errorf("换票没带 passToken：%v", err)
		}
		if c, err := r.Cookie("uLocale"); err != nil || c.Value != "zh_CN" {
			t.Errorf("换票没带 uLocale=zh_CN：%v", err)
		}
		// 真机响应会带 &&&START&&& 前缀，解析层必须剥掉
		w.Write([]byte(`&&&START&&&{"code":0,"ssecurity":"SEC","nonce":"N1","location":"` +
			srv.URL + `/sts","userId":42}`))
	})
	mux.HandleFunc("/sts", func(w http.ResponseWriter, r *http.Request) {
		nonce := r.Header.Get("_nonce")
		sign := r.URL.Query().Get("clientSign")
		if sign == "" {
			t.Errorf("STS 首跳没带 clientSign：%s", r.URL.String())
		}
		if want := SignNonce("SEC", nonce); sign != want {
			t.Errorf("clientSign 算法不对：got %q want %q", sign, want)
		}
		http.Redirect(w, r, srv.URL+"/sts2", http.StatusFound)
	})
	mux.HandleFunc("/sts2", func(w http.ResponseWriter, r *http.Request) {
		http.SetCookie(w, &http.Cookie{Name: "serviceToken", Value: "svc-new", Path: "/"})
		w.Write([]byte("ok"))
	})
	return srv, &logins
}

// TestEnsureFreshPrefetchesStaleToken 票龄超过 12 分钟时，先换票再发业务请求。
// 第二次调用必须直接放行，不能每抓一条笔记就换一次票。
func TestEnsureFreshPrefetchesStaleToken(t *testing.T) {
	srv, logins := newRenewServer(t)
	defer srv.Close()

	store, _ := config.NewStore(t.TempDir() + "/sync_config.json")
	_, _ = store.Commit(config.Session{
		UserID: "42", PassToken: "pt", ServiceToken: "svc-old",
		TokenUpdatedAt: time.Now().Add(-13 * time.Minute).Unix(),
	})
	client := NewClient()
	client.SetBase(srv.URL, srv.URL)
	auth := NewAuth(client, store, nil)

	if err := auth.EnsureFresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	got := store.Get()
	if got.ServiceToken != "svc-new" {
		t.Fatalf("没换到新票：%+v", got)
	}
	if got.TokenUpdatedAt <= 0 {
		t.Fatal("tokenUpdatedAt 没落盘，下次预刷新又判定过期")
	}
	if client.Cookie("serviceToken") != "svc-new" {
		t.Fatal("内存 jar 没同步新票，后续请求还会用旧票")
	}

	if err := auth.EnsureFresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := atomic.LoadInt32(logins); n != 1 {
		t.Fatalf("新鲜票不该再换，serviceLogin 被调了 %d 次", n)
	}
}

// TestEnsureFreshSkipsFreshToken 票龄没到阈值时一次网络请求都不发。
func TestEnsureFreshSkipsFreshToken(t *testing.T) {
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		w.WriteHeader(500)
	}))
	defer srv.Close()

	store, _ := config.NewStore(t.TempDir() + "/sync_config.json")
	_, _ = store.Commit(config.Session{
		UserID: "42", PassToken: "pt", ServiceToken: "svc-ok", TokenUpdatedAt: time.Now().Unix(),
	})
	client := NewClient()
	client.SetBase(srv.URL, srv.URL)
	auth := NewAuth(client, store, nil)

	if err := auth.EnsureFresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := atomic.LoadInt32(&hits); n != 0 {
		t.Fatalf("票还新鲜却发了 %d 次请求", n)
	}
}

// TestRenewErrorsAreClassified 换票失败要能分清「真过期」和「网络/限流」：
// 前者必须判过期，后者绝不能把账号踢下线。
func TestRenewErrorsAreClassified(t *testing.T) {
	cases := []struct {
		name    string
		body    string
		expired bool
	}{
		{"passToken 失效", `{"code":70016,"desc":"登录验证失败"}`, true},
		{"要求人工验证", `{"code":70016,"notificationUrl":"https://account.xiaomi.com/verify"}`, true},
		{"限流", `{"code":429,"desc":"too many requests"}`, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Write([]byte(c.body))
			}))
			defer srv.Close()

			store, _ := config.NewStore(t.TempDir() + "/sync_config.json")
			_, _ = store.Commit(config.Session{UserID: "42", PassToken: "pt", ServiceToken: "svc-old"})
			client := NewClient()
			client.SetBase(srv.URL, srv.URL)
			auth := NewAuth(client, store, nil)

			_, err := auth.RenewServiceToken(context.Background())
			if err == nil {
				t.Fatal("应该返回错误")
			}
			if got := IsAuthFailure(err); got != c.expired {
				t.Fatalf("IsAuthFailure=%v want %v（err=%v）", got, c.expired, err)
			}
			// 失败时旧票必须放回 jar，客户端不能变成无票状态
			if client.Cookie("serviceToken") != "svc-old" {
				t.Fatalf("换票失败后旧票没恢复：%q", client.Cookie("serviceToken"))
			}
		})
	}
}

// TestSessionAcceptsNumericIDs 旧配置把 userId 存成数字时不能解析失败，
// 更不能出现 1.155618816e+09 这种科学计数法。
func TestSessionAcceptsNumericIDs(t *testing.T) {
	var s config.Session
	raw := `{"userId":1.155618816e+09,"cUserId":1155618816,"passToken":"pt","serviceToken":"svc"}`
	if err := json.Unmarshal([]byte(raw), &s); err != nil {
		t.Fatal(err)
	}
	if s.UserID != "1155618816" {
		t.Fatalf("userId 归一错了：%q", s.UserID)
	}
	if s.CUserID != "1155618816" {
		t.Fatalf("cUserId 归一错了：%q", s.CUserID)
	}
}

// TestCleanPlaceholder 标题、摘要里不能出现 ☺ <fileId><0/>< /> 这类原始占位符。
func TestCleanPlaceholder(t *testing.T) {
	cases := map[string]string{
		"☺ 1155618816.AVRj-x7bQ<0/></>":              "[图片]",
		"今天的记录 ☺ 1155618816.AVRj-x7bQ<0/></> 到此为止":   "今天的记录 [图片] 到此为止",
		"☺ 0123456789abcdef0123456789abcdef01234567": "[图片]",
		"<0/></>": "",
		"正常标题":    "正常标题",
	}
	for in, want := range cases {
		if got := CleanPlaceholder(in); got != want {
			t.Errorf("CleanPlaceholder(%q)=%q want %q", in, got, want)
		}
	}
	if got := CleanPlaceholder(""); got != "" {
		t.Errorf("空串应保持空，得到 %q", got)
	}
}

// TestSnippetAndPlainDropPlaceholder 摘要与检索文本都不能残留 ☺ 与 fileId。
func TestSnippetAndPlainDropPlaceholder(t *testing.T) {
	body := "第一段\n☺ 1155618816.AVRj-x7bQ<0/>< />\n第二段"
	plain := PlainText(body)
	for _, bad := range []string{"☺", "1155618816", "<0/>", "</>"} {
		if strings.Contains(plain, bad) {
			t.Fatalf("PlainText 残留 %q：%q", bad, plain)
		}
	}
	snip := Snippet(plain, body, 40)
	for _, bad := range []string{"☺", "1155618816"} {
		if strings.Contains(snip, bad) {
			t.Fatalf("Snippet 残留 %q：%q", bad, snip)
		}
	}
}

// TestClipTitle 从正文首行推出来的标题最多 36 字。
func TestClipTitle(t *testing.T) {
	long := strings.Repeat("喵", 60)
	got := ClipTitle(long, 36)
	if r := []rune(got); len(r) != 37 { // 36 字 + 省略号
		t.Fatalf("截断长度不对：%d（%q）", len(r), got)
	}
	if !strings.HasSuffix(got, "…") {
		t.Fatalf("超长标题应以省略号结尾：%q", got)
	}
	if got := ClipTitle("短标题", 36); got != "短标题" {
		t.Fatalf("短标题不该动：%q", got)
	}
}

// TestBodyToHTMLUsesLocalImageRoute 阅读器图片必须走本机 /api/images/ 路由，
// 并且带上 draggable=false（不然一拖就露出浏览器拖拽）。
func TestBodyToHTMLUsesLocalImageRoute(t *testing.T) {
	html := BodyToHTML(`<img fileid="abc"/>`, RenderOptions{Images: func(ref string) (string, bool) {
		return ref + ".jpg", true
	}})
	if !strings.Contains(html, `src="/api/images/abc.jpg"`) {
		t.Fatalf("图片没走本机路由：%s", html)
	}
	if !strings.Contains(html, `draggable="false"`) {
		t.Fatalf("图片缺少 draggable=false：%s", html)
	}
}

// TestDecodeOnceOnQuery 只是防止 encodeURIComponent 把 callback 打乱后签名对不上。
func TestDecodeOnceOnQuery(t *testing.T) {
	if got := decodeOnce(url.QueryEscape("?sid=i.mi.com&x=1")); got != "?sid=i.mi.com&x=1" {
		t.Fatalf("qs 没还原一层：%q", got)
	}
}
