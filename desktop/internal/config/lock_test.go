package config

import (
	"os"
	"path/filepath"
	"testing"
)

// 同一个密码在相同盐下必须稳定，不同盐下必须不同：
// 前者是校验的前提，后者是「撞库表失效」的前提。
func TestHashLockPassword(t *testing.T) {
	a := HashLockPassword("hunter2", "salt-a")
	b := HashLockPassword("hunter2", "salt-a")
	c := HashLockPassword("hunter2", "salt-b")
	d := HashLockPassword("hunter3", "salt-a")

	if a != b {
		t.Fatal("相同密码与盐必须得到相同摘要")
	}
	if a == c {
		t.Fatal("换了盐必须得到不同摘要")
	}
	if a == d {
		t.Fatal("换了密码必须得到不同摘要")
	}
	if len(a) != 64 {
		t.Fatalf("SHA-256 十六进制应是 64 字符，得到 %d", len(a))
	}
	if a == "hunter2" || a == HashLockPassword("", "") {
		t.Fatal("摘要不能退化成明文或空值")
	}
}

// Verify 只认对的那一个密码，空密码与空配置一律不通过。
func TestVerifyLockPassword(t *testing.T) {
	cfg := NewLockConfig("1qaz@wsx")

	if !cfg.Verify("1qaz@wsx") {
		t.Fatal("正确密码应当通过")
	}
	for _, bad := range []string{"", "1qaz@ws", "1QAZ@WSX", " 1qaz@wsx "} {
		if cfg.Verify(bad) {
			t.Fatalf("%q 不该通过校验", bad)
		}
	}
	if (LockConfig{}).Verify("anything") {
		t.Fatal("没设过密码的配置不该通过任何密码")
	}
	if cfg.Salt == "" || cfg.Salt == cfg.Hash {
		t.Fatal("盐必须单独生成")
	}
}

// 存盘再读回来，盐、摘要、锁定名单都要原样在；重复与空 id 会被清掉。
func TestSaveLoadLockRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config", "folder_lock.json")
	cfg := NewLockConfig("secret")
	cfg.LockedFolders = []string{"10", "", "20", "10", "  "}
	if err := SaveLock(path, cfg); err != nil {
		t.Fatal(err)
	}

	loaded, err := LoadLock(path)
	if err != nil {
		t.Fatal(err)
	}
	if !loaded.HasPassword() {
		t.Fatal("读回来应当仍有密码")
	}
	if !loaded.Verify("secret") {
		t.Fatal("读回来应当还能验对密码")
	}
	if loaded.Salt != cfg.Salt || loaded.Hash != cfg.Hash {
		t.Fatal("盐与摘要必须原样保存")
	}
	if len(loaded.LockedFolders) != 2 {
		t.Fatalf("重复与空 id 应当被清掉，得到 %v", loaded.LockedFolders)
	}
	if !loaded.Locked("10") || !loaded.Locked("20") || loaded.Locked("30") {
		t.Fatalf("锁定判断不对：%v", loaded.LockedFolders)
	}
}

// 文件不存在按「还没设过密码」处理，读错误要能区分出来。
func TestLoadLockMissingFile(t *testing.T) {
	cfg, err := LoadLock(filepath.Join(t.TempDir(), "nope.json"))
	if !os.IsNotExist(err) {
		t.Fatalf("应当返回 os.ErrNotExist，得到 %v", err)
	}
	if cfg.HasPassword() || len(cfg.LockedFolders) != 0 {
		t.Fatal("文件不存在时应返回空配置")
	}
}

// 半截或手工改坏的文件不能留下解不开的文件夹：
// 没有盐或没有摘要，就当作没设过锁。
func TestLoadLockCorrupted(t *testing.T) {
	dir := t.TempDir()
	cases := []string{
		`{"salt":"abc","lockedFolders":["10"]}`,
		`{"hash":"deadbeef","lockedFolders":["10"]}`,
		`{"salt":"","hash":"","lockedFolders":["10","20"]}`,
	}
	for i, body := range cases {
		p := filepath.Join(dir, string(rune('a'+i))+".json")
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		cfg, err := LoadLock(p)
		if err != nil {
			t.Fatalf("第 %d 个用例不该报错：%v", i, err)
		}
		if cfg.HasPassword() {
			t.Fatalf("第 %d 个用例不该被当成设过密码", i)
		}
		if len(cfg.LockedFolders) != 0 {
			t.Fatalf("第 %d 个用例不该保留锁定名单，得到 %v", i, cfg.LockedFolders)
		}
	}
}

// 清空密码时必须连锁定名单一起清掉，否则会留下一堆再也解不开的文件夹。
func TestSaveLockClearsFoldersWithoutPassword(t *testing.T) {
	path := filepath.Join(t.TempDir(), "folder_lock.json")
	if err := SaveLock(path, LockConfig{LockedFolders: []string{"10", "20"}}); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadLock(path)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.HasPassword() || len(loaded.LockedFolders) != 0 {
		t.Fatalf("没有密码的配置不该留下锁，得到 %+v", loaded)
	}
}

// 去重保序：顺序会影响界面上「哪些文件夹被锁」的展示，不该被打乱。
func TestNormalizeLockedFolders(t *testing.T) {
	got := NormalizeLockedFolders([]string{" 20 ", "10", "20", "", "30"})
	want := []string{"20", "10", "30"}
	if len(got) != len(want) {
		t.Fatalf("得到 %v，期望 %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("得到 %v，期望 %v", got, want)
		}
	}
	if NormalizeLockedFolders(nil) != nil {
		t.Fatal("空输入应当返回 nil")
	}
	if NormalizeLockedFolders([]string{" ", ""}) != nil {
		t.Fatal("全是空值时应当返回 nil")
	}
}
