package config

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"
)

// LockConfig 对应 config\folder_lock.json。
//
// 单独一个文件、不走 Settings：SaveSettings 是整份覆盖写，
// 锁状态混在里面会被一次「改并发数」顺手抹掉。
type LockConfig struct {
	Salt string `json:"salt"`
	// Hash 是 salt + 多轮 SHA-256 的十六进制摘要。明文密码不落盘，
	// Salt 与 Hash 也绝不进 LockState：前端只需要知道锁没锁。
	Hash          string   `json:"hash"`
	LockedFolders []string `json:"lockedFolders"`
}

// LockState 是对外的只读视图，全部导出给前端。
type LockState struct {
	HasPassword   bool     `json:"hasPassword"`
	Unlocked      bool     `json:"unlocked"`
	LockedFolders []string `json:"lockedFolders"`
}

const (
	// lockRounds 是哈希迭代次数。本地校验一次约几十毫秒，
	// 但把撞库成本抬到「按年算」的量级。
	lockRounds = 20000
	saltBytes  = 16
)

// HashLockPassword 用随机盐做多轮 SHA-256。
// 同一个密码在不同盐下摘要完全不同，撞库表因此失效。
func HashLockPassword(pwd, salt string) string {
	first := sha256.Sum256([]byte(salt + "\x00" + pwd))
	buf := first[:]
	seed := make([]byte, 0, len(buf)+len(salt))
	for i := 1; i < lockRounds; i++ {
		seed = append(seed[:0], buf...)
		seed = append(seed, salt...)
		next := sha256.Sum256(seed)
		buf = next[:]
	}
	return hex.EncodeToString(buf)
}

// NewLockSalt 生成随机盐；熵源异常时退到纳秒时间戳，绝不退化成固定盐。
func NewLockSalt() string {
	b := make([]byte, saltBytes)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%d-%d", time.Now().UnixNano(), os.Getpid())
	}
	return hex.EncodeToString(b)
}

// NewLockConfig 生成随机盐并写入新密码的摘要。
func NewLockConfig(pwd string) LockConfig {
	salt := NewLockSalt()
	return LockConfig{Salt: salt, Hash: HashLockPassword(pwd, salt)}
}

// HasPassword 表示这只锁设过密码。
func (c LockConfig) HasPassword() bool {
	return c.Salt != "" && c.Hash != ""
}

// Verify 用常量时间比较摘要，避免按字节提前返回泄出前缀信息。
func (c LockConfig) Verify(pwd string) bool {
	if !c.HasPassword() {
		return false
	}
	got := HashLockPassword(pwd, c.Salt)
	return subtle.ConstantTimeCompare([]byte(got), []byte(c.Hash)) == 1
}

// Locked 判断某个文件夹是否在锁定名单里。
func (c LockConfig) Locked(id string) bool {
	for _, x := range c.LockedFolders {
		if x == id {
			return true
		}
	}
	return false
}

// LoadLock 读取锁配置。文件不存在返回空配置与 os.ErrNotExist，
// 调用方按「还没设过密码」处理即可。
func LoadLock(path string) (LockConfig, error) {
	var c LockConfig
	b, err := os.ReadFile(path)
	if err != nil {
		return c, err
	}
	if len(strings.TrimSpace(string(b))) == 0 {
		return c, nil
	}
	if err := json.Unmarshal(b, &c); err != nil {
		return LockConfig{}, err
	}
	c.LockedFolders = NormalizeLockedFolders(c.LockedFolders)
	if !c.HasPassword() {
		// 半截文件或手工改坏了：没有密码就没有锁，
		// 否则会留下一堆再也解不开的文件夹。
		c.Salt, c.Hash, c.LockedFolders = "", "", nil
	}
	return c, nil
}

// SaveLock 原子写入，避免半截 JSON 把自己锁在门外。
func SaveLock(path string, c LockConfig) error {
	c.LockedFolders = NormalizeLockedFolders(c.LockedFolders)
	if !c.HasPassword() {
		c.Salt, c.Hash, c.LockedFolders = "", "", nil
	}
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	return WriteFileAtomic(path, b)
}

// NormalizeLockedFolders 去空去重并保持原顺序：同一个文件夹重复登记
// 会让「全部笔记」的扣减算两遍。
func NormalizeLockedFolders(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, id := range in {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
