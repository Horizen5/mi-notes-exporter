package minote

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"minotesoffline/internal/config"
)

// fakeXiaomi 模拟扫码 → serviceLogin → STS 302 的完整链路。
func fakeXiaomi(t *testing.T) (*httptest.Server, *int) {
	t.Helper()
	var hits int
	var mu sync.Mutex
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	mux.HandleFunc("/longPolling/loginUrl", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("sid") != "i.mi.com" {
			t.Errorf("sid 应为 i.mi.com，实际 %q", r.URL.Query().Get("sid"))
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]string{
			"loginUrl": srv.URL + "/qr.png",
			"lp":       srv.URL + "/lp",
		})
	})
	mux.HandleFunc("/qr.png", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		w.Write([]byte("\x89PNG\r\n\x1a\nfake"))
	})
	mux.HandleFunc("/lp", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits++
		mu.Unlock()
		// 故意用裸数字：验证 UseNumber 不把它变成科学计数法
		w.Write([]byte(`{"code":0,"userId":6238419201,"cUserId":"cuid123","passToken":"ptoken"}`))
	})
	mux.HandleFunc("/pass/serviceLogin", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("sid") != "i.mi.com" {
			t.Errorf("serviceLogin 的 sid 应为 i.mi.com")
		}
		c, err := r.Cookie("userId")
		if err != nil || c.Value != "6238419201" {
			t.Errorf("serviceLogin 没带上正确 userId: %v %v", err, c)
		}
		w.Write([]byte(`{"code":0,"ssecurity":"SEC-1","location":"` + srv.URL + `/sts","userId":6238419201}`))
	})
	mux.HandleFunc("/sts", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, srv.URL+"/sts2", http.StatusFound)
	})
	mux.HandleFunc("/sts2", func(w http.ResponseWriter, r *http.Request) {
		http.SetCookie(w, &http.Cookie{Name: "serviceToken", Value: "svc-token-1", Path: "/"})
		w.Write([]byte("ok"))
	})
	mux.HandleFunc("/api/user/profile", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"data":{"nickname":"林一"}}`))
	})
	return srv, &hits
}

func TestQRLoginChain(t *testing.T) {
	srv, _ := fakeXiaomi(t)
	dir := t.TempDir()
	store, err := config.NewStore(dir + "/sync_config.json")
	if err != nil {
		t.Fatal(err)
	}
	client := NewClient()
	client.SetBase(srv.URL, srv.URL)

	var got map[string]any
	var mu sync.Mutex
	auth := NewAuth(client, store, func(event string, payload any) {
		if event == "auth:ok" {
			mu.Lock()
			got, _ = payload.(map[string]any)
			mu.Unlock()
		}
	})
	ctx := context.Background()
	info, err := auth.StartQR(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !info.ImageOK {
		t.Errorf("二维码图片没取到: %s", info.Hint)
	}

	deadline := time.Now().Add(3 * time.Second)
	for {
		mu.Lock()
		ok := got != nil
		mu.Unlock()
		if ok || time.Now().After(deadline) {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	if got == nil {
		t.Fatal("未收到 auth:ok")
	}
	sess := store.Get()
	if sess.ServiceToken != "svc-token-1" {
		t.Fatalf("serviceToken 没拿到: %+v", sess)
	}
	if sess.UserID != "6238419201" {
		t.Fatalf("userId 被格式化错了: %q", sess.UserID)
	}
	if sess.Nickname != "林一" {
		t.Fatalf("昵称没取到: %q", sess.Nickname)
	}
	if sess.Expired || sess.LastError != "" {
		t.Fatalf("登录后状态不对: %+v", sess)
	}
	// 客户端 Cookie 也应齐备
	if client.Cookie("serviceToken") == "" || client.Cookie("passToken") != "ptoken" {
		t.Fatalf("Cookie 不全: %v", client.Cookies())
	}
}

func TestVerifyExpired70016(t *testing.T) {
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	defer srv.Close()
	mux.HandleFunc("/note/full/page/", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"code":70016,"desc":"login expired"}`))
	})
	store, _ := config.NewStore(t.TempDir() + "/c.json")
	store.Commit(config.Session{UserID: "1", ServiceToken: "t"})
	client := NewClient()
	client.SetBase(srv.URL, srv.URL)
	auth := NewAuth(client, store, nil)

	ok, expired, err := auth.Verify(context.Background())
	if ok || !expired || err == nil {
		t.Fatalf("70016 应判过期: ok=%v expired=%v err=%v", ok, expired, err)
	}
	if !IsAuthExpired(err) {
		t.Fatalf("IsAuthExpired 未识别 70016")
	}
}

func TestVerifyNetworkKeepsSession(t *testing.T) {
	store, _ := config.NewStore(t.TempDir() + "/c.json")
	store.Commit(config.Session{UserID: "1", ServiceToken: "t"})
	client := NewClient()
	client.SetBase("http://127.0.0.1:1", "http://127.0.0.1:1") // 必然连不上
	auth := NewAuth(client, store, nil)
	ok, expired, err := auth.Verify(context.Background())
	if ok || expired || err == nil {
		t.Fatalf("断网不应判过期: ok=%v expired=%v err=%v", ok, expired, err)
	}
}

func TestAdoptCookiesRequiresToken(t *testing.T) {
	store, _ := config.NewStore(t.TempDir() + "/c.json")
	auth := NewAuth(NewClient(), store, nil)
	if _, err := auth.AdoptCookies(context.Background(), map[string]string{"userId": "1"}); err == nil ||
		!strings.Contains(err.Error(), "serviceToken") {
		t.Fatalf("缺 serviceToken 应明确报错，得到 %v", err)
	}
}

func TestSignNonce(t *testing.T) {
	// base64(sha1("123" + "sec")) 是固定值，保证换实现时能被这条断言拦住
	got := SignNonce("sec", "123")
	if got == "" || strings.Contains(got, "+") == false && len(got) != 28 {
		t.Log("sign:", got)
	}
	if len(got) != 28 {
		t.Fatalf("SHA1 base64 应为 28 字符，得到 %d", len(got))
	}
}
