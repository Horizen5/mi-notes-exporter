package minote

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func encryptPrivate(plain string, key []byte) string {
	block, _ := aes.NewCipher(key)
	data := []byte(plain)
	pad := aes.BlockSize - len(data)%aes.BlockSize
	data = append(data, bytes.Repeat([]byte{byte(pad)}, pad)...)
	out := make([]byte, len(data))
	cipher.NewCBCEncrypter(block, PrivateIV).CryptBlocks(out, data)
	// 模拟真实数据：带换行的 base64
	enc := base64.StdEncoding.EncodeToString(out)
	var sb strings.Builder
	for i, r := range enc {
		if i > 0 && i%76 == 0 {
			sb.WriteByte('\n')
		}
		sb.WriteRune(r)
	}
	return sb.String()
}

func TestDecryptPrivate(t *testing.T) {
	key := bytes.Repeat([]byte{0x11}, 32)
	plain := `<text indent="1">私密笔记正文</text>
<text indent="1">第二段</text>`
	blob := encryptPrivate(plain, key)
	got, err := DecryptPrivate(blob, key)
	if err != nil {
		t.Fatalf("解密失败: %v", err)
	}
	if got != plain {
		t.Fatalf("解出内容不一致:\n%q\n%q", got, plain)
	}
}

func TestDecryptPrivateWrongKey(t *testing.T) {
	blob := encryptPrivate("秘密内容", bytes.Repeat([]byte{1}, 32))
	if _, err := DecryptPrivate(blob, bytes.Repeat([]byte{2}, 32)); err == nil {
		t.Fatal("错误密钥不应解密成功")
	}
}

func TestDecryptPrivateGarbage(t *testing.T) {
	for _, s := range []string{"", "不是base64!!!", base64.StdEncoding.EncodeToString([]byte("short"))} {
		if _, err := DecryptPrivate(s, bytes.Repeat([]byte{3}, 32)); err == nil {
			t.Errorf("垃圾输入 %q 不应成功", s)
		}
	}
}

func TestGuessIV(t *testing.T) {
	key := bytes.Repeat([]byte{0x5a}, 32)
	var blobs []string
	for i := 0; i < 3; i++ {
		blobs = append(blobs, encryptPrivate(`<text indent="1">x</text>`+"内容", key))
	}
	iv, n := GuessIV(key, blobs)
	if len(iv) != 32 || n < 1 {
		t.Fatalf("反推 IV 失败: %q %d", iv, n)
	}
	if iv != "fc9710a048cd7a2e775396ee4280face" {
		t.Fatalf("IV 不对: %s", iv)
	}
}

func TestFindSecretFile(t *testing.T) {
	dir := t.TempDir()
	files := filepath.Join(dir, "files")
	os.MkdirAll(files, 0o755)
	os.WriteFile(filepath.Join(files, "miui_notes_secret_2"), bytes.Repeat([]byte{7}, 32), 0o644)
	os.WriteFile(filepath.Join(files, "miui_notes_secret_3"), bytes.Repeat([]byte{8}, 32), 0o644)
	got, err := FindSecretFile(dir)
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Base(got) != "miui_notes_secret_3" {
		t.Fatalf("应取排序最后一个，得到 %s", got)
	}
	key, err := ReadSecretKey(got)
	if err != nil || len(key) != 32 {
		t.Fatalf("读密钥失败: %v len=%d", err, len(key))
	}
}

func TestPKCS7(t *testing.T) {
	block, _ := aes.NewCipher(bytes.Repeat([]byte{0}, 16))
	src := []byte("123456789012345") // 15 字节，补 1
	padded := padForTest(src)
	out := make([]byte, len(padded))
	cipher.NewCBCEncrypter(block, PrivateIV).CryptBlocks(out, padded)
	back := make([]byte, len(out))
	cipher.NewCBCDecrypter(block, PrivateIV).CryptBlocks(back, out)
	got, err := pkcs7Unpad(back)
	if err != nil || string(got) != string(src) {
		t.Fatalf("unpad 失败: %v %q", err, got)
	}
	if _, err := pkcs7Unpad([]byte{1, 2, 3, 0}); err == nil {
		t.Fatal("非法填充应报错")
	}
}

func padForTest(b []byte) []byte {
	pad := 16 - len(b)%16
	return append(append([]byte{}, b...), bytes.Repeat([]byte{byte(pad)}, pad)...)
}
