package minote

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

// sleepCtx 必须真的能被取消打断：停止同步时不该干等完这 3 秒。
func TestSleepCtxCanceledReturnsFast(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	start := time.Now()
	if sleepCtx(ctx, 3*time.Second) {
		t.Fatal("ctx 已取消，sleepCtx 应当返回 false")
	}
	if d := time.Since(start); d > 500*time.Millisecond {
		t.Fatalf("取消后应立刻返回，实际等了 %v", d)
	}
}

func TestSleepCtxZeroDelay(t *testing.T) {
	if !sleepCtx(context.Background(), 0) {
		t.Fatal("零延迟 + 未取消，应当返回 true")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if sleepCtx(ctx, -time.Second) {
		t.Fatal("已取消时零/负延迟也应当返回 false")
	}
}

// waitSlot 排队期间被取消，要立刻放行并告诉调用方放弃这次请求。
func TestWaitSlotCanceledDuringWait(t *testing.T) {
	e := &Engine{ThrottleMs: 900}
	e.lastSlot = time.Now() // 占住槽位，下一次必须等满 900ms 才能发

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(80 * time.Millisecond)
		cancel()
	}()
	start := time.Now()
	if e.waitSlot(ctx) {
		t.Fatal("等待中被取消，waitSlot 应当返回 false")
	}
	if d := time.Since(start); d > 600*time.Millisecond {
		t.Fatalf("取消后不该等满整个间隔，实际 %v", d)
	}
}

func TestWaitSlotNoThrottle(t *testing.T) {
	e := &Engine{ThrottleMs: 0}
	if !e.waitSlot(context.Background()) {
		t.Fatal("没设节流时应当直接放行")
	}
}

// 补图阶段的 progress 事件要带上当前图片缓存总数，前端靠它实时改数字。
func TestProgressImagesCarriesCount(t *testing.T) {
	var got map[string]any
	eng := &Engine{Notify: func(event string, v any) {
		if event == "sync:progress" {
			got, _ = v.(map[string]any)
		}
	}}
	eng.progressImages(3, 7, 42, "补全中")
	if got == nil {
		t.Fatal("应当发出 sync:progress 事件")
	}
	if got["phase"] != "images" {
		t.Fatalf("phase 应为 images：%+v", got)
	}
	if n, ok := got["images"].(int); !ok || n != 42 {
		t.Fatalf("images 字段应为 42：%+v", got)
	}
	if got["done"] != 3 || got["total"] != 7 {
		t.Fatalf("进度字段不对：%+v", got)
	}
}

// created_at=0 的笔记在「按创建时间升序」时必须沉底，不能顶在 1970 那一档上。
func TestNotesInFolderZeroCreatedSinks(t *testing.T) {
	dir := t.TempDir()
	db, err := OpenDB(filepath.Join(dir, "notes.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })

	for _, n := range []Note{
		{ID: "a", FolderID: "10", Title: "有创建时间", Content: "x", CreatedAt: 1765000000000, ModifiedAt: 1765000000000},
		{ID: "b", FolderID: "10", Title: "没有创建时间", Content: "x", CreatedAt: 0, ModifiedAt: 1765000000000},
	} {
		n.Source = "cloud"
		if err := db.UpsertNote(n); err != nil {
			t.Fatal(err)
		}
	}

	list, _, err := db.NotesInFolder("10", "", "created", "asc")
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 {
		t.Fatalf("应有两条：%+v", list)
	}
	if list[0].ID != "a" {
		t.Fatalf("缺创建时间的笔记应沉底，实际顺序 %s,%s", list[0].ID, list[1].ID)
	}

	// 降序时也不能让 0 顶到最前（按 desc 排，0 本来就在最后，这里一并确认）
	list, _, err = db.NotesInFolder("10", "", "created", "desc")
	if err != nil {
		t.Fatal(err)
	}
	if list[len(list)-1].ID != "b" {
		t.Fatalf("降序时缺创建时间的仍应在末尾：%+v", list)
	}
}

// 列表排序依赖的三个索引必须真的建出来，否则老库升级后还是全表扫。
func TestSchemaHasListIndexes(t *testing.T) {
	dir := t.TempDir()
	db, err := OpenDB(filepath.Join(dir, "notes.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })

	want := map[string]bool{
		"idx_notes_created":         false,
		"idx_notes_folder_modified": false,
		"idx_notes_folder_created":  false,
	}
	rows, err := db.sql.Query(`select name from sqlite_master where type='index'`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		if _, ok := want[name]; ok {
			want[name] = true
		}
	}
	for name, found := range want {
		if !found {
			t.Fatalf("缺少索引 %s", name)
		}
	}
}
