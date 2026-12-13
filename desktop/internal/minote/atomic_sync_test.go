package minote

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// 标题清洗：正文有字就只留字，整篇纯图才显示单个「[图片]」。
func TestNormalizeTitleDropsImagePlaceholders(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"可能以后也不会再用了吧，希望如此吧 [图片] [图片] [图片] [图片]", "可能以后也不会再用了吧，希望如此吧"},
		{"[图片] [图片] [图片]", "[图片]"},
		{"☺ 1155618816.AVRj-x7bQ<0/>< />", "[图片]"},
		{"周报 ☺ abc1234567<0/>< />", "周报"},
		{"只有文字", "只有文字"},
		{"", ""},
		{"[图片]", "[图片]"},
	}
	for _, c := range cases {
		if got := NormalizeTitle(c.in); got != c.want {
			t.Errorf("NormalizeTitle(%q) = %q，期望 %q", c.in, got, c.want)
		}
	}
	// 摘要只压连续重复，不把夹在文字里的图片标记删掉
	if got := CollapseImageTokens("看这张 [图片] [图片] [图片] 很好"); got != "看这张 [图片] 很好" {
		t.Errorf("摘要压缩不对：%q", got)
	}
}

// 文件名兜底匹配：扩展名不一致也要能找到同一张图。
func TestImageIndexResolveByPrefix(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "1155618816AVRjx7bQ.webp"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	idx := NewImageIndex(dir)
	for _, ref := range []string{"1155618816.AVRj-x7bQ", "1155618816AVRjx7bQ", "1155618816AVRjx7bQ.jpg"} {
		name, ok := idx.Resolve(ref)
		if !ok || name != "1155618816AVRjx7bQ.webp" {
			t.Errorf("Resolve(%q) = %q, %v，应命中 .webp", ref, name, ok)
		}
	}
	if _, ok := idx.Resolve("完全不存在的图"); ok {
		t.Error("不存在的图不该被匹配上")
	}
	// HTTP 路由用的同一个兜底
	if name, ok := ResolveImageOnDisk(dir, "1155618816AVRjx7bQ.jpg"); !ok || name != "1155618816AVRjx7bQ.webp" {
		t.Errorf("ResolveImageOnDisk 没兜住扩展名差异：%q %v", name, ok)
	}
	if _, ok := ResolveImageOnDisk(dir, "../notes.db"); ok {
		t.Error("路径穿越必须拒绝")
	}
}

// imageServer 给原子同步测试用的最小后端：一条笔记、N 张图，图片状态可切。
type imageServer struct {
	mu        sync.Mutex
	status    int // 图片接口返回的 HTTP 状态，200 表示正常
	fileIDs   []string
	imgHits   int32
	noteHits  int32
	withCloud bool
}

func newImageServer(t *testing.T, s *imageServer, noteBody string) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	mux.HandleFunc("/note/full/page/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"data":{"folders":[{"id":9,"subject":"相册"}],"entries":[
			{"id":777,"folderId":9,"modifyDate":1765000000000,"snippet":"图文"}],"lastPage":true}}`)
	})
	mux.HandleFunc("/note/note/777/", func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&s.noteHits, 1)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"data":{"id":"777","subject":"","folderId":9,"modifyDate":1765000000000,"content":%q}}`, noteBody)
	})
	mux.HandleFunc("/file/full", func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&s.imgHits, 1)
		s.mu.Lock()
		status := s.status
		s.mu.Unlock()
		if status != http.StatusOK {
			w.WriteHeader(status)
			return
		}
		w.Header().Set("Content-Type", "image/jpeg")
		w.Write([]byte("\xff\xd8\xff\xe0" + strings.Repeat("8", 64)))
	})
	return srv
}

