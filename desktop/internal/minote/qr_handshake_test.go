package minote

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"minotesoffline/internal/config"
)

// recorder 收集 Auth 推给前端的事件名，用来断言登录闭环真的走完了。
type recorder struct {
	mu     sync.Mutex
	events []string
}

func (r *recorder) notify(ev string, _ any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, ev)
}

func (r *recorder) has(name string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, e := range r.events {
		if e == name {
			return true
		}
	}
	return false
}

// TestQRHandshakeDropsStaleCookies 复现「code=0 响应里没有 callback」这个坑：
// 服务端只要看到 passToken 就走静默登录分支，不回 callback。
// 正确的实现必须在不带任何 Cookie 的情况下握手，从而拿到 70016 + callback。
func TestQRHandshakeDropsStaleCookies(t *testing.T) {
	var mu sync.Mutex
	var handshakeCookie string
	var handshakeHits int

	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	defer srv.Close()

	mux.HandleFunc("/pass/serviceLogin", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		handshakeCookie = r.Header.Get("Cookie")
		handshakeHits++
		mu.Unlock()
		// 带票就按「已登录」直接回静默登录结果，没有 callback
		if strings.Contains(r.Header.Get("Cookie"), "passToken=") {
			w.Write([]byte(`{"code":0,"ssecurity":"SEC-X","location":"` + srv.URL + `/sts"}`))
			return
		}
		w.Write([]byte(`{"code":70016,"desc":"登录验证失败","sid":"i.mi.com",` +
			`"callback":"https://i.mi.com/sts","qs":"%3Fsid%3Di.mi.com","_sign":"sign-1"}`))
	})
	mux.HandleFunc("/longPolling/loginUrl", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("callback") == "" {
			t.Errorf("申请二维码时丢了 callback")
		}
		w.Write([]byte(`{"code":0,"qr":"` + srv.URL + `/qr.png","lp":"` + srv.URL +
			`/lp","loginUrl":"` + srv.URL + `/login"}`))
	})
	mux.HandleFunc("/qr.png", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		w.Write([]byte("\x89PNG\r\n\x1a\nfake"))
	})
	mux.HandleFunc("/lp", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"code":70020}`))
	})

	client := NewClient()
	client.SetBase(srv.URL, srv.URL)
	// jar 里留着上一次登录的票，这正是 triggering 条件
	client.SetCookie("passToken", "pt-stale")
	client.SetCookie("userId", "8816")
	client.SetCookie("serviceToken", "svc-stale")

	store, _ := config.NewStore(t.TempDir() + "/sync_config.json")
	auth := NewAuth(client, store, nil)

	info, err := auth.StartQR(context.Background())
	defer auth.StopQR()
	if err != nil {
		t.Fatalf("无 Cookie 握手应该能出二维码，得到 %v", err)
	}
	if info.Silent {
		t.Fatal("正常握手分支不该被当成静默登录")
	}
	if !info.ImageOK {
		t.Fatalf("二维码图片没拉下来：%+v", info)
	}
	mu.Lock()
	defer mu.Unlock()
	if handshakeCookie != "" {
		t.Fatalf("握手请求不该带 Cookie，实际发出：%q", handshakeCookie)
	}
	if handshakeHits != 1 {
		t.Fatalf("握手应只发生一次，实际 %d 次", handshakeHits)
	}
}

// TestStartQRSilentLoginPassthrough 服务端直接回 code=0 + location + ssecurity
// （没有 callback）时，必须就地换票完成登录，而不是报「响应里没有 callback」。
func TestStartQRSilentLoginPassthrough(t *testing.T) {
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	defer srv.Close()

	mux.HandleFunc("/pass/serviceLogin", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"code":0,"ssecurity":"SEC-SILENT","nonce":"1700000000000",` +
			`"location":"` + srv.URL + `/sts","userId":42}`))
	})
	mux.HandleFunc("/sts", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("clientSign") == "" {
			t.Errorf("STS 首跳没带 clientSign")
		}
		http.Redirect(w, r, srv.URL+"/sts2", http.StatusFound)
	})
	mux.HandleFunc("/sts2", func(w http.ResponseWriter, r *http.Request) {
		http.SetCookie(w, &http.Cookie{Name: "serviceToken", Value: "svc-silent", Path: "/"})
		http.SetCookie(w, &http.Cookie{Name: "passToken", Value: "pt-silent", Path: "/"})
		w.Write([]byte("ok"))
	})
	mux.HandleFunc("/pass/usersCard", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"code":0,"data":{"list":[{"miliaoNick":"林一"}]}}`))
	})

	client := NewClient()
	client.SetBase(srv.URL, srv.URL)
	client.SetProfileBase(srv.URL + "/pass/usersCard?ids=")

	store, _ := config.NewStore(t.TempDir() + "/sync_config.json")
	rec := &recorder{}
	auth := NewAuth(client, store, rec.notify)

	info, err := auth.StartQR(context.Background())
	if err != nil {
		t.Fatalf("静默登录分支不该报错，得到 %v", err)
	}
	if !info.Silent {
		t.Fatalf("应该走静默登录分支：%+v", info)
	}
	if !rec.has("auth:ok") {
		t.Fatalf("静默登录没有推送 auth:ok：%v", rec.events)
	}
	saved := store.Get()
	if saved.ServiceToken != "svc-silent" {
		t.Fatalf("新 serviceToken 没落盘：%+v", saved)
	}
	if saved.UserID != "42" {
		t.Fatalf("userId 被弄丢或写成了科学计数法：%q", saved.UserID)
	}
	if saved.Expired {
		t.Fatal("登录成功后不该还是过期态")
	}
}

// TestRenewIgnoresStaleJarToken 续期时 jar 里还躺着旧 serviceToken。
// 旧代码里 followSTS 看到「jar 里有票」就直接返回，等于拿废票当新票，
// 重试必然再次 401。这里断言真的换到了新票，且 Cookie 头是显式构造的。
func TestRenewIgnoresStaleJarToken(t *testing.T) {
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	defer srv.Close()

	var gotCookie string
	mux.HandleFunc("/pass/serviceLogin", func(w http.ResponseWriter, r *http.Request) {
		gotCookie = r.Header.Get("Cookie")
		if !strings.Contains(gotCookie, "passToken=pt-keep") {
			w.Write([]byte(`{"code":70016,"desc":"登录验证失败"}`))
			return
		}
		w.Write([]byte(`{"code":0,"ssecurity":"SEC-R","nonce":"1700000000001",` +
			`"location":"` + srv.URL + `/sts","userId":6238419201}`))
	})
	mux.HandleFunc("/sts", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, srv.URL+"/sts2", http.StatusFound)
	})
	mux.HandleFunc("/sts2", func(w http.ResponseWriter, r *http.Request) {
		http.SetCookie(w, &http.Cookie{Name: "serviceToken", Value: "svc-renewed", Path: "/"})
		w.Write([]byte("ok"))
	})
	mux.HandleFunc("/pass/usersCard", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"code":0,"data":{"list":[{"miliaoNick":"林一"}]}}`))
	})

	store, _ := config.NewStore(t.TempDir() + "/sync_config.json")
	if _, err := store.Commit(config.Session{
		UserID: "6238419201", CUserID: "c-1", PassToken: "pt-keep",
		ServiceToken: "svc-stale", DeviceID: "minotes-dev-1",
		Nickname: "林一", Expired: true,
	}); err != nil {
		t.Fatal(err)
	}

	client := NewClient()
	client.SetBase(srv.URL, srv.URL)
	client.SetProfileBase(srv.URL + "/pass/usersCard?ids=")
	client.SetCookie("serviceToken", "svc-stale")
	client.SetCookie("junk", "should-not-leak")
	auth := NewAuth(client, store, nil)

	sess, err := auth.RenewSession(context.Background())
	if err != nil {
		t.Fatalf("续期不该失败：%v", err)
	}
	if sess.ServiceToken != "svc-renewed" {
		t.Fatalf("没换到新票，仍是 %q", sess.ServiceToken)
	}
	if client.Cookie("serviceToken") != "svc-renewed" {
		t.Fatalf("jar 里还是旧票：%q", client.Cookie("serviceToken"))
	}
	if strings.Contains(gotCookie, "junk=") {
		t.Fatalf("续期请求带了无关 Cookie：%q", gotCookie)
	}
	if !strings.Contains(gotCookie, "deviceId=minotes-dev-1") {
		t.Fatalf("续期没带固定 deviceId：%q", gotCookie)
	}
	if sess.Expired {
		t.Fatal("续期成功后应该清掉过期标记")
	}
}
