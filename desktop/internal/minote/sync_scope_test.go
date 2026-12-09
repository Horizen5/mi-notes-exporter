package minote

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// scopeServer 造一个「一页放完 N 条、带文件夹」的清单，正文可按需返回空。
type scopeServer struct {
	t          *testing.T
	modify     int64
	notes      int
	emptyBody  map[string]bool
	detailHits map[string]int
	mu         sync.Mutex
}

func newScopeServer(t *testing.T, s *scopeServer) *httptest.Server {
	t.Helper()
	s.detailHits = map[string]int{}
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	mux.HandleFunc("/note/full/page/", func(w http.ResponseWriter, r *http.Request) {
		entries := make([]string, 0, s.notes)
		for i := 0; i < s.notes; i++ {
			id := fmt.Sprint(1000 + i)
			// 故意打乱顺序：靠后生成的反而修改时间更早
			mod := s.modify - int64(i*1000)
			entries = append(entries, fmt.Sprintf(
				`{"id":"%s","folderId":"77","modifyDate":%d,"createDate":%d,"snippet":"第%s条"}`,
				id, mod, mod, id))
		}
		fmt.Fprintf(w, `{"data":{"folders":[{"id":"77","subject":"模拟版图"}],
			"entries":[%s],"lastPage":true}}`, strings.Join(entries, ","))
	})
	mux.HandleFunc("/note/note/", func(w http.ResponseWriter, r *http.Request) {
		id := strings.Trim(strings.TrimPrefix(r.URL.Path, "/note/note/"), "/")
		s.mu.Lock()
		s.detailHits[id]++
		empty := s.emptyBody[id]
		s.mu.Unlock()
		content := `<text indent="1">正文 ` + id + `</text>`
		if empty {
			content = ""
		}
		json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"id": id, "subject": "标题 " + id, "content": content,
				"folderId": 77, "modifyDate": s.modify, "createDate": s.modify,
			},
		})
	})
	return srv
}

