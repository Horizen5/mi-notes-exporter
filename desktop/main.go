package main

import (
	"embed"
	"net/http"
	"os"
	"strconv"
	"strings"

	"minotesoffline/internal/pathx"

	"github.com/wailsapp/wails/v2"
	"github.com/wailsapp/wails/v2/pkg/options"
	"github.com/wailsapp/wails/v2/pkg/options/assetserver"
	"github.com/wailsapp/wails/v2/pkg/options/windows"
)

//go:embed all:frontend/dist
var assets embed.FS

func main() {
	for i, arg := range os.Args[1:] {
		switch arg {
		case "--selftest":
			runSelfTest()
			return
		case "--probe-qr":
			runQRProbe()
			return
		case "--serve":
			port := 8899
			if i+2 < len(os.Args) {
				if n, err := strconv.Atoi(os.Args[i+2]); err == nil {
					port = n
				}
			}
			runServe(port)
			return
		case "--version":
			println("MiNotes Offline v" + appVersion)
			return
		}
	}

	app := NewApp()

	err := wails.Run(&options.App{
		Title:            "MiNotes Offline · 离线笔记工作台 v" + appVersion,
		Width:            1400,
		Height:           900,
		MinWidth:         1080,
		MinHeight:        680,
		BackgroundColour: &options.RGBA{R: 247, G: 248, B: 250, A: 1},
		AssetServer: &assetserver.Options{
			Assets:     assets,
			Middleware: app.assetsMiddleware,
		},
		Windows: &windows.Options{
			// WebView2 缓存收进数据目录，exe 同级与桌面零残留
			WebviewUserDataPath:  pathx.CurrentOrFallback().WebviewDir(),
			WebviewGpuIsDisabled: false,
		},
		OnStartup: app.startup,
		Bind:      []interface{}{app},
	})
	if err != nil {
		println("启动失败:", err.Error())
	}
}

// assetsMiddleware 把 /img/ 指到本地图片缓存、/avatar 指到头像缓存，其余交给内嵌前端。
func (a *App) assetsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/avatar" || r.URL.Path == "/avatar.jpg" {
			path := a.AvatarFile()
			if path == "" {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Cache-Control", "no-cache")
			http.ServeFile(w, r, path)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/img/") {
			name := strings.TrimPrefix(r.URL.Path, "/img/")
			if name == "" || strings.Contains(name, "..") || strings.ContainsAny(name, `\/:`) {
				http.NotFound(w, r)
				return
			}
			full := a.layout.ImagesDir()
			http.ServeFile(w, r, full+string(os.PathSeparator)+name)
			return
		}
		next.ServeHTTP(w, r)
	})
}
