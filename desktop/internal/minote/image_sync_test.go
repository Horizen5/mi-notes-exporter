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
	"sync/atomic"
	"testing"
)

// 图片链路的核心回归：正文里的 ☺ 占位符能不能抽出来。
func TestImageRefsCaretPlaceholder(t *testing.T) {
	body := "看这张图\n☺ 1155618816.AVRj-x7bQ<0/>< />\n再一张 ☺ " + strings.Repeat("a", 40) + "\n<img fileid=\"f1\"/>"
	refs := imageRefs(body)
	want := []string{"f1", "1155618816.AVRj-x7bQ", strings.Repeat("a", 40)}
	if len(refs) != len(want) {
		t.Fatalf("应抽出 %d 个引用，实际 %v", len(want), refs)
	}
	for i, w := range want {
		if refs[i] != w {
			t.Errorf("第 %d 个引用是 %q，期望 %q（全量 %v）", i, refs[i], w, refs)
		}
	}
	// 同一张图换个写法出现两次也不能重复下载
	dup := imageRefs("<img fileid=\"f1\"/><img src=\"f1\"/>")
	if len(dup) != 1 {
		t.Errorf("重复引用应去重，实际 %v", dup)
	}
}

// setting 有时是对象，有时是一段被转义的 JSON 字符串，两种都得认；
// 非图片资源（语音之类）不能混进下载队列。
func TestSettingImageRefs(t *testing.T) {
	inner := `{"data":[{"fileId":"img-aaa","type":"note_img"},{"fileId":"voice-1","type":"note_audio"}]}`
	node := map[string]any{
		"setting": map[string]any{"data": []any{
			map[string]any{"fileId": "img-bbb", "mimeType": "image/jpeg"},
			map[string]any{"fileId": "img-ccc"},
		}},
	}
	got := settingImageRefs(node)
	if len(got) != 2 || got[0] != "img-bbb" || got[1] != "img-ccc" {
		t.Fatalf("对象形态的 setting 抽取不对：%v", got)
	}

	escaped := map[string]any{"setting": inner}
	got = settingImageRefs(escaped)
	if len(got) != 1 || got[0] != "img-aaa" {
		t.Fatalf("字符串形态的 setting 抽取不对（应只剩图片资源）：%v", got)
	}
}

// 图片请求必须打到 /file/full?type=note_img&fileid=，带齐 Cookie 与 Referer，
// 能跟 302 到 CDN，并按 Content-Type 落盘。
func TestDownloadImageFollowsRedirect(t *testing.T) {
	var mux http.ServeMux
	srv := httptest.NewServer(&mux)
	defer srv.Close()

	mux.HandleFunc("/file/full", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("type") != "note_img" {
			t.Errorf("type 应为 note_img，实际 %q", q.Get("type"))
		}
		if q.Get("fileid") != "1155618816.AVRj-x7bQ" {
			t.Errorf("fileid 没透传，实际 %q", q.Get("fileid"))
		}
		for _, name := range []string{"userId", "cUserId", "serviceToken", "deviceId", "uLocale"} {
			if c, err := r.Cookie(name); err != nil || c.Value == "" {
				t.Errorf("请求缺少 Cookie %s：%v", name, err)
			}
		}
		if got := r.Header.Get("Referer"); !strings.Contains(got, "i.mi.com/note/h5") {
			t.Errorf("Referer 不对：%q", got)
		}
		http.Redirect(w, r, srv.URL+"/cdn/img.webp", http.StatusFound)
	})
	mux.HandleFunc("/cdn/img.webp", func(w http.ResponseWriter, r *http.Request) {
		if c := r.Header.Get("Cookie"); c != "" {
			t.Errorf("CDN 这一跳不该带 Cookie：%q", c)
		}
		w.Header().Set("Content-Type", "image/webp")
		w.Write([]byte("RIFF\x24\x00\x00\x00WEBPVP8 " + strings.Repeat("\x00", 16)))
	})

	dir := t.TempDir()
	db, err := OpenDB(filepath.Join(dir, "notes.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	imgDir := filepath.Join(dir, "images")

	client := NewClient()
	client.SetBase(srv.URL, srv.URL)
	client.SetCookie("userId", "42")
	client.SetCookie("cUserId", "c42")
	client.SetCookie("serviceToken", "tok")
	client.SetCookie("deviceId", "dev-1")
	client.SetCookie("uLocale", "zh_CN")

	eng := &Engine{DB: db, Client: client, ImagesDir: imgDir, ThrottleMs: 0}
	img, err := eng.downloadImage(context.Background(), "note-1", "1155618816.AVRj-x7bQ")
	if err != nil {
		t.Fatalf("下载失败：%v", err)
	}
	if img.Ext != ".webp" {
		t.Errorf("扩展名应按 Content-Type 定为 .webp，实际 %q", img.Ext)
	}
	path := filepath.Join(imgDir, img.Name)
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("图片没落盘：%v", err)
	}
	if img.FileID != "1155618816.AVRj-x7bQ" {
		t.Errorf("fileId 记录不对：%q", img.FileID)
	}
}

