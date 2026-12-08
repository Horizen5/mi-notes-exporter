package main

import (
	"context"
	"io/fs"
	"net"
	"net/http"
	"path"
	"strconv"
	"strings"
)

// runServe 起一个无窗口的本地服务，用于截图核对与前端调试（全程不弹窗）。
// 正常用户不会用到；它不会启动 WebView2，也不会创建任何窗口。
func runServe(port int) {
	app := NewApp()
	app.ctx = context.Background()

	dist, err := fs.Sub(assets, "frontend/dist")
	if err != nil {
		println("资源不可用:", err.Error())
		return
	}
	files := http.FileServer(http.FS(dist))
	static := app.assetsMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := strings.TrimPrefix(path.Clean(r.URL.Path), "/")
		if p == "" {
			p = "index.html"
		}
		if _, err := fs.Stat(dist, p); err != nil {
			p = "index.html"
		}
		if p == "index.html" && r.URL.Query().Get("mock") == "1" {
			raw, err := fs.ReadFile(dist, "index.html")
			if err != nil {
				http.Error(w, err.Error(), 500)
				return
			}
			page := strings.Replace(string(raw), "</body>",
				`<script src="/__mock.js"></script></body>`, 1)
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(page))
			return
		}
		files.ServeHTTP(w, r)
	}))

	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	println("serving on http://" + addr + "/?mock=1")
	if err := http.ListenAndServe(addr, static); err != nil {
		println("serve 失败:", err.Error())
	}
}
