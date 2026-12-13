package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"minotesoffline/internal/config"
	"minotesoffline/internal/minote"
	"minotesoffline/internal/pathx"
)

// 用户点「取消」时 Wails 在 Windows 上抛的是 "shellItem is nil"，
// 这不该被当成错误弹红条。
func TestIsDialogCanceled(t *testing.T) {
	cases := []struct {
		err  error
		want bool
	}{
		{nil, false},
		{errString("shellItem is nil"), true},
		{errString("ShellItem IS NIL"), true},
		{errString("dialog canceled by user"), true},
		{errString("用户已取消"), true},
		{errString("access denied"), false},
		{errString(""), false},
	}
	for _, c := range cases {
		if got := isDialogCanceled(c.err); got != c.want {
			t.Fatalf("isDialogCanceled(%v) = %v，期望 %v", c.err, got, c.want)
		}
	}
}

type errString string

func (e errString) Error() string { return string(e) }

// ensureFolder 要清理路径、把目录建出来；空路径必须拒绝。
// 注意 filepath.Clean("") 会变成 "."，不拦就会安静地打开当前工作目录。
func TestEnsureFolder(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "a", "b")

	got, err := ensureFolder(target + string(os.PathSeparator))
	if err != nil {
		t.Fatalf("正常路径不该报错：%v", err)
	}
	if strings.HasSuffix(got, string(os.PathSeparator)) {
		t.Fatalf("尾部路径分隔符应被清理，得到 %q", got)
	}
	if st, err := os.Stat(got); err != nil || !st.IsDir() {
		t.Fatalf("目录应当已创建：%v", err)
	}

	if _, err := ensureFolder(""); err == nil {
		t.Fatal("空路径应当报错")
	}
	if _, err := ensureFolder("   "); err == nil {
		t.Fatal("纯空白路径应当报错")
	}
}

// openFolder 遇到不可能建目录的路径要在启动 explorer 之前就失败，
// 这样测试不会真的弹出资源管理器窗口。
func TestOpenFolderFailsBeforeLaunch(t *testing.T) {
	file := filepath.Join(t.TempDir(), "not-a-dir.txt")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := openFolder(file); err == nil {
		t.Fatal("把文件当目录打开应当报错")
	}
}

// 导出的锁闸：存在未解锁文件夹时，全量导出与命中加锁文件夹的导出都要拒绝。
func TestExportLockError(t *testing.T) {
	if err := exportLockError(nil, nil); err != nil {
		t.Fatalf("没有加锁文件夹时不该拦：%v", err)
	}
	if err := exportLockError([]string{"10", "20"}, nil); err != nil {
		t.Fatalf("没有加锁文件夹时指定文件夹也不该拦：%v", err)
	}

	locked := []string{"20"}
	if err := exportLockError(nil, locked); err == nil {
		t.Fatal("全量导出碰到加锁文件夹应当被拒")
	} else if !strings.Contains(err.Error(), "未解锁") {
		t.Fatalf("错误文案应当说清原因，得到 %q", err.Error())
	}
	if err := exportLockError([]string{"10"}, locked); err != nil {
		t.Fatalf("只导出没加锁的文件夹应当放行：%v", err)
	}
	if err := exportLockError([]string{"10", "20"}, locked); err == nil {
		t.Fatal("导出范围命中加锁文件夹应当被拒")
	}
}

// newLockTestApp 拼一个只带数据层与锁状态的 App：
// 不需要 Wails 上下文，也就能直接验「后端拦截」这条链。
func newLockTestApp(t *testing.T, lockedFolders ...string) (*App, *minote.DB) {
	t.Helper()
	root := t.TempDir()
	layout := pathx.At(root)
	if err := layout.Ensure(); err != nil {
		t.Fatal(err)
	}
	db, err := minote.OpenDB(layout.DBPath())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })

	for _, f := range []minote.Folder{
		{ID: "10", Name: "工作", Kind: "user"},
		{ID: "20", Name: "生活", Kind: "user"},
	} {
		if err := db.UpsertFolder(f); err != nil {
			t.Fatal(err)
		}
	}
	for _, n := range []minote.Note{
		{ID: "1", FolderID: "10", Title: "周报", Content: "<text>本周完成 A</text>"},
		{ID: "2", FolderID: "20", Title: "买菜清单", Content: "<text>番茄</text>"},
	} {
		n.Source = "cloud"
		n.Plain = minote.PlainText(n.Content)
		n.ModifiedAt = 1765000000000
		n.CreatedAt = 1764900000000
		if err := db.UpsertNote(n); err != nil {
			t.Fatal(err)
		}
	}

	lockPath := layout.FolderLockPath()
	cfg := config.NewLockConfig("secret")
	cfg.LockedFolders = lockedFolders
	if err := config.SaveLock(lockPath, cfg); err != nil {
		t.Fatal(err)
	}
	loaded, err := config.LoadLock(lockPath)
	if err != nil {
		t.Fatal(err)
	}

	app := &App{
		layout:   layout,
		db:       db,
		settings: config.Defaults(),
		lockPath: lockPath,
		lockCfg:  loaded,
	}
	return app, db
}

