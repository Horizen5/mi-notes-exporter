// Package weblogin 用 WebView2 内核（Edge 应用窗口模式）完成 B 模式登录：
//
//  1. 用独立 profile 打开 https://i.mi.com/，用户正常输入账号密码 / 短信 / 滑块；
//  2. 轮询该 profile 的 Cookies 库，用 DPAPI 解出 Chromium 的 AES-256-GCM 密文；
//  3. 拿到 userId / cUserId / serviceToken / passToken 后关闭窗口，交回 Go 同步引擎。
//
// 之所以不直接嵌入 WebView2 控件：Wails v2 没有第二窗口的 CookieManager 接口，
// 而 Edge 应用窗口本身就是 WebView2 运行时，profile 与 Cookie 库完全可控，
// 对「偶发验证码 / 风控」这条兜底路径来说更稳，也不引入 CGO。
package weblogin

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	_ "modernc.org/sqlite"
)

// 需要抓的 Cookie 名称。
var wanted = []string{"userId", "cUserId", "serviceToken", "passToken", "ssecurity"}

// Login 是一个登录窗口会话。
type Login struct {
	ProfileDir string
	StartURL   string
	Timeout    time.Duration

	cmd *exec.Cmd
}

func New(profileDir string) *Login {
	return &Login{
		ProfileDir: profileDir,
		StartURL:   "https://i.mi.com/note/h5",
		Timeout:    4 * time.Minute,
	}
}

// FindEdge 找 Edge 可执行文件。
func FindEdge() string {
	candidates := []string{
		filepath.Join(os.Getenv("ProgramFiles(x86)"), "Microsoft", "Edge", "Application", "msedge.exe"),
		filepath.Join(os.Getenv("ProgramFiles"), "Microsoft", "Edge", "Application", "msedge.exe"),
		filepath.Join(os.Getenv("ProgramFiles"), "Microsoft", "EdgeCore", "msedge.exe"),
	}
	for _, c := range candidates {
		if _, err := os.Stat(c); err == nil {
			return c
		}
	}
	if p, err := exec.LookPath("msedge.exe"); err == nil {
		return p
	}
	return ""
}

// Open 启动登录窗口（不阻塞）。
func (l *Login) Open() error {
	edge := FindEdge()
	if edge == "" {
		return errors.New("没有找到 Microsoft Edge，无法打开内置登录窗口")
	}
	if err := os.MkdirAll(l.ProfileDir, 0o755); err != nil {
		return err
	}
	cleanLocks(l.ProfileDir)

	l.cmd = exec.Command(edge,
		"--app="+l.StartURL,
		"--user-data-dir="+l.ProfileDir,
		"--no-first-run",
		"--no-default-browser-check",
		"--disable-features=msEdgeTranslate,msEdgeSidebar,msEdgeCopilot",
		"--window-size=520,760",
		"--window-position=420,120",
	)
	l.cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: false}
	if err := l.cmd.Start(); err != nil {
		return fmt.Errorf("启动登录窗口失败: %w", err)
	}
	return nil
}

// Stop 是 Close 的别名，供 app 层调用。
func (l *Login) Stop() { l.Close() }

// Close 结束窗口进程树。
func (l *Login) Close() {
	if l.cmd == nil || l.cmd.Process == nil {
		return
	}
	pid := l.cmd.Process.Pid
	kill := exec.Command("taskkill", "/PID", fmt.Sprint(pid), "/T", "/F")
	kill.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000}
	_ = kill.Run()
	_ = l.cmd.Process.Kill()
	l.cmd = nil
}

func cleanLocks(dir string) {
	for _, name := range []string{"SingletonLock", "SingletonCookie", "SingletonSocket", "lockfile"} {
		_ = os.Remove(filepath.Join(dir, name))
	}
}

// Run 打开窗口并等待 Cookie 齐备，成功返回 Cookie 映射。
func (l *Login) Run(ctx context.Context) (map[string]string, error) {
	if err := l.Open(); err != nil {
		return nil, err
	}
	defer l.Close()

	deadline := time.Now().Add(l.Timeout)
	var lastErr error
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		cookies, err := l.readCookies()
		if err == nil && cookies["serviceToken"] != "" && cookies["userId"] != "" {
			return cookies, nil
		}
		if err != nil {
			lastErr = err
		}
		time.Sleep(900 * time.Millisecond)
	}
	if lastErr != nil {
		return nil, fmt.Errorf("等待登录超时：%w", lastErr)
	}
	return nil, errors.New("等待登录超时，请确认已在窗口里完成登录")
}

func (l *Login) cookieDB() (string, bool) {
	candidates := []string{
		filepath.Join(l.ProfileDir, "Default", "Network", "Cookies"),
		filepath.Join(l.ProfileDir, "Default", "Cookies"),
		filepath.Join(l.ProfileDir, "Network", "Cookies"),
	}
	for _, c := range candidates {
		if _, err := os.Stat(c); err == nil {
			return c, true
		}
	}
	return "", false
}

