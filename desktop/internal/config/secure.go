package config

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"

	"golang.org/x/sys/windows/registry"
)

// sealed 是加密文件的信封格式。
type sealed struct {
	Alg  string `json:"alg"`
	Data string `json:"data"`
}

var (
	keyOnce sync.Once
	keyVal  []byte
	keyErr  error
)

// machineKey 由本机 MachineGuid 派生，换机器无法解开，拷贝到别的电脑也不会泄露凭据。
// 不用用户密码参与，避免多一层口令输入。
func machineKey() ([]byte, error) {
	keyOnce.Do(func() {
		guid := ""
		if k, err := registry.OpenKey(registry.LOCAL_MACHINE,
			`SOFTWARE\Microsoft\Cryptography`, registry.QUERY_VALUE|registry.WOW64_64KEY); err == nil {
			if v, _, err := k.GetStringValue("MachineGuid"); err == nil {
				guid = strings.TrimSpace(v)
			}
			k.Close()
		}
		if guid == "" {
			// 极少数受限环境读不到注册表，退到机器名+用户名，仍然比明文强
			host, _ := os.Hostname()
			guid = host + "|" + os.Getenv("USERNAME")
		}
		if guid == "" {
			keyErr = errors.New("无法取得本机标识，凭据加密不可用")
			return
		}
		sum := sha256.Sum256([]byte("MiNotesOffline/v1/" + guid))
		keyVal = sum[:]
	})
	return keyVal, keyErr
}

// Seal 用 AES-256-GCM 加密任意字节，输出可直接写入 JSON 的 base64。
func Seal(plain []byte) (string, error) {
	key, err := machineKey()
	if err != nil {
		return "", err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return "", err
	}
	ct := gcm.Seal(nil, nonce, plain, []byte("MiNotesOffline"))
	return base64.StdEncoding.EncodeToString(append(nonce, ct...)), nil
}

// Open 解密 Seal 的输出。
func Open(encoded string) ([]byte, error) {
	key, err := machineKey()
	if err != nil {
		return nil, err
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(encoded))
	if err != nil {
		return nil, fmt.Errorf("密文不是合法 base64: %w", err)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	if len(raw) < gcm.NonceSize() {
		return nil, errors.New("密文长度不足")
	}
	nonce, ct := raw[:gcm.NonceSize()], raw[gcm.NonceSize():]
	return gcm.Open(nil, nonce, ct, []byte("MiNotesOffline"))
}

// SaveEncryptedJSON 加密后落盘。
func SaveEncryptedJSON(path string, v any) error {
	plain, err := json.Marshal(v)
	if err != nil {
		return err
	}
	enc, err := Seal(plain)
	if err != nil {
		return err
	}
	b, err := json.MarshalIndent(sealed{Alg: "AES-256-GCM", Data: enc}, "", "  ")
	if err != nil {
		return err
	}
	return WriteFileAtomic(path, b)
}

// LoadEncryptedJSON 读取并解密；文件不存在返回 os.ErrNotExist。
func LoadEncryptedJSON(path string, v any) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var env sealed
	if err := json.Unmarshal(b, &env); err != nil {
		return fmt.Errorf("凭据文件格式损坏: %w", err)
	}
	if env.Alg != "" && env.Alg != "AES-256-GCM" {
		return fmt.Errorf("不支持的加密算法 %q", env.Alg)
	}
	plain, err := Open(env.Data)
	if err != nil {
		return fmt.Errorf("凭据解密失败（可能来自另一台电脑）: %w", err)
	}
	return json.Unmarshal(plain, v)
}
