package minote

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

type syncFixture struct {
	mu       sync.Mutex
	modify   map[string]int64
	content  map[string]string
	requests int
}

func newSyncServer(t *testing.T, fx *syncFixture) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	mux.HandleFunc("/note/full/page/", func(w http.ResponseWriter, r *http.Request) {
		fx.mu.Lock()
		fx.requests++
		fx.mu.Unlock()
		tag := r.URL.Query().Get("syncTag")
		w.Header().Set("Content-Type", "application/json")
		fx.mu.Lock()
		modA, modB, modC := fx.modify["1234567890123456789"], fx.modify["2"], fx.modify["3"]
		fx.mu.Unlock()
		switch tag {
		case "":
			// 大整数 id 必须原样保留，不能被 float64 吃掉精度
			fmt.Fprintf(w, `{"data":{"folders":[{"id":101,"subject":"工作"}],
				"entries":[{"id":1234567890123456789,"folderId":101,"modifyDate":%d,"snippet":"周报"},
				           {"id":2,"folderId":101,"modifyDate":%d,"snippet":"无标题笔记"}],
				"lastPage":false,"syncTag":"t1"}}`, modA, modB)
		case "t1":
			fmt.Fprintf(w, `{"D":{"folders":[{"id":-4,"subject":"私密笔记"}],
				"list":[{"id":3,"folderId":-4,"modifyDate":%d,"snippet":"私密"}],
				"lastPage":true}}`, modC)
		default:
			w.Write([]byte(`{"data":{"entries":[],"lastPage":true}}`))
		}
	})
	mux.HandleFunc("/file/full", func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.Query().Get("type"); got != "note_img" {
			t.Errorf("type 应为 note_img，实际 %q", got)
		}
		// 真接口先回 302 到 CDN，图片本体在后面那一跳
		http.Redirect(w, r, srv.URL+"/cdn/"+r.URL.Query().Get("fileid"), http.StatusFound)
	})
	mux.HandleFunc("/cdn/", func(w http.ResponseWriter, r *http.Request) {
		if c := r.Header.Get("Cookie"); c != "" {
			t.Errorf("CDN 跳转不该再带小米 Cookie，实际 %q", c)
		}
		w.Header().Set("Content-Type", "image/png")
		w.Write([]byte("\x89PNG\r\n\x1a\n" + strings.Repeat("1", 40)))
	})
	mux.HandleFunc("/note/note/", func(w http.ResponseWriter, r *http.Request) {
		id := strings.Trim(strings.TrimPrefix(r.URL.Path, "/note/note/"), "/")
		fx.mu.Lock()
		defer fx.mu.Unlock()
		content, ok := fx.content[id]
		if !ok {
			w.WriteHeader(404)
			return
		}
		body := map[string]any{
			"data": map[string]any{
				"id":         id,
				"subject":    "标题 " + id,
				"content":    content,
				"folderId":   101,
				"modifyDate": fx.modify[id],
				"createDate": 1764900000000,
			},
		}
		json.NewEncoder(w).Encode(body)
	})
	return srv
}

func TestSyncIncremental(t *testing.T) {
	dir := t.TempDir()
	db, err := OpenDB(filepath.Join(dir, "notes.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	imgDir := filepath.Join(dir, "images")
	os.MkdirAll(imgDir, 0o755)

	fx := &syncFixture{
		modify: map[string]int64{
			"1234567890123456789": 1765000000000,
			"2":                   1765000100000,
			"3":                   1765000200000,
		},
		content: map[string]string{
			"1234567890123456789": `<text indent="1">本周完成 A</text><img fileid="f1"/>`,
			"2":                   `<text indent="1">没有标题的正文</text>`,
			"3":                   `<text indent="1">私密内容</text>`,
		},
	}
	srv := newSyncServer(t, fx)
	client := NewClient()
	client.SetBase(srv.URL, srv.URL)

	eng := &Engine{DB: db, Client: client, ImagesDir: imgDir, Concurrency: 2, ThrottleMs: 0}
	stats, err := eng.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if stats.Total != 3 || stats.Added != 3 || stats.Failed != 0 {
		t.Fatalf("首轮统计不对: %+v", stats)
	}
	if stats.Images != 1 {
		t.Errorf("图片数 %d，期望 1", stats.Images)
	}

	// 大整数 id 必须逐字节保留
	if _, err := db.GetNote("1234567890123456789"); err != nil {
		t.Fatalf("大整数 id 丢失: %v", err)
	}

	// 第二轮：全都没改，应全部跳过
	stats2, err := eng.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if stats2.Skipped != 3 || stats2.Added != 0 || stats2.Updated != 0 {
		t.Fatalf("增量跳过不对: %+v", stats2)
	}

	// 改一条：modifyDate 前进 + 正文变化
	fx.mu.Lock()
	fx.modify["2"] = 1765000999000
	fx.content["2"] = `<text indent="1">改过的正文</text>`
	fx.mu.Unlock()

	stats3, err := eng.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if stats3.Updated != 1 || stats3.Skipped != 2 {
		t.Fatalf("改动检测不对: %+v", stats3)
	}
	n, _ := db.GetNote("2")
	if !strings.Contains(n.Content, "改过的正文") {
		t.Fatalf("正文没更新: %s", n.Content)
	}
	if n.ModifiedAt != 1765000999000 {
		t.Fatalf("modifyDate 没更新: %d", n.ModifiedAt)
	}

	// 搜一次，确认索引可用
	list, _, _ := db.NotesInFolder("101", "改过", "modified", "desc")
	if len(list) != 1 {
		t.Fatalf("检索命中 %d 条", len(list))
	}
}

func TestSyncDetectsAuthExpired(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(401)
		w.Write([]byte(`{"code":70016,"desc":"expired"}`))
	}))
	defer srv.Close()
	db, _ := OpenDB(filepath.Join(t.TempDir(), "n.db"))
	defer db.Close()
	client := NewClient()
	client.SetBase(srv.URL, srv.URL)
	eng := &Engine{DB: db, Client: client, ImagesDir: t.TempDir(), Concurrency: 1}
	_, err := eng.Run(context.Background())
	if err == nil || !IsAuthExpired(err) {
		t.Fatalf("应识别为登录失效，得到 %v", err)
	}
}

func TestImageRefs(t *testing.T) {
	body := `<text>a</text><img fileid="f1"/><img src="https://cdn.example.com/x.jpg"/><img src="images/local.jpg"/>`
	refs := imageRefs(body)
	if len(refs) != 2 {
		t.Fatalf("应抽出 2 个远端引用，得到 %v", refs)
	}
	if refs[0] != "f1" || !strings.HasPrefix(refs[1], "https://") {
		t.Fatalf("引用顺序不对: %v", refs)
	}
}