// LocalStateKey 取出 os_crypt.encrypted_key 并用 DPAPI 解开。
func LocalStateKey(profileDir string) ([]byte, error) {
	raw, err := os.ReadFile(filepath.Join(profileDir, "Local State"))
	if err != nil {
		return nil, fmt.Errorf("读 Local State 失败: %w", err)
	}
	// 只做最小解析，避免为一个小字段引入整包 JSON 结构
	const marker = `"encrypted_key":"`
	i := strings.Index(string(raw), marker)
	if i < 0 {
		return nil, errors.New("Local State 里没有 os_crypt.encrypted_key")
	}
	s := string(raw)[i+len(marker):]
	j := strings.Index(s, `"`)
	if j < 0 {
		return nil, errors.New("encrypted_key 字段截断")
	}
	blob, err := base64.StdEncoding.DecodeString(s[:j])
	if err != nil {
		return nil, err
	}
	blob = []byte(strings.TrimPrefix(string(blob), "DPAPI"))
	if len(blob) == 0 {
		return nil, errors.New("encrypted_key 为空")
	}
	return dpapiDecrypt(blob)
}

func dpapiDecrypt(blob []byte) ([]byte, error) {
	in := windows.DataBlob{Size: uint32(len(blob)), Data: &blob[0]}
	var out windows.DataBlob
	if err := windows.CryptUnprotectData(&in, nil, nil, 0, nil, 0, &out); err != nil {
		return nil, fmt.Errorf("DPAPI 解密失败（换用户或换机器后凭据不可用）: %w", err)
	}
	defer windows.LocalFree(windows.Handle(uintptr(unsafe.Pointer(out.Data))))
	res := make([]byte, int(out.Size))
	copy(res, unsafe.Slice((*byte)(unsafe.Pointer(out.Data)), int(out.Size)))
	return res, nil
}

func (l *Login) readCookies() (map[string]string, error) {
	dbPath, ok := l.cookieDB()
	if !ok {
		return nil, errors.New("Cookies 库还没生成")
	}
	key, err := LocalStateKey(l.ProfileDir)
	if err != nil {
		return nil, err
	}
	dsn := "file:" + filepath.ToSlash(dbPath) + "?mode=ro&_pragma=busy_timeout(1500)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	defer db.Close()

	rows, err := db.Query(`select host_key, name, value, encrypted_value from cookies
		where name in ('userId','cUserId','serviceToken','passToken','ssecurity')`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := map[string]string{}
	for rows.Next() {
		var host, name, plain string
		var enc []byte
		if err := rows.Scan(&host, &name, &plain, &enc); err != nil {
			continue
		}
		if !strings.HasSuffix(strings.TrimPrefix(host, "."), "mi.com") &&
			!strings.HasSuffix(strings.TrimPrefix(host, "."), "xiaomi.com") {
			continue
		}
		v := plain
		if v == "" && len(enc) > 0 {
			if dv, err := DecryptCookieValue(enc, key); err == nil {
				v = dv
			} else {
				continue
			}
		}
		if v != "" {
			out[name] = v
		}
	}
	return out, rows.Err()
}

// DecryptCookieValue 解 Chromium 的 encrypted_value。
// v10/v11 为 AES-256-GCM；更老的版本是 AES-256-CBC（IV 为 16 个空格）；
// v20 是 App-Bound 加密，普通进程无解，直接报错让用户走扫码登录。
func DecryptCookieValue(enc, key []byte) (string, error) {
	if len(enc) < 4 {
		return "", errors.New("密文过短")
	}
	prefix := string(enc[:3])
	switch prefix {
	case "v10", "v11":
		body := enc[3:]
		block, err := aes.NewCipher(key)
		if err != nil {
			return "", err
		}
		if gcm, err := cipher.NewGCM(block); err == nil && len(body) > 12+16 {
			nonce, ct := body[:12], body[12:]
			if pt, err := gcm.Open(nil, nonce, ct, nil); err == nil {
				return string(pt), nil
			}
		}
		// 退回 CBC 老格式
		if len(body) > 16 && len(body)%16 == 0 {
			iv := []byte("                ")
			pt := make([]byte, len(body))
			cipher.NewCBCDecrypter(block, iv).CryptBlocks(pt, body)
			if pad := int(pt[len(pt)-1]); pad >= 1 && pad <= 16 && pad <= len(pt) {
				pt = pt[:len(pt)-pad]
			}
			return strings.TrimRight(string(pt), "\x00"), nil
		}
		return "", errors.New("v10 密文解不开")
	case "v20":
		return "", errors.New("Cookie 是 v20 App-Bound 加密，本工具无法解密")
	default:
		return string(enc), nil
	}
}