// 图片接口 401 时静默续期一次再重试，不能因为一张图把整条同步判过期。
func TestDownloadImageRenewsOn401(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&calls, 1) == 1 {
			w.WriteHeader(http.StatusUnauthorized)
			w.Write([]byte(`{"code":70016}`))
			return
		}
		w.Header().Set("Content-Type", "image/png")
		w.Write([]byte("\x89PNG\r\n\x1a\n" + strings.Repeat("7", 32)))
	}))
	defer srv.Close()

	client := NewClient()
	client.SetBase(srv.URL, srv.URL)
	client.SetCookie("serviceToken", "old")
	client.SetRenewHook(func(ctx context.Context) error {
		client.SetCookie("serviceToken", "new")
		return nil
	})
	dir := t.TempDir()
	db, _ := OpenDB(filepath.Join(dir, "n.db"))
	defer db.Close()
	eng := &Engine{DB: db, Client: client, ImagesDir: filepath.Join(dir, "images"), ThrottleMs: 0}

	img, err := eng.downloadImage(context.Background(), "note-2", "abc-def-123456")
	if err != nil {
		t.Fatalf("续期后应下载成功，得到 %v", err)
	}
	if img.Ext != ".png" {
		t.Errorf("扩展名不对：%q", img.Ext)
	}
	if calls != 2 {
		t.Errorf("应该请求两次（401 + 重试），实际 %d", calls)
	}
}

// 正文一个字都不提图片、图片清单只放在 setting.data 里的笔记，也要下到图。
func TestSyncUsesSettingImageList(t *testing.T) {
	dir := t.TempDir()
	db, err := OpenDB(filepath.Join(dir, "notes.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	imgDir := filepath.Join(dir, "images")
	os.MkdirAll(imgDir, 0o755)

	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	defer srv.Close()

	mux.HandleFunc("/note/full/page/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"data":{"folders":[{"id":9,"subject":"图"}],"entries":[
			{"id":888,"folderId":9,"modifyDate":1765000000000,"snippet":"只有 setting"}],"lastPage":true}}`))
	})
	mux.HandleFunc("/note/note/888/", func(w http.ResponseWriter, r *http.Request) {
		// setting 以转义字符串形式下发，和线上某些版本一致
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"data":{"id":"888","subject":"相册","folderId":9,"modifyDate":1765000000000,
			"content":"今天的照片",
			"setting":"{\"data\":[{\"fileId\":\"only-in-setting\",\"type\":\"note_img\"}]}"}}`))
	})
	mux.HandleFunc("/file/full", func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.Query().Get("fileid"); got != "only-in-setting" {
			t.Errorf("fileid 不对：%q", got)
		}
		w.Header().Set("Content-Type", "image/png")
		w.Write([]byte("\x89PNG\r\n\x1a\n" + strings.Repeat("5", 40)))
	})

	client := NewClient()
	client.SetBase(srv.URL, srv.URL)
	eng := &Engine{DB: db, Client: client, ImagesDir: imgDir, Concurrency: 1, ThrottleMs: 0}
	stats, err := eng.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if stats.Added != 1 || stats.Images != 1 {
		t.Fatalf("setting 里的图没下下来：%+v", stats)
	}
	n, _ := db.GetNote("888")
	if n.ImageCount != 1 {
		t.Errorf("笔记的图片引用数应为 1，实际 %d", n.ImageCount)
	}
	imgs, _ := db.ImagesFor("888")
	if len(imgs) != 1 || imgs[0].FileID != "only-in-setting" {
		t.Fatalf("图片映射不对：%+v", imgs)
	}
}

