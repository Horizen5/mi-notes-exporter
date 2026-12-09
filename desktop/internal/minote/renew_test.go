package minote

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"minotesoffline/internal/config"
)

// TestGetJSONRenewsOn401AndRetries 验证：接口返回 401 时先用 passToken 续期，
// 续完自动重试同一次请求，界面拿到的是一次成功结果而不是「登录过期」。
func TestGetJSONRenewsOn401AndRetries(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&calls, 1) == 1 {
			w.WriteHeader(http.StatusUnauthorized)
			w.Write([]byte(`{"R":401,"S":"Err","D":"https://i.mi.com/note/full/page/"}`))
			return
		}
		w.Write([]byte(`{"code":0,"data":{"entries":[]}}`))
	}))
	defer srv.Close()

	client := NewClient()
	client.SetBase(srv.URL, srv.URL)
	client.SetCookie("serviceToken", "old-token")
	var renewed int32
	client.SetRenewHook(func(ctx context.Context) error {
		atomic.AddInt32(&renewed, 1)
		client.SetCookie("serviceToken", "new-token")
		return nil
	})

	obj, _, err := client.GetJSON(context.Background(), srv.URL+"/note/full/page/", nil)
	if err != nil {
		t.Fatalf("续期后应重试成功，得到 %v", err)
	}
	if obj == nil {
		t.Fatal("重试没有返回 JSON")
	}
	if renewed != 1 {
		t.Fatalf("应该只续期一次，实际 %d", renewed)
	}
	if calls != 2 {
		t.Fatalf("应该请求两次（失败 + 重试），实际 %d", calls)
	}
}

// TestGetJSONExpiresWhenRenewRejected passToken 也换不出票时必须判过期，
// 而不是继续重试或糊一句笼统的同步失败。
func TestGetJSONExpiresWhenRenewRejected(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		w.Write([]byte(`{"R":401,"S":"Err","D":"https://i.mi.com/"}`))
	}))
	defer srv.Close()

	client := NewClient()
	client.SetBase(srv.URL, srv.URL)
	client.SetCookie("serviceToken", "dead")
	client.SetRenewHook(func(ctx context.Context) error {
		return &APIError{Stage: "serviceLogin", Status: 401, Code: "70016", Message: "登录验证失败"}
	})

	_, _, err := client.GetJSON(context.Background(), srv.URL+"/note/full/page/", nil)
	if err == nil || !IsAuthExpired(err) {
		t.Fatalf("续期被拒应判过期，得到 %v", err)
	}
}

// TestGetJSONKeepsLoginOnRenewNetworkError 续期时只是断网，不能把账号标成过期。
func TestGetJSONKeepsLoginOnRenewNetworkError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()

	client := NewClient()
	client.SetBase(srv.URL, srv.URL)
	client.SetCookie("serviceToken", "old")
	client.SetRenewHook(func(ctx context.Context) error {
		return &APIError{Stage: "network", Message: "dial tcp: timeout"}
	})

	_, _, err := client.GetJSON(context.Background(), srv.URL+"/x", nil)
	if err == nil {
		t.Fatal("应该报错")
	}
	if IsAuthExpired(err) {
		t.Fatalf("断网不该判过期：%v", err)
	}
}

// TestRenewSessionPersistsNewToken 续期链路：passToken → serviceLogin → STS →
// 新 serviceToken 加密写回配置，并清掉过期标记、留住昵称。
func TestRenewSessionPersistsNewToken(t *testing.T) {
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	defer srv.Close()

	mux.HandleFunc("/pass/serviceLogin", func(w http.ResponseWriter, r *http.Request) {
		if c, err := r.Cookie("passToken"); err != nil || c.Value != "ptoken-keep" {
			t.Errorf("续期没带 passToken：%v", err)
			w.Write([]byte(`{"code":70016,"desc":"登录验证失败"}`))
			return
		}
		if c, err := r.Cookie("deviceId"); err != nil || c.Value == "" {
			t.Errorf("续期没带固定 deviceId：%v", err)
		}
		w.Write([]byte(`{"code":0,"ssecurity":"SEC-2","location":"` + srv.URL + `/sts","userId":42}`))
	})
	mux.HandleFunc("/sts", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, srv.URL+"/sts2", http.StatusFound)
	})
	mux.HandleFunc("/sts2", func(w http.ResponseWriter, r *http.Request) {
		http.SetCookie(w, &http.Cookie{Name: "serviceToken", Value: "svc-fresh", Path: "/"})
		w.Write([]byte("ok"))
	})
	mux.HandleFunc("/pass/usersCard", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"code":0,"data":{"list":[{"miliaoNick":"林一","miliaoIcon":"https://i1.mi-img.com/a.jpg"}]}}`))
	})

	store, _ := config.NewStore(t.TempDir() + "/sync_config.json")
	if _, err := store.Commit(config.Session{
		UserID: "42", PassToken: "ptoken-keep", ServiceToken: "svc-old",
		Nickname: "林一", Expired: true, LastError: "登录凭证已过期，请点「重新登录」",
	}); err != nil {
		t.Fatal(err)
	}

	client := NewClient()
	client.SetBase(srv.URL, srv.URL)
	client.SetProfileBase(srv.URL + "/pass/usersCard?ids=")
	auth := NewAuth(client, store, nil)

	sess, err := auth.RenewSession(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if sess.ServiceToken != "svc-fresh" {
		t.Fatalf("没换到新 serviceToken：%+v", sess)
	}
	if sess.Expired || sess.LastError != "" {
		t.Fatalf("续期后应该清掉过期标记：%+v", sess)
	}
	if sess.DeviceID == "" {
		t.Fatal("deviceId 没落盘，下次续期又会当成新设备")
	}
	if sess.Nickname != "林一" {
		t.Fatalf("昵称被弄丢了：%+v", sess)
	}
	// 落盘后再读一遍，确认真的写进了加密配置
	again, _ := config.NewStore(store.Path())
	if again.Get().ServiceToken != "svc-fresh" {
		t.Fatal("serviceToken 没有写进配置文件")
	}
}

// TestFriendlyNeverLeaksRaw 界面文案必须是人话，不能出现 URL / JSON / HTTP 码。
func TestFriendlyNeverLeaksRaw(t *testing.T) {
	cases := []error{
		&APIError{Stage: "http", Status: 401, URL: "https://i.mi.com/note/full/page/?ts=1",
			Message: `{"R":401,"S":"Err","D":"https://i.mi.com/note/h5"}`},
		&APIError{Stage: "云端清单", Status: 500, Message: `<html>oops</html>`},
		errors.New(`Get "https://i.mi.com/x": dial tcp 1.2.3.4:443`),
	}
	for _, err := range cases {
		msg := Friendly(err)
		if msg == "" {
			t.Errorf("%v 没有对应文案", err)
		}
		for _, bad := range []string{"http", "HTTP", "{", "}", "<", "i.mi.com", "dial tcp"} {
			if strings.Contains(msg, bad) {
				t.Errorf("界面文案泄漏了 %q：%q", bad, msg)
			}
		}
	}
}