// 加锁且未解锁时：点进加锁文件夹整列为空并带 Locked 标记，
// 「全部笔记」里这些文件夹的行被过滤掉，但别的文件夹照常返回。
func TestListNotesBlocksLockedFolder(t *testing.T) {
	app, _ := newLockTestApp(t, "20")

	got, err := app.ListNotes("20", "", "modified", "desc")
	if err != nil {
		t.Fatalf("加锁文件夹应当安静返回，不该报错：%v", err)
	}
	if !got.Locked {
		t.Fatal("应当带 Locked 标记")
	}
	if len(got.Rows) != 0 {
		t.Fatalf("加锁文件夹不该漏出任何一行，得到 %d 行", len(got.Rows))
	}

	all, err := app.ListNotes("all", "", "modified", "desc")
	if err != nil {
		t.Fatal(err)
	}
	if all.Locked {
		t.Fatal("「全部笔记」不是加锁文件夹本身，不该标 Locked")
	}
	for _, r := range all.Rows {
		if r.FolderID == "20" {
			t.Fatal("「全部笔记」里不该出现加锁文件夹的笔记")
		}
	}
	if len(all.Rows) != 1 {
		t.Fatalf("应当只剩 1 条未加锁的笔记，得到 %d", len(all.Rows))
	}

	// 搜索也是「全部笔记」的入口，同样要屏蔽
	if hit, _ := app.ListNotes("all", "番茄", "modified", "desc"); len(hit.Rows) != 0 {
		t.Fatalf("全局搜索不该命中加锁文件夹，得到 %d 行", len(hit.Rows))
	}
}

// GetNote 对加锁文件夹的笔记要直接报错，正文一个字节都不返回。
func TestGetNoteBlocksLockedFolder(t *testing.T) {
	app, _ := newLockTestApp(t, "20")

	if _, err := app.GetNote("2"); err == nil {
		t.Fatal("加锁文件夹里的笔记应当拒绝打开")
	} else if !strings.Contains(err.Error(), "加锁") {
		t.Fatalf("错误文案应当说明是加锁导致，得到 %q", err.Error())
	}

	// 没加锁的照常返回，说明拦截是精确的而不是一刀切
	if _, err := app.GetNote("1"); err != nil {
		t.Fatalf("未加锁文件夹的笔记应当能打开：%v", err)
	}
}

// 左栏「全部笔记」的条数要扣掉未解锁文件夹，加锁文件夹带 Locked 标记。
func TestFolderViewsHideLockedCount(t *testing.T) {
	app, _ := newLockTestApp(t, "20")
	views := app.folderViews()

	var all, life *FolderView
	for i := range views {
		switch views[i].ID {
		case "all":
			all = &views[i]
		case "20":
			life = &views[i]
		}
	}
	if all == nil || life == nil {
		t.Fatalf("文件夹视图不完整：%+v", views)
	}
	if all.Count != 1 {
		t.Fatalf("「全部笔记」应扣掉加锁文件夹的 1 条，得到 %d", all.Count)
	}
	if !life.Locked {
		t.Fatal("加锁文件夹应当带 Locked 标记")
	}
}

// 解锁一个即全部解锁；LockNow 立刻恢复全锁；解锁后列表恢复原样。
func TestUnlockAllAndLockNow(t *testing.T) {
	app, _ := newLockTestApp(t, "20")

	if _, err := app.UnlockFolders("wrong"); err == nil {
		t.Fatal("错误密码应当被拒")
	}
	if len(app.activeLockedIDs()) != 1 {
		t.Fatal("密码错了不该解锁")
	}

	st, err := app.UnlockFolders("secret")
	if err != nil {
		t.Fatalf("正确密码应当解锁：%v", err)
	}
	if !st.Unlocked {
		t.Fatal("状态里应当标记已解锁")
	}
	if ids := app.activeLockedIDs(); ids != nil {
		t.Fatalf("解锁后不该再屏蔽任何文件夹，得到 %v", ids)
	}
	all, _ := app.ListNotes("all", "", "modified", "desc")
	if len(all.Rows) != 2 {
		t.Fatalf("解锁后「全部笔记」应当回到 2 条，得到 %d", len(all.Rows))
	}

	app.LockNow()
	if ids := app.activeLockedIDs(); len(ids) != 1 {
		t.Fatalf("LockNow 后应当恢复屏蔽，得到 %v", ids)
	}
	if _, err := app.GetNote("2"); err == nil {
		t.Fatal("重新上锁后笔记应当再次拒绝打开")
	}
}

// 「全部笔记」不能加锁，「私密笔记」不需要加锁，没设密码时也不能加锁。
func TestSetFolderLockedGuards(t *testing.T) {
	app, _ := newLockTestApp(t)

	if _, err := app.SetFolderLocked("all", true, ""); err == nil {
		t.Fatal("「全部笔记」不该被加锁")
	}
	if _, err := app.SetFolderLocked("-4", true, ""); err == nil {
		t.Fatal("私密笔记不该被加锁")
	}
	if _, err := app.SetFolderLocked("10", true, ""); err != nil {
		t.Fatalf("设过密码时加锁应当成功：%v", err)
	}
	if !app.folderLocked("10") {
		t.Fatal("加锁后应当进入屏蔽名单")
	}
	// 取消锁在未解锁状态下必须验密码
	if _, err := app.SetFolderLocked("10", false, "bad"); err == nil {
		t.Fatal("未解锁时取消锁应当要求正确密码")
	}
	if _, err := app.SetFolderLocked("10", false, "secret"); err != nil {
		t.Fatalf("验对密码后应当能取消锁：%v", err)
	}
	if app.folderLocked("10") {
		t.Fatal("取消锁后不该还在名单里")
	}
}