func newScopeEngine(t *testing.T, srv *httptest.Server, notify Notifier) (*Engine, *DB) {
	t.Helper()
	dir := t.TempDir()
	db, err := OpenDB(filepath.Join(dir, "notes.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	client := NewClient()
	client.SetBase(srv.URL, srv.URL)
	eng := &Engine{DB: db, Client: client, ImagesDir: filepath.Join(dir, "images"), Concurrency: 2, Notify: notify}
	return eng, db
}

// TestSyncLatest10Only 验证默认安全模式只抓最新 10 条，且逐条推送事件。
func TestSyncLatest10Only(t *testing.T) {
	s := &scopeServer{t: t, modify: 1766000000000, notes: 15}
	srv := newScopeServer(t, s)

	var mu sync.Mutex
	var synced []NoteSyncedEvent
	notify := func(event string, payload any) {
		if event == "sync:note_synced" {
			mu.Lock()
			ev, _ := payload.(NoteSyncedEvent)
			synced = append(synced, ev)
			mu.Unlock()
		}
	}
	eng, db := newScopeEngine(t, srv, notify)

	stats, err := eng.RunWith(context.Background(), SyncOptions{Range: RangeLatest10})
	if err != nil {
		t.Fatal(err)
	}
	if stats.Total != 15 {
		t.Fatalf("清单条数应为 15，得到 %d", stats.Total)
	}
	if stats.Added != 10 {
		t.Fatalf("安全模式应只入库 10 条，得到 %d（%s）", stats.Added, stats.Message)
	}
	if len(s.detailHits) != 10 {
		t.Fatalf("只该请求 10 条正文，实际 %d 条", len(s.detailHits))
	}
	// 入库的应该是最新的 10 条：id 1000..1009
	for i := 0; i < 10; i++ {
		id := fmt.Sprint(1000 + i)
		if _, err := db.GetNote(id); err != nil {
			t.Fatalf("最新笔记 %s 没入库: %v", id, err)
		}
	}
	if _, err := db.GetNote("1010"); err == nil {
		t.Fatal("第 11 条不该被拉取")
	}

	mu.Lock()
	got := len(synced)
	last := NoteSyncedEvent{}
	if got > 0 {
		last = synced[got-1]
	}
	mu.Unlock()
	if got != 10 {
		t.Fatalf("每条入库都该推一次事件，期望 10，得到 %d", got)
	}
	if last.Notes != 10 || last.Done != 10 || last.Total != 10 {
		t.Fatalf("事件里的计数不对: %+v", last)
	}
	if len(last.Folders) == 0 || last.Folders[0].ID == "" {
		t.Fatalf("事件应带文件夹计数: %+v", last.Folders)
	}
}

// TestSyncLatest30AndFolder 覆盖另外两种范围。
func TestSyncLatest30AndFolder(t *testing.T) {
	s := &scopeServer{t: t, modify: 1766000000000, notes: 40}
	srv := newScopeServer(t, s)
	eng, _ := newScopeEngine(t, srv, nil)

	st, err := eng.RunWith(context.Background(), SyncOptions{Range: RangeLatest30})
	if err != nil {
		t.Fatal(err)
	}
	if st.Added != 30 {
		t.Fatalf("小批量应入库 30 条，得到 %d", st.Added)
	}

	eng2, _ := newScopeEngine(t, srv, nil)
	st2, err := eng2.RunWith(context.Background(), SyncOptions{Range: RangeFolder, FolderID: "77"})
	if err != nil {
		t.Fatal(err)
	}
	if st2.Added != 40 {
		t.Fatalf("指定文件夹应入库全部 40 条，得到 %d", st2.Added)
	}

	eng3, _ := newScopeEngine(t, srv, nil)
	st3, err := eng3.RunWith(context.Background(), SyncOptions{Range: RangeFolder, FolderID: "88"})
	if err != nil {
		t.Fatal(err)
	}
	if st3.Added != 0 {
		t.Fatalf("其它文件夹应为 0 条，得到 %d", st3.Added)
	}
}

// TestSyncKeepsMetadataWhenBodyEmpty 是「文件夹有、笔记 0 条」的直接回归：
// 正文接口返回空时也必须落一条元数据，而不是整批丢弃。
func TestSyncKeepsMetadataWhenBodyEmpty(t *testing.T) {
	s := &scopeServer{t: t, modify: 1766000000000, notes: 2, emptyBody: map[string]bool{"1000": true, "1001": true}}
	srv := newScopeServer(t, s)
	eng, db := newScopeEngine(t, srv, nil)

	stats, err := eng.RunWith(context.Background(), SyncOptions{Range: RangeLatest10})
	if err != nil {
		t.Fatal(err)
	}
	if stats.Added != 2 || stats.MetaOnly != 2 || stats.Failed != 0 {
		t.Fatalf("空正文不该算失败: %+v", stats)
	}
	n, err := db.GetNote("1000")
	if err != nil {
		t.Fatalf("只拿到元数据的笔记也要入库: %v", err)
	}
	if n.Title != "标题 1000" {
		t.Fatalf("标题应保留: %q", n.Title)
	}
	if db.HasBody("1000") {
		t.Fatal("空正文的记录 HasBody 应为 false，下次同步才会重抓")
	}
}

// TestSyncScopeDoesNotDelete 小批量同步不能把清单外的本地笔记当删掉的清掉。
func TestSyncScopeDoesNotDelete(t *testing.T) {
	s := &scopeServer{t: t, modify: 1766000000000, notes: 3}
	srv := newScopeServer(t, s)
	eng, db := newScopeEngine(t, srv, nil)

	if err := db.UpsertNote(Note{ID: "old-999", FolderID: "77", Title: "旧的", Content: "<text>旧</text>"}); err != nil {
		t.Fatal(err)
	}
	stats, err := eng.RunWith(context.Background(), SyncOptions{Range: RangeLatest10})
	if err != nil {
		t.Fatal(err)
	}
	if stats.Deleted != 0 {
		t.Fatalf("小批量不该删除任何本地笔记，删了 %d 条", stats.Deleted)
	}
	if !db.Exists("old-999") {
		t.Fatal("清单外的本地笔记被误删")
	}

	// 全量且清单完整时才允许清理
	stats2, err := eng.RunWith(context.Background(), SyncOptions{Range: RangeAll})
	if err != nil {
		t.Fatal(err)
	}
	if stats2.Deleted != 1 {
		t.Fatalf("全量同步应清掉 1 条已删除笔记，实际 %d", stats2.Deleted)
	}
}

// TestSyncIndexShapeVariants 清单字段改名时也要能读到笔记。
func TestSyncIndexShapeVariants(t *testing.T) {
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	defer srv.Close()
	mux.HandleFunc("/note/full/page/", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"data":{"folders":[{"id":9,"subject":"工作"}],
			"notes":[{"id":"501","folderId":"9","modifyDate":1766000000000,"snippet":"改名后的字段"}]}}`))
	})
	mux.HandleFunc("/note/note/", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"data":{"note":{"id":"501","subject":"标题","content":"<text>正文</text>","folderId":9}}}`))
	})
	eng, db := newScopeEngine(t, srv, nil)

	stats, err := eng.RunWith(context.Background(), SyncOptions{Range: RangeAll})
	if err != nil {
		t.Fatal(err)
	}
	if stats.Total != 1 || stats.Added != 1 {
		t.Fatalf("notes 字段没被识别: %+v", stats)
	}
	if !db.HasBody("501") {
		t.Fatal("正文没落库")
	}
}
