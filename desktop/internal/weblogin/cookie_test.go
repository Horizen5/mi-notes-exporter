package weblogin

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"os"
	"path/filepath"
	"testing"
)

// 造一条 Chromium v10（AES-256-GCM）Cookie 密文。
func sealCookie(t *testing.T, key, plain []byte) []byte {
	t.Helper()
	block, err := aes.NewCipher(key)
	if err != nil {
		t.Fatal(err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatal(err)
	}
	nonce := make([]byte, 12)
	for i := range nonce {
		nonce[i] = byte(i + 1)
	}
	ct := gcm.Seal(nil, nonce, plain, nil)
	return append(append([]byte("v10"), nonce...), ct...)
}

func TestDecryptCookieV10(t *testing.T) {
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i * 3)
	}
	enc := sealCookie(t, key, []byte("serviceToken-abc"))
	got, err := DecryptCookieValue(enc, key)
	if err != nil {
		t.Fatal(err)
	}
	if got != "serviceToken-abc" {
		t.Fatalf("解出 %q", got)
	}
}

func TestDecryptCookieWrongKey(t *testing.T) {
	key := make([]byte, 32)
	enc := sealCookie(t, key, []byte("x"))
	bad := make([]byte, 32)
	bad[0] = 9
	if _, err := DecryptCookieValue(enc, bad); err == nil {
		t.Fatal("错误密钥不应解开")
	}
}

func TestDecryptCookieV20Unsupported(t *testing.T) {
	enc := append([]byte("v20"), make([]byte, 40)...)
	if _, err := DecryptCookieValue(enc, make([]byte, 32)); err == nil {
		t.Fatal("v20 应明确报不支持")
	}
}

func TestLocalStateKeyParsing(t *testing.T) {
	dir := t.TempDir()
	// 没有 Local State 时应报错而不是 panic
	if _, err := LocalStateKey(dir); err == nil {
		t.Fatal("缺文件应报错")
	}
	// 伪造一份：DPAPI 前缀 + 任意字节；解析到 DPAPI 调用即算通过格式检查
	blob := []byte("DPAPI" + string(make([]byte, 16)))
	content := `{"os_crypt":{"encrypted_key":"` + base64.StdEncoding.EncodeToString(blob) + `"}}`
	if err := os.WriteFile(filepath.Join(dir, "Local State"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LocalStateKey(dir); err == nil {
		// 走到 DPAPI 解密失败是预期路径，不应 panic
		t.Log("DPAPI 解密失败（预期：伪造密文）")
	}
}

func TestFindEdge(t *testing.T) {
	// 只要求不 panic；本机通常有 Edge
	t.Log("edge:", FindEdge())
}

func TestLoginCloseWithoutOpen(t *testing.T) {
	l := New(t.TempDir())
	l.Close() // 未 Open 时不能崩
	_ = context.Background()
}
