package config

import (
	"bytes"
	"encoding/json"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Session 是 sync_config.json 解密后的内容。
type Session struct {
	UserID         string `json:"userId"`
	CUserID        string `json:"cUserId"`
	ServiceToken   string `json:"serviceToken"`
	PassToken      string `json:"passToken"`
	TokenUpdatedAt int64  `json:"tokenUpdatedAt"` // serviceToken 换到的时刻（秒），预刷新按它算年龄
	Ssecurity      string `json:"ssecurity"`
	Nickname       string `json:"nickname"`
	Avatar         string `json:"avatar"`
	DeviceID       string `json:"deviceId"` // 固定设备号，续期时一直用同一个
	Expired        bool   `json:"expired"`
	LastError      string `json:"lastError"`
	LastSyncAt     int64  `json:"lastSyncAt"`
	UpdatedAt      int64  `json:"updatedAt"`
	LoginMode      string `json:"loginMode"`
}

// TokenAge 返回 serviceToken 已经用了多久。
// 从未记录过时间（旧版本配置）时返回一个足够大的值，让调用方按需要刷新。
func (s Session) TokenAge() time.Duration {
	if s.TokenUpdatedAt <= 0 {
		return 24 * time.Hour
	}
	return time.Since(time.Unix(s.TokenUpdatedAt, 0))
}

// UnmarshalJSON 兼容把 userId 写成数字的旧配置。
//
// 小米的 userId / cUserId 是十几位整数，若走 encoding/json 的默认字符串解码会报类型错，
// 走 float64 又会掉进科学计数法。这里统一用 UseNumber 读，再逐个字段转字符串。
func (s *Session) UnmarshalJSON(b []byte) error {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var raw map[string]any
	if err := dec.Decode(&raw); err != nil {
		return err
	}
	s.UserID = textOf(raw["userId"])
	s.CUserID = textOf(raw["cUserId"])
	s.ServiceToken = textOf(raw["serviceToken"])
	s.PassToken = textOf(raw["passToken"])
	s.Ssecurity = textOf(raw["ssecurity"])
	s.Nickname = textOf(raw["nickname"])
	s.Avatar = textOf(raw["avatar"])
	s.DeviceID = textOf(raw["deviceId"])
	s.LastError = textOf(raw["lastError"])
	s.LoginMode = textOf(raw["loginMode"])
	s.TokenUpdatedAt = intOf(raw["tokenUpdatedAt"])
	s.LastSyncAt = intOf(raw["lastSyncAt"])
	s.UpdatedAt = intOf(raw["updatedAt"])
	if v, ok := raw["expired"].(bool); ok {
		s.Expired = v
	}
	return nil
}

// textOf 把任意 JSON 值转成字符串，数字绝不出现科学计数法。
func textOf(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return strings.TrimSpace(x)
	case json.Number:
		s := x.String()
		if strings.ContainsAny(s, "eE") {
			if f, err := x.Float64(); err == nil {
				return strconv.FormatFloat(f, 'f', -1, 64)
			}
		}
		return s
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	case bool:
		if x {
			return "true"
		}
		return "false"
	default:
		return strings.TrimSpace(strconv.FormatFloat(0, 'f', -1, 64))
	}
}

func intOf(v any) int64 {
	switch x := v.(type) {
	case json.Number:
		if n, err := x.Int64(); err == nil {
			return n
		}
		if f, err := x.Float64(); err == nil {
			return int64(f)
		}
	case float64:
		return int64(x)
	case string:
		if n, err := strconv.ParseInt(strings.TrimSpace(x), 10, 64); err == nil {
			return n
		}
	}
	return 0
}

// LoadSessionFile 只读地读取另一个位置的凭据文件（用于复用兄弟工具已登录的 passToken）。
// 解不开（AAD 不同、换了机器、文件不存在）都只返回错误，绝不改写来源文件。
func LoadSessionFile(path string) (Session, error) {
	var s Session
	err := LoadEncryptedJSON(path, &s)
	return s, err
}

// Valid 表示可用于请求的凭据齐备。
func (s Session) Valid() bool {
	return s.ServiceToken != "" && s.UserID != "" && !s.Expired
}

// Store 封装凭据文件的并发读写；所有状态翻转都在它的锁内完成。
type Store struct {
	path string
	mu   sync.RWMutex
	cur  Session
}

func NewStore(path string) (*Store, error) {
	s := &Store{path: path}
	var sess Session
	err := LoadEncryptedJSON(path, &sess)
	if err != nil && !os.IsNotExist(err) {
		// 文件损坏时保留一个空会话，让用户重新登录，而不是直接崩溃
		s.cur = Session{Expired: true, LastError: "凭据文件无法读取：" + err.Error()}
		return s, nil
	}
	s.cur = sess
	return s, nil
}

func (s *Store) Path() string { return s.path }

// Get 返回副本。
func (s *Store) Get() Session {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.cur
}

// Commit 在锁内替换整个会话并落盘，返回落盘后的值。
func (s *Store) Commit(sess Session) (Session, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sess.UpdatedAt = time.Now().Unix()
	s.cur = sess
	if err := SaveEncryptedJSON(s.path, sess); err != nil {
		return s.cur, err
	}
	return s.cur, nil
}

// Patch 在锁内修改会话字段。
func (s *Store) Patch(fn func(*Session)) (Session, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	fn(&s.cur)
	s.cur.UpdatedAt = time.Now().Unix()
	if err := SaveEncryptedJSON(s.path, s.cur); err != nil {
		return s.cur, err
	}
	return s.cur, nil
}

// MarkExpired 记录过期原因。
func (s *Store) MarkExpired(reason string) (Session, error) {
	return s.Patch(func(x *Session) {
		x.Expired = true
		x.LastError = reason
	})
}

// MarkAlive 恢复有效状态并清空错误。
func (s *Store) MarkAlive() (Session, error) {
	return s.Patch(func(x *Session) {
		x.Expired = false
		x.LastError = ""
	})
}

// Clear 退出登录。
func (s *Store) Clear() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cur = Session{}
	_ = os.Remove(s.path)
	return nil
}
