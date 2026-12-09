package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"time"

	"minotesoffline/internal/config"
	"minotesoffline/internal/minote"
)

// runQRProbe 打真实接口验证「两步握手 → 申请二维码」不再报 10025。
// 只发 HTTP、不建窗口、不写凭据，用完 Environment.Exit 直接退。
// 用法：MiNotesOffline_v1.13.0.exe --probe-qr
func runQRProbe() {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	dir, err := os.MkdirTemp("", "mno_probe")
	if err != nil {
		fmt.Println("FAIL 临时目录:", err)
		os.Exit(1)
	}
	defer os.RemoveAll(dir)

	store, err := config.NewStore(dir + string(os.PathSeparator) + "probe.json")
	if err != nil {
		fmt.Println("FAIL 临时凭据库:", err)
		os.Exit(1)
	}
	auth := minote.NewAuth(minote.NewClient(), store, nil)

	res, err := auth.ProbeQR(ctx)
	if b, mErr := json.MarshalIndent(res, "", "  "); mErr == nil {
		fmt.Println(string(b))
	}
	if err != nil {
		fmt.Println("FAIL 二维码申请:", err)
		os.Exit(1)
	}
	fmt.Printf("ok    callback=%s\n", res.Callback)
	fmt.Printf("ok    qs=%s\n", res.QS)
	fmt.Printf("ok    _sign=%v  sid=%s\n", res.SignOK, res.SID)
	fmt.Printf("ok    qr=%s\n", res.QR)
	fmt.Printf("ok    lp=%s\n", res.LP)
	if res.ImageBytes > 0 {
		fmt.Printf("ok    二维码图片 %d 字节\n", res.ImageBytes)
	} else {
		fmt.Println("WARN 二维码图片没取到（地址已拿到，可在界面里重试）")
	}
	fmt.Println("PASS 未出现 code=10025")
	os.Exit(0)
}
