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

// fakeXiaomi 模拟 握手 → 二维码 → 扫码 → serviceLogin → STS 302 的完整链路。
func fakeXiaomi(t *testing.T) (*httptest.Server, *int) {
	t.Helper()
	var hits int
	var mu sync.Mutex
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	wantCallback := srv.URL + "/sts"

	mux.HandleFunc("/longPolling/loginUrl", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("sid") != "i.mi.com" {
			t.Errorf("sid 应为 i.mi.com，实际 %q", q.Get("sid"))
		}
		// 线上真实行为：callback 或 _sign 对不上就返回 10025
		if q.Get("callback") != wantCallback || q.Get("_sign") != "handshake-sign" {
			t.Errorf("申请二维码没带官方 callback/_sign：callback=%q sign=%q", q.Get("callback"), q.Get("_sign"))
			w.Write([]byte(`&&&START&&&{"code":10025,"result":"error","desc":"Callback连接不合法"}`))
			return
		}
		if q.Get("qs") != "?_json=true&sid=i.mi.com&_locale=zh_CN" {
			t.Errorf("qs 被二次编码了：%q", q.Get("qs"))
		}
		if q.Get("_qrsize") != "480" || q.Get("_json") != "true" {
			t.Errorf("_qrsize/_json 不对：%q %q", q.Get("_qrsize"), q.Get("_json"))
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]string{
			"code":     "0",
			"loginUrl": srv.URL + "/qr.png",
			"qr":       srv.URL + "/qr.png",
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
		if err != nil {
			// 第一步握手：未登录时线上返回 70016，但 callback/qs/_sign 是齐的
			w.Write([]byte(`&&&START&&&{"code":70016,"result":"error","description":"登录验证失败",` +
				`"sid":"i.mi.com","callback":"` + wantCallback + `",` +
				`"qs":"%3F_json%3Dtrue%26sid%3Di.mi.com%26_locale%3Dzh_CN","_sign":"handshake-sign"}`))
			return
		}
		if c.Value != "6238419201" {
			t.Errorf("serviceLogin 没带上正确 userId: %v", c)
		}
		w.Write([]byte(`{"code":0,"ssecurity":"SEC-1","location":"` + srv.URL + `/sts","userId":6238419201}`))
	})
	mux.HandleFunc("/sts", func(w http.ResponseWriter, r *http.Request) {
		nonce := r.Header.Get("_nonce")
		if got, want := r.URL.Query().Get("clientSign"), SignNonce("SEC-1", nonce); got == "" || got != want {
			t.Errorf("STS 首跳 clientSign 不对：got %q want %q", got, want)
		}
		http.Redirect(w, r, srv.URL+"/sts2", http.StatusFound)
	})
	mux.HandleFunc("/sts2", func(w http.ResponseWriter, r *http.Request) {
		http.SetCookie(w, &http.Cookie{Name: "serviceToken", Value: "svc-token-1", Path: "/"})
		w.Write([]byte("ok"))
	})
	mux.HandleFunc("/api/user/profile", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"data":{"nickname":"林一"}}`))
	})
	// 真实的账号资料接口：api.account.xiaomi.com/pass/usersCard?ids=<userId>
	mux.HandleFunc("/pass/usersCard", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("ids") != "6238419201" {
			t.Errorf("usersCard 的 ids 不对：%q", r.URL.Query().Get("ids"))
		}
		w.Write([]byte(`&&&START&&&{"result":"ok","code":0,"data":{"list":[{"userId":6238419201,` +
			`"miliaoNick":"林一","miliaoIcon":"https://i1.mi-img.com/a.jpg"}]}}`))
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
	client.SetProfileBase(srv.URL + "/pass/usersCard?ids=")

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
	// 固定向量：base64(sha1("nonce=123&sec"))，换实现时这条断言会立刻拦下
	if got, want := SignNonce("sec", "123"), "BAIxzFdclO9Lfvgul2UbTLVvV5Q="; got != want {
		t.Fatalf("clientSign 算法不对：got %q want %q", got, want)
	}
}

func TestDecodeOnce(t *testing.T) {
	cases := []struct{ in, want string }{
		{"", ""},
		{"?sid=i.mi.com", "?sid=i.mi.com"},
		{"%3F_json%3Dtrue%26sid%3Di.mi.com%26_locale%3Dzh_CN", "?_json=true&sid=i.mi.com&_locale=zh_CN"},
		{"https://i.mi.com/sts", "https://i.mi.com/sts"},
		{"%E4%B8%AD%E6%96%87", "中文"},
	}
	for _, c := range cases {
		if got := decodeOnce(c.in); got != c.want {
			t.Errorf("decodeOnce(%q) = %q，期望 %q", c.in, got, c.want)
		}
	}
}

func TestWithClientSign(t *testing.T) {
	got := withClientSign("https://i.mi.com/sts?d=1&sid=i.mi.com", "a/b+c=")
	if !strings.HasPrefix(got, "https://i.mi.com/sts?d=1&sid=i.mi.com&clientSign=") {
		t.Fatalf("已在查询串里的 location 拼接不对：%s", got)
	}
	if !strings.Contains(got, "clientSign=a%2Fb%2Bc%3D") {
		t.Fatalf("clientSign 未做 URL 转义：%s", got)
	}
	got2 := withClientSign("https://i.mi.com/sts", "sig")
	if got2 != "https://i.mi.com/sts?clientSign=sig" {
		t.Fatalf("无查询串的 location 拼接不对：%s", got2)
	}
}

// TestRequestLoginParamsRejectsMissingCallback 确认握手失败时报清楚，而不是继续拼一个非法 callback。
func TestRequestLoginParamsRejectsMissingCallback(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`&&&START&&&{"code":70016,"description":"登录验证失败","sid":"i.mi.com"}`))
	}))
	defer srv.Close()
	client := NewClient()
	client.SetBase(srv.URL, srv.URL)
	store, _ := config.NewStore(t.TempDir() + "/c.json")
	auth := NewAuth(client, store, nil)

	_, err := auth.requestLoginParams(context.Background())
	if err == nil {
		t.Fatal("缺 callback 应报错")
	}
	msg := err.Error()
	if !strings.Contains(msg, "callback") || !strings.Contains(msg, "70016") {
		t.Fatalf("错误信息应带上缺失字段与业务码，得到 %v", err)
	}
}

// TestExchangeFromScanUsesPollLocation 验证扫码确认后直接用下发 location 换票，
// 且首跳带上 clientSign、能从 Set-Cookie 里捞出 serviceToken。
func TestExchangeFromScanUsesPollLocation(t *testing.T) {
	var gotNonce, gotSign string
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	defer srv.Close()

	mux.HandleFunc("/sts", func(w http.ResponseWriter, r *http.Request) {
		gotNonce = r.Header.Get("_nonce")
		gotSign = r.URL.Query().Get("clientSign")
		http.SetCookie(w, &http.Cookie{Name: "serviceToken", Value: "svc-from-poll", Path: "/"})
		w.Write([]byte("ok"))
	})
	mux.HandleFunc("/api/user/profile", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"data":{"nickname":"扫码头像"}}`))
	})
	// usersCard 才是真实昵称来源，故意给一个比兜底接口更完整的资料
	mux.HandleFunc("/pass/usersCard", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"code":0,"data":{"list":[{"miliaoNick":"扫码头像","miliaoIcon":"https://i1.mi-img.com/p.jpg"}]}}`))
	})

	client := NewClient()
	client.SetBase(srv.URL, srv.URL)
	client.SetProfileBase(srv.URL + "/pass/usersCard?ids=")
	store, _ := config.NewStore(t.TempDir() + "/c.json")
	auth := NewAuth(client, store, nil)

	obj, err := DecodeJSON([]byte(`{"code":0,"userId":6238419201,"cUserId":"cuid9","passToken":"ptoken9",
		"ssecurity":"SEC-POLL","nonce":"1755000000000","location":"` + srv.URL + `/sts?d=1&sid=i.mi.com"}`))
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range map[string]string{"userId": "6238419201", "passToken": "ptoken9"} {
		client.SetCookie(k, v)
	}

	sess, err := auth.ExchangeFromScan(context.Background(), obj)
	if err != nil {
		t.Fatal(err)
	}
	if sess.ServiceToken != "svc-from-poll" {
		t.Fatalf("serviceToken 没拿到：%+v", sess)
	}
	if sess.UserID != "6238419201" || sess.CUserID != "cuid9" || sess.PassToken != "ptoken9" {
		t.Fatalf("会话字段不对：%+v", sess)
	}
	if sess.Nickname != "扫码头像" {
		t.Fatalf("昵称没补上：%+v", sess)
	}
	if gotSign == "" || gotSign != SignNonce("SEC-POLL", gotNonce) {
		t.Fatalf("首跳 clientSign 不对：%q（nonce=%q）", gotSign, gotNonce)
	}
	if gotNonce != "1755000000000" {
		t.Fatalf("没使用扫码下发的 nonce：%q", gotNonce)
	}
	if client.Cookie("ssecurity") != "SEC-POLL" {
		t.Fatalf("ssecurity 没落到 Cookie：%v", client.Cookies())
	}
}
