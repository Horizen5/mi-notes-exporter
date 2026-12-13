package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSealOpen(t *testing.T) {
	plain := []byte(`{"userId":"6238419201"}`)
	enc, err := Seal(plain)
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}
	if strings.Contains(enc, "6238419201") {
		t.Fatal("密文里出现了明文")
	}
	if enc == "" {
		t.Fatal("密文为空")
	}
	dec, err := Open(enc)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if string(dec) != string(plain) {
		t.Fatalf("往返不一致: %q", dec)
	}
	// 同一明文两次加密必须不同（随机 nonce）
	enc2, _ := Seal(plain)
	if enc == enc2 {
		t.Fatal("nonce 没有随机化")
	}
}

func TestEncryptedJSONFile(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "sync_config.json")
	want := Session{UserID: "123", ServiceToken: "tok", Expired: false}
	if err := SaveEncryptedJSON(p, want); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "serviceToken") || strings.Contains(string(raw), "tok") {
		t.Fatalf("落盘内容没有加密: %s", raw)
	}
	var got Session
	if err := LoadEncryptedJSON(p, &got); err != nil {
		t.Fatal(err)
	}
	if got.UserID != want.UserID || got.ServiceToken != want.ServiceToken {
		t.Fatalf("读回内容不对: %+v", got)
	}
}

func TestStoreStateTransitions(t *testing.T) {
	dir := t.TempDir()
	st, err := NewStore(filepath.Join(dir, "sync_config.json"))
	if err != nil {
		t.Fatal(err)
	}
	if st.Get().Valid() {
		t.Fatal("空凭据不应有效")
	}
	if _, err := st.Commit(Session{UserID: "1", ServiceToken: "t"}); err != nil {
		t.Fatal(err)
	}
	if !st.Get().Valid() {
		t.Fatal("提交后应有效")
	}
	if _, err := st.MarkExpired("70016"); err != nil {
		t.Fatal(err)
	}
	s := st.Get()
	if !s.Expired || s.LastError != "70016" || s.Valid() {
		t.Fatalf("过期状态不对: %+v", s)
	}
	if _, err := st.MarkAlive(); err != nil {
		t.Fatal(err)
	}
	s = st.Get()
	if s.Expired || s.LastError != "" || !s.Valid() {
		t.Fatalf("恢复状态不对: %+v", s)
	}
	// 重新打开：状态必须落盘
	st2, err := NewStore(filepath.Join(dir, "sync_config.json"))
	if err != nil {
		t.Fatal(err)
	}
	if st2.Get().UserID != "1" || st2.Get().Expired {
		t.Fatalf("重启后凭据丢失: %+v", st2.Get())
	}
}

func TestSettingsNormalize(t *testing.T) {
	s := Settings{Concurrency: 99, ThrottleMs: -5, TitleStyle: "xxx", Theme: "blue", LastExportMode: "?"}
	s.Normalize()
	if s.Concurrency != 8 || s.ThrottleMs != 0 || s.TitleStyle != "placeholder" ||
		s.Theme != "light" || s.LastExportMode != "merge" || s.ImageFolder != "images" {
		t.Fatalf("归一化不对: %+v", s)
	}
}

// 排序偏好：旧配置文件没有这两个字段时要补默认值，非法值要回落。
func TestSettingsSortDefaults(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "app_settings.json")
	if err := os.WriteFile(p, []byte(`{"concurrency":4}`), 0o644); err != nil {
		t.Fatal(err)
	}
	s, err := LoadSettings(p)
	if err != nil {
		t.Fatal(err)
	}
	if s.SortBy != "modified" || s.SortOrder != "desc" {
		t.Fatalf("默认排序不对：%q / %q", s.SortBy, s.SortOrder)
	}

	s.SortBy, s.SortOrder = "created", "asc"
	s.Normalize()
	if s.SortBy != "created" || s.SortOrder != "asc" {
		t.Fatalf("合法排序被改掉了：%q / %q", s.SortBy, s.SortOrder)
	}

	s.SortBy, s.SortOrder = "drop table", "sideways"
	s.Normalize()
	if s.SortBy != "modified" || s.SortOrder != "desc" {
		t.Fatalf("非法排序没回落：%q / %q", s.SortBy, s.SortOrder)
	}
}