// 正文接口 401 且续不回来时，统计里要带上 AuthFailed，
// 上层才能在同一次调用里续期后重跑，而不是让用户再点一次「同步」。
func TestSyncFlagsAuthFailures(t *testing.T) {
	dir := t.TempDir()
	db, err := OpenDB(filepath.Join(dir, "notes.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	defer srv.Close()
	mux.HandleFunc("/note/full/page/", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"data":{"entries":[{"id":999,"folderId":1,"modifyDate":1765000000000}],"lastPage":true}}`))
	})
	mux.HandleFunc("/note/note/999/", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		w.Write([]byte(`{"code":70016,"desc":"expired"}`))
	})
	mux.HandleFunc("/note/detail", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		w.Write([]byte(`{"code":70016,"desc":"expired"}`))
	})

	client := NewClient()
	client.SetBase(srv.URL, srv.URL)
	// 故意不装续期钩子：模拟「续不回来」
	eng := &Engine{DB: db, Client: client, ImagesDir: filepath.Join(dir, "images"), Concurrency: 1, ThrottleMs: 0}
	stats, err := eng.Run(context.Background())
	if err != nil {
		t.Fatalf("单条失败不该让整轮同步报错：%v", err)
	}
	if stats.Failed != 1 || !stats.AuthFailed {
		t.Fatalf("应标记 1 条失败且 AuthFailed=true，实际 %+v", stats)
	}
}

// backfillFixture 造一个「笔记正文没变、图片先前下载失败」的场景。
type backfillFixture struct {
	mu       sync.Mutex
	failImgs bool
	folder   string
}

func newBackfillServer(t *testing.T, fx *backfillFixture) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	mux.HandleFunc("/note/full/page/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"data":{"folders":[{"id":9,"subject":"图片文件夹"}],
			"entries":[{"id":777,"folderId":9,"modifyDate":1765000000000,"snippet":"纯图片"}],
			"lastPage":true}}`)
	})
	mux.HandleFunc("/note/note/777/", func(w http.ResponseWriter, r *http.Request) {
		// 正文只留 ☺ 占位符，图片清单另放在 setting.data 里，和线上一致
		body := map[string]any{"data": map[string]any{
			"id": "777", "subject": "[图片]", "folderId": 9, "modifyDate": 1765000000000,
			"content": "☺ img-777-aaaa<0/>< />",
			"setting": map[string]any{"data": []any{
				map[string]any{"fileId": "img-777-aaaa", "type": "note_img"},
			}},
		}}
		json.NewEncoder(w).Encode(body)
	})
	mux.HandleFunc("/file/full", func(w http.ResponseWriter, r *http.Request) {
		fx.mu.Lock()
		fail := fx.failImgs
		fx.mu.Unlock()
		if fail {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "image/jpeg")
		w.Write([]byte("\xff\xd8\xff\xe0" + strings.Repeat("9", 64)))
	})
	return srv
}

// 老笔记：正文没改、图片先前没下下来，第二轮必须自动补下载，
// 「图片缓存」要真的从 0 变 1；而且这条笔记在第一轮绝不能被当成「已同步」。
func TestSyncBackfillsImagesForUnchangedNote(t *testing.T) {
	dir := t.TempDir()
	db, err := OpenDB(filepath.Join(dir, "notes.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	imgDir := filepath.Join(dir, "images")
	os.MkdirAll(imgDir, 0o755)

	fx := &backfillFixture{failImgs: true}
	srv := newBackfillServer(t, fx)
	client := NewClient()
	client.SetBase(srv.URL, srv.URL)
	eng := &Engine{DB: db, Client: client, ImagesDir: imgDir, Concurrency: 1, ThrottleMs: 0}

	first, err := eng.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if first.Added != 1 || first.Images != 0 {
		t.Fatalf("首轮应入库 1 条、图片 0 张，实际 %+v", first)
	}
	if got := db.Stats().Images; got != 0 {
		t.Fatalf("首轮图片缓存应为 0，实际 %d", got)
	}
	// 正文进了库，但图没下来 —— 这条笔记必须明确标成「未完成」，不能算同步完
	n, err := db.GetNote("777")
	if err != nil {
		t.Fatalf("正文应已入库: %v", err)
	}
	if n.ImagesComplete {
		t.Fatal("图片没下全却被标记为已完成，这正是要根治的半成品状态")
	}
	if first.Incomplete != 1 {
		t.Fatalf("统计里应记 1 条未完成，实际 %+v", first)
	}

	// 第二轮：图片接口恢复，正文 modifyDate 没变
	fx.mu.Lock()
	fx.failImgs = false
	fx.mu.Unlock()

	second, err := eng.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	// 缺图笔记不该被 modifyDate 判定放过，必须进补图队列
	if second.Skipped != 0 {
		t.Fatalf("缺图笔记被误当成已同步跳过：%+v", second)
	}
	if second.Backfilled != 1 || second.Images != 1 {
		t.Fatalf("应补全 1 条笔记的 1 张图，实际 %+v", second)
	}
	if second.Incomplete != 0 {
		t.Fatalf("补完后不该再有未完成笔记：%+v", second)
	}
	if got := db.Stats().Images; got != 1 {
		t.Fatalf("补下载后图片缓存应为 1，实际 %d", got)
	}
	imgs, _ := db.ImagesFor("777")
	if len(imgs) != 1 || imgs[0].Name == "" {
		t.Fatalf("图片映射没写库：%+v", imgs)
	}
	if _, err := os.Stat(filepath.Join(imgDir, imgs[0].Name)); err != nil {
		t.Fatalf("补下来的图片文件不在：%v", err)
	}
	if n, _ := db.GetNote("777"); !n.ImagesComplete {
		t.Fatal("图齐了，完成位应该翻正")
	}

	// 第三轮：图都在了，不该再重复下载
	third, err := eng.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if third.Backfilled != 0 || third.Images != 0 {
		t.Fatalf("图片齐了还重复补下载：%+v", third)
	}
	if third.Skipped != 1 {
		t.Fatalf("这一次才该算跳过：%+v", third)
	}
}