func newAtomicEngine(t *testing.T, srv *httptest.Server, notify Notifier) (*Engine, *DB, string) {
	t.Helper()
	dir := t.TempDir()
	db, err := OpenDB(filepath.Join(dir, "notes.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	imgDir := filepath.Join(dir, "images")
	os.MkdirAll(imgDir, 0o755)
	client := NewClient()
	client.SetBase(srv.URL, srv.URL)
	eng := &Engine{DB: db, Client: client, ImagesDir: imgDir, Concurrency: 1, ThrottleMs: 0, Notify: notify}
	return eng, db, imgDir
}

// 云端已经删掉的图（404）不能挡着笔记完成，也不能每轮都去撞一次。
func TestSyncGoneImageMarkedAndNotRetried(t *testing.T) {
	s := &imageServer{status: http.StatusNotFound}
	srv := newImageServer(t, s, "☺ gone-img-0001<0/>< />")

	eng, db, _ := newAtomicEngine(t, srv, nil)
	stats, err := eng.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if stats.Added != 1 {
		t.Fatalf("笔记应入库：%+v", stats)
	}
	// 404 的图不算「没下完」——它已经明确不存在了，笔记可以完成
	if stats.Incomplete != 0 {
		t.Fatalf("云端已失效的图不该拖住完成位：%+v", stats)
	}
	imgs, _ := db.ImagesFor("777")
	if len(imgs) != 1 || imgs[0].Status != ImageGone {
		t.Fatalf("应记一条 gone 状态：%+v", imgs)
	}
	if n, _ := db.GetNote("777"); !n.ImagesComplete {
		t.Fatal("只有一张失效图时，笔记应视为完成")
	}
	// 第二轮：正文和图都不该再请求
	before := atomic.LoadInt32(&s.imgHits)
	second, err := eng.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got := atomic.LoadInt32(&s.imgHits); got != before {
		t.Fatalf("gone 的图被重复请求了：%d → %d", before, got)
	}
	if second.Skipped != 1 {
		t.Fatalf("第二轮应跳过：%+v", second)
	}
}

// 图片失败必须带 fileId 与 HTTP 状态码进同步日志，并且笔记保持「未完成」。
func TestSyncLogsImageFailureWithStatus(t *testing.T) {
	var (
		mu   sync.Mutex
		logs []string
	)
	notify := func(event string, payload any) {
		if event != "sync:log" {
			return
		}
		m, _ := payload.(map[string]any)
		mu.Lock()
		logs = append(logs, fmt.Sprint(m["message"]))
		mu.Unlock()
	}
	s := &imageServer{status: http.StatusInternalServerError}
	srv := newImageServer(t, s, "☺ flaky-img-0002<0/>< />")

	eng, db, _ := newAtomicEngine(t, srv, notify)
	stats, err := eng.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if stats.Incomplete != 1 {
		t.Fatalf("图没下来，笔记应记为未完成：%+v", stats)
	}
	if n, _ := db.GetNote("777"); n.ImagesComplete {
		t.Fatal("图片全挂了还标完成，就是半成品状态")
	}
	mu.Lock()
	joined := strings.Join(logs, "\n")
	mu.Unlock()
	if !strings.Contains(joined, "flaky-img-0002") || !strings.Contains(joined, "HTTP 500") {
		t.Fatalf("日志里要同时有 fileId 与状态码，实际：\n%s", joined)
	}
}

// 即使顶栏选的是「测试 · 最新 10 条」，本地缺图的老笔记也要优先补完。
func TestSyncPrioritizesLocalMissingImagesOutsideRange(t *testing.T) {
	var imgHits int32
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	defer srv.Close()

	entries := make([]string, 0, 15)
	for i := 0; i < 15; i++ {
		entries = append(entries, fmt.Sprintf(
			`{"id":"%d","folderId":"77","modifyDate":%d,"snippet":"第%d条"}`, 1000+i, 1766000000000-i*1000, i))
	}
	mux.HandleFunc("/note/full/page/", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"data":{"folders":[{"id":"77","subject":"工作"}],"entries":[%s],"lastPage":true}}`,
			strings.Join(entries, ","))
	})
	mux.HandleFunc("/note/note/", func(w http.ResponseWriter, r *http.Request) {
		id := strings.Trim(strings.TrimPrefix(r.URL.Path, "/note/note/"), "/")
		fmt.Fprintf(w, `{"data":{"id":"%s","subject":"标题 %s","content":"<text>正文 %s</text>","folderId":77,"modifyDate":1766000000000}}`, id, id, id)
	})
	mux.HandleFunc("/file/full", func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&imgHits, 1)
		w.Header().Set("Content-Type", "image/jpeg")
		w.Write([]byte("\xff\xd8\xff\xe0" + strings.Repeat("6", 64)))
	})

	dir := t.TempDir()
	db, err := OpenDB(filepath.Join(dir, "notes.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	imgDir := filepath.Join(dir, "images")
	os.MkdirAll(imgDir, 0o755)

	// 一条早就入库、正文没变、只差图的老笔记：它不在最新 10 条里
	if err := db.UpsertNote(Note{
		ID: "old-1", FolderID: "77", Title: "老笔记", Content: "☺ old-img-0003<0/>< />",
		ImageCount: 1, ImageRefs: []string{"old-img-0003"}, ImagesComplete: false,
		ModifiedAt: 1600000000000, Source: "cloud",
	}); err != nil {
		t.Fatal(err)
	}

	client := NewClient()
	client.SetBase(srv.URL, srv.URL)
	eng := &Engine{DB: db, Client: client, ImagesDir: imgDir, Concurrency: 1, ThrottleMs: 0}
	stats, err := eng.RunWith(context.Background(), SyncOptions{Range: RangeLatest10})
	if err != nil {
		t.Fatal(err)
	}
	if stats.Added != 10 {
		t.Fatalf("安全模式应只抓 10 条正文，实际 %+v", stats)
	}
	if stats.Backfilled != 1 || stats.Images != 1 {
		t.Fatalf("范围外的缺图笔记也要优先补全：%+v", stats)
	}
	if atomic.LoadInt32(&imgHits) != 1 {
		t.Fatalf("应该只请求这一张图，实际 %d 次", imgHits)
	}
	n, err := db.GetNote("old-1")
	if err != nil {
		t.Fatal(err)
	}
	if !n.ImagesComplete {
		t.Fatal("补完图后完成位应翻正")
	}
	imgs, _ := db.ImagesFor("old-1")
	if len(imgs) != 1 || imgs[0].Name == "" {
		t.Fatalf("图片映射没写库：%+v", imgs)
	}
	if _, err := os.Stat(filepath.Join(imgDir, imgs[0].Name)); err != nil {
		t.Fatalf("图片文件不在：%v", err)
	}
}

// 单条笔记的正文与图片在同一次抓取里完成：图片全成功时才算完成位为真。
func TestSyncMarksCompleteWhenAllImagesArrive(t *testing.T) {
	var mu sync.Mutex
	var synced []NoteSyncedEvent
	notify := func(event string, payload any) {
		if event == "sync:note_synced" {
			ev, _ := payload.(NoteSyncedEvent)
			mu.Lock()
			synced = append(synced, ev)
			mu.Unlock()
		}
	}
	s := &imageServer{status: http.StatusOK}
	srv := newImageServer(t, s, "文字在前 ☺ ok-img-0004<0/>< />")
	eng, db, imgDir := newAtomicEngine(t, srv, notify)

	stats, err := eng.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if stats.Images != 1 || stats.Incomplete != 0 {
		t.Fatalf("图文应一次抓齐：%+v", stats)
	}
	n, _ := db.GetNote("777")
	if !n.ImagesComplete || n.ImageCount != 1 {
		t.Fatalf("完成位/引用数不对：%+v", n)
	}
	// 标题里有文字，就不该再挂 [图片]
	if n.Title != "文字在前" {
		t.Fatalf("标题应为正文文字，实际 %q", n.Title)
	}
	imgs, _ := db.ImagesFor("777")
	if len(imgs) != 1 {
		t.Fatalf("图片记录不对：%+v", imgs)
	}
	if _, err := os.Stat(filepath.Join(imgDir, imgs[0].Name)); err != nil {
		t.Fatalf("图片没落盘：%v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(synced) != 1 || synced[0].ImageCount != 1 {
		t.Fatalf("逐条事件里的图片数不对：%+v", synced)
	}
}

// 纯图片笔记：标题只有一个「[图片]」，不能变成四个。
func TestSyncPureImageNoteSingleTokenTitle(t *testing.T) {
	s := &imageServer{status: http.StatusOK}
	srv := newImageServer(t, s, "☺ img-a-0005<0/>< />\n☺ img-b-0006<0/>< />\n☺ img-c-0007<0/>< />")
	eng, db, _ := newAtomicEngine(t, srv, nil)

	if _, err := eng.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	n, _ := db.GetNote("777")
	if n.Title != "[图片]" {
		t.Fatalf("纯图片笔记标题应为单个 [图片]，实际 %q", n.Title)
	}
	if n.ImageCount != 3 {
		t.Fatalf("三张图都应记进引用数，实际 %d", n.ImageCount)
	}
}
