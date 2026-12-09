package config

import (
	"os"
	"sync"
	"time"
)

// Session 是 sync_config.json 解密后的内容。
type Session struct {
	UserID       string `json:"userId"`
	CUserID      string `json:"cUserId"`
	ServiceToken string `json:"serviceToken"`
	PassToken    string `json:"passToken"`
	Ssecurity    string `json:"ssecurity"`
	Nickname     string `json:"nickname"`
	Avatar       string `json:"avatar"`
	DeviceID     string `json:"deviceId"` // 固定设备号，续期时一直用同一个
	Expired      bool   `json:"expired"`
	LastError    string `json:"lastError"`
	LastSyncAt   int64  `json:"lastSyncAt"`
	UpdatedAt    int64  `json:"updatedAt"`
	LoginMode    string `json:"loginMode"`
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
