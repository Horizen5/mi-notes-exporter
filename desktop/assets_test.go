package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"minotesoffline/internal/pathx"
)

// TestImageRoutes 本地图片必须能从 /api/images/ 读出来（阅读器用这个地址），
// 同时老的 /img/ 仍然可用，越权路径一律 404。
func TestImageRoutes(t *testing.T) {
	root := t.TempDir()
	imgDir := filepath.Join(root, "data", "images")
	if err := os.MkdirAll(imgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(imgDir, "pic.jpg"), []byte("jpeg-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "secret.txt"), []byte("nope"), 0o644); err != nil {
		t.Fatal(err)
	}

	app := &App{layout: pathx.At(root)}
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTeapot)
	})
	h := app.assetsMiddleware(next)

	cases := []struct {
		path string
		code int
		body string
	}{
		{"/api/images/pic.jpg", http.StatusOK, "jpeg-bytes"},
		{"/img/pic.jpg", http.StatusOK, "jpeg-bytes"},
		{"/api/images/%2e%2e%2fsecret.txt", http.StatusNotFound, ""},
		{"/api/images/nope.jpg", http.StatusNotFound, ""},
	}
	for _, c := range cases {
		req := httptest.NewRequest(http.MethodGet, c.path, nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != c.code {
			t.Errorf("%s => %d，期望 %d", c.path, rec.Code, c.code)
			continue
		}
		if c.body != "" && rec.Body.String() != c.body {
			t.Errorf("%s 返回内容不对：%q", c.path, rec.Body.String())
		}
	}
}
