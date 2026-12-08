package minote

import (
	"archive/zip"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func seedDB(t *testing.T) (*DB, string) {
	t.Helper()
	dir := t.TempDir()
	db, err := OpenDB(filepath.Join(dir, "notes.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })

	if err := db.UpsertFolder(Folder{ID: "10", Name: "工作", Kind: "user"}); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertFolder(Folder{ID: "20", Name: "生活/日常", Kind: "user"}); err != nil {
		t.Fatal(err)
	}
	notes := []Note{
		{ID: "1", FolderID: "10", Title: "周报", Content: `<text indent="1">本周完成 A、B、C</text>`,
			ModifiedAt: 1765000000000, CreatedAt: 1764900000000, ImageCount: 1},
		{ID: "2", FolderID: "10", Title: "", Content: `<text indent="1">这是一条没有标题的笔记</text>`,
			ModifiedAt: 1765000100000, CreatedAt: 1764900000000},
		{ID: "3", FolderID: "20", Title: "买菜清单", Content: `<text indent="1">番茄</text><input type="checkbox" level="2"/>`,
			ModifiedAt: 1765000200000, CreatedAt: 1764900000000},
	}
	for _, n := range notes {
		n.Source = "cloud"
		n.Plain = PlainText(n.Content)
		if err := db.UpsertNote(n); err != nil {
			t.Fatal(err)
		}
	}

	// 一张真实的小 PNG，走图片导出分支
	imgDir := filepath.Join(dir, "images")
	os.MkdirAll(imgDir, 0o755)
	png := []byte("\x89PNG\r\n\x1a\n" + strings.Repeat("0", 64))
	os.WriteFile(filepath.Join(imgDir, "1_abc.png"), png, 0o644)
	if err := db.UpsertImage(Image{NoteID: "1", FileID: "abc", Name: "1_abc.png", Ext: ".png", Size: int64(len(png))}); err != nil {
		t.Fatal(err)
	}
	return db, dir
}

func TestExportMerge(t *testing.T) {
	db, dir := seedDB(t)
	eng := &Engine{DB: db, ImagesDir: filepath.Join(dir, "images")}
	out := filepath.Join(dir, "out-merge")
	res, err := eng.Export(context.Background(), ExportOptions{
		Dir: out, Mode: ModeMerge, IncludeImages: true, TitleStyle: "placeholder",
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Notes != 3 || res.Images != 1 {
		t.Fatalf("统计不对: %+v", res)
	}
	work, err := os.ReadFile(filepath.Join(out, "工作.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(work), "## 周报") {
		t.Errorf("标题行缺失:\n%s", work)
	}
	if !strings.Contains(string(work), "无标题</span>") {
		t.Errorf("无标题占位缺失:\n%s", work)
	}
	if _, err := os.Stat(filepath.Join(out, "images", "1_abc.png")); err != nil {
		t.Errorf("图片未复制: %v", err)
	}
	if _, err := os.Stat(filepath.Join(out, "index.md")); err != nil {
		t.Errorf("index.md 缺失")
	}
}

func TestExportSingle(t *testing.T) {
	db, dir := seedDB(t)
	eng := &Engine{DB: db, ImagesDir: filepath.Join(dir, "images")}
	out := filepath.Join(dir, "out-single")
	res, err := eng.Export(context.Background(), ExportOptions{
		Dir: out, Mode: ModeSingle, IncludeImages: false, TitleStyle: "plain",
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Files != 4 { // 3 条 + index.md
		t.Errorf("文件数 %d，期望 4", res.Files)
	}
	entries, _ := os.ReadDir(out)
	if len(entries) < 3 {
		t.Errorf("逐条模式文件太少: %d", len(entries))
	}
}

func TestExportZip(t *testing.T) {
	db, dir := seedDB(t)
	eng := &Engine{DB: db, ImagesDir: filepath.Join(dir, "images")}
	out := filepath.Join(dir, "out-zip")
	res, err := eng.Export(context.Background(), ExportOptions{
		Dir: out, Mode: ModeZip, IncludeImages: true, TitleStyle: "blank",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(res.Path, ".zip") {
		t.Fatalf("zip 路径不对: %s", res.Path)
	}
	zr, err := zip.OpenReader(res.Path)
	if err != nil {
		t.Fatalf("zip 打不开: %v", err)
	}
	defer zr.Close()
	names := map[string]bool{}
	for _, f := range zr.File {
		names[f.Name] = true
	}
	for _, want := range []string{"index.md", "images/1_abc.png"} {
		if !names[want] {
			t.Errorf("zip 缺少 %s（现有 %v）", want, names)
		}
	}
	if !strings.Contains(strings.Join(keys(names), ","), "工作") {
		t.Errorf("zip 里没有文件夹条目: %v", names)
	}
}

func TestSafeFilename(t *testing.T) {
	cases := map[string]string{
		`工作: 2026/计划?`: "工作_ 2026_计划_",
		"CON":          "_CON",
		"   ":          "笔记",
		"正常名称":         "正常名称",
	}
	for in, want := range cases {
		if got := SafeFilename(in, "笔记"); got != want {
			t.Errorf("SafeFilename(%q)=%q want %q", in, got, want)
		}
	}
}

func TestExportEmpty(t *testing.T) {
	dir := t.TempDir()
	db, err := OpenDB(filepath.Join(dir, "empty.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	eng := &Engine{DB: db, ImagesDir: dir}
	if _, err := eng.Export(context.Background(), ExportOptions{Dir: filepath.Join(dir, "o"), Mode: ModeMerge}); err == nil {
		t.Fatal("空库导出应报错")
	}
}

func keys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
