package minote

import (
	"archive/zip"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode"
)

// 导出模式：
//
//	merge  按文件夹合并为一个 Markdown + images/
//	single 每条笔记一个 Markdown + images/
//	zip    标准 ZIP（同样按文件夹合并，用 archive/zip 直接写盘）
const (
	ModeMerge  = "merge"
	ModeSingle = "single"
	ModeZip    = "zip"
)

// ExportOptions 是导出弹窗的入参。
type ExportOptions struct {
	Dir           string   `json:"dir"`
	Mode          string   `json:"mode"`
	FolderIDs     []string `json:"folderIds"` // 空 = 全量
	IncludeImages bool     `json:"includeImages"`
	TitleStyle    string   `json:"titleStyle"`
	Frontmatter   bool     `json:"frontmatter"`
	ImageFolder   string   `json:"imageFolder"`
	ZipName       string   `json:"zipName"`
}

// ExportResult 汇总导出结果。
type ExportResult struct {
	Mode     string `json:"mode"`
	Notes    int    `json:"notes"`
	Files    int    `json:"files"`
	Images   int    `json:"images"`
	Path     string `json:"path"`
	Bytes    int64  `json:"bytes"`
	Duration string `json:"duration"`
	Skipped  int    `json:"skipped"`
	Message  string `json:"message"`
}

// NoteMarkdown 生成单条笔记的 Markdown（含可选 frontmatter 与标题行）。
func NoteMarkdown(n Note, opt ExportOptions, images map[string]string) string {
	bodyMD := BodyToMarkdown(n.Content, RenderOptions{Images: func(ref string) (string, bool) {
		name, ok := images[ref]
		return name, ok
	}})
	if n.Private && !n.Decrypted && LooksEncrypted(n.Content) {
		bodyMD = "> （私密笔记未解密。导入带密钥的本地库后重新导出即可还原正文。）"
	}

	var b strings.Builder
	if opt.Frontmatter {
		b.WriteString("---\n")
		b.WriteString("id: " + n.ID + "\n")
		b.WriteString("title: " + yamlSafe(n.Title) + "\n")
		b.WriteString("folder: " + yamlSafe(n.FolderName) + "\n")
		if n.CreatedAt > 0 {
			b.WriteString("created: " + FormatTime(n.CreatedAt) + "\n")
		}
		if n.ModifiedAt > 0 {
			b.WriteString("modified: " + FormatTime(n.ModifiedAt) + "\n")
		}
		b.WriteString(fmt.Sprintf("images: %d\n", n.ImageCount))
		if n.Private {
			b.WriteString("private: true\n")
		}
		b.WriteString("source: " + n.Source + "\n")
		b.WriteString("---\n\n")
	}

	bodyForTitle := bodyMD
	b.WriteString(Heading(n.Title, HasRealTitle(n.Title, bodyForTitle), opt.TitleStyle, bodyForTitle))

	meta := []string{}
	if n.CreatedAt > 0 {
		meta = append(meta, "创建 "+FormatTime(n.CreatedAt))
	}
	if n.ModifiedAt > 0 {
		meta = append(meta, "修改 "+FormatTime(n.ModifiedAt))
	}
	if n.Private {
		if n.Decrypted {
			meta = append(meta, "私密已解密")
		} else {
			meta = append(meta, "私密未解密")
		}
	}
	if len(meta) > 0 {
		b.WriteString("> " + strings.Join(meta, " · ") + "\n\n")
	}
	b.WriteString(bodyMD)
	b.WriteString("\n")
	return b.String()
}

// FormatTime 把毫秒时间戳格式化成 YYYY-MM-DD HH:MM。
func FormatTime(ms int64) string {
	if ms <= 0 {
		return ""
	}
	return time.UnixMilli(ms).Format("2006-01-02 15:04")
}

func yamlSafe(s string) string {
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "\r", " ")
	if s == "" {
		return `""`
	}
	if strings.ContainsAny(s, ":#'\"{}[]&*!|>%@`") {
		return `"` + strings.ReplaceAll(s, `"`, `\"`) + `"`
	}
	return s
}

// SafeFilename 清掉 Windows 非法字符与保留名。
func SafeFilename(s string, fallback string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r < 32:
			continue
		case strings.ContainsRune(`\/:*?"<>|`, r):
			b.WriteRune('_')
		case unicode.IsSpace(r):
			b.WriteRune(' ')
		default:
			b.WriteRune(r)
		}
	}
	out := strings.TrimSpace(b.String())
	out = strings.TrimRight(out, ". ")
	if out == "" {
		out = fallback
	}
	upper := strings.ToUpper(out)
	reserved := []string{"CON", "PRN", "AUX", "NUL", "COM1", "COM2", "COM3", "COM4", "LPT1", "LPT2", "LPT3"}
	for _, r := range reserved {
		if upper == r || strings.HasPrefix(upper, r+".") {
			out = "_" + out
			break
		}
	}
	r := []rune(out)
	if len(r) > 80 {
		out = string(r[:80])
	}
	return out
}

// Export 执行导出。ctx 取消时已写入的文件保留。
func (e *Engine) Export(ctx context.Context, opt ExportOptions) (ExportResult, error) {
	start := time.Now()
	res := ExportResult{Mode: opt.Mode, Path: opt.Dir}
	if opt.Mode == "" {
		opt.Mode = ModeMerge
	}
	if opt.ImageFolder == "" {
		opt.ImageFolder = "images"
	}
	if opt.Dir == "" {
		return res, fmt.Errorf("请先选择输出目录")
	}

	notes, err := e.DB.AllNotes(opt.FolderIDs)
	if err != nil {
		return res, err
	}
	if len(notes) == 0 {
		return res, fmt.Errorf("所选范围没有笔记")
	}

	// 图片计划：只复制真正被引用的图
	idx := NewImageIndex(e.ImagesDir)
	plans := make([]exportPlan, 0, len(notes))
	usedImages := map[string]string{} // 缓存名 -> 源文件
	for _, n := range notes {
		p := exportPlan{note: n, img: map[string]string{}}
		if opt.IncludeImages {
			imgs, _ := e.DB.ImagesFor(n.ID)
			for _, im := range imgs {
				if im.Status == ImageGone {
					continue
				}
				name := im.Name
				src := filepath.Join(e.ImagesDir, name)
				if _, err := os.Stat(src); err != nil {
					// 数据库里的名字对不上磁盘时按 fileId 前缀再找一次
					fixed, ok := idx.Resolve(im.FileID)
					if !ok {
						continue
					}
					name = fixed
					src = filepath.Join(e.ImagesDir, name)
				}
				outName := filepath.ToSlash(filepath.Join(opt.ImageFolder, name))
				p.img[im.FileID] = outName
				if _, ok := usedImages[name]; !ok {
					usedImages[name] = src
					p.files = append(p.files, name)
				}
			}
		}
		plans = append(plans, p)
	}

	if opt.Mode == ModeZip {
		return e.exportZip(ctx, opt, plans, usedImages, res, start)
	}
	return e.exportFiles(ctx, opt, plans, usedImages, res, start)
}

type exportPlan struct {
	note  Note
	img   map[string]string // ref -> 导出用的相对路径
	files []string
}

func (e *Engine) exportFiles(ctx context.Context, opt ExportOptions, plans []exportPlan,
	used map[string]string, res ExportResult, start time.Time) (ExportResult, error) {

	if err := os.MkdirAll(opt.Dir, 0o755); err != nil {
		return res, err
	}
	imgDir := filepath.Join(opt.Dir, opt.ImageFolder)
	imgWritten := map[string]bool{}

	if opt.IncludeImages {
		for name, src := range used {
			if ctx.Err() != nil {
				return res, ctx.Err()
			}
			if err := copyFile(src, filepath.Join(imgDir, name)); err != nil {
				return res, fmt.Errorf("复制图片 %s 失败: %w", name, err)
			}
			imgWritten[name] = true
			res.Images++
		}
	}

	if opt.Mode == ModeSingle {
		seen := map[string]bool{}
		var index []string
		for _, p := range plans {
			if ctx.Err() != nil {
				return res, ctx.Err()
			}
			date := "0000-00-00"
			if p.note.CreatedAt > 0 {
				date = time.UnixMilli(p.note.CreatedAt).Format("2006-01-02")
			}
			title := p.note.Title
			if strings.TrimSpace(title) == "" || title == "无标题" {
				title = p.note.Snippet
			}
			base := SafeFilename(date+"_"+title, "note_"+p.note.ID)
			name := base + ".md"
			for i := 2; seen[name]; i++ {
				name = fmt.Sprintf("%s_%d.md", base, i)
			}
			seen[name] = true
			md := NoteMarkdown(p.note, opt, p.img)
			if err := os.WriteFile(filepath.Join(opt.Dir, name), []byte(md), 0o644); err != nil {
				return res, err
			}
			res.Files++
			res.Notes++
			index = append(index, fmt.Sprintf("- [%s](%s) — %s", fallbackTitle(p.note), name, FormatTime(p.note.ModifiedAt)))
			e.progress("export", res.Notes, len(plans), p.note.Title, "")
		}
		idx := "# 小米笔记导出\n\n共 " + fmt.Sprint(res.Notes) + " 条。\n\n" + strings.Join(index, "\n") + "\n"
		if err := os.WriteFile(filepath.Join(opt.Dir, "index.md"), []byte(idx), 0o644); err != nil {
			return res, err
		}
		res.Files++
	} else {
		byFolder := map[string][]exportPlan{}
		var order []string
		for _, p := range plans {
			key := p.note.FolderName
			if key == "" {
				key = "未分类"
			}
			if _, ok := byFolder[key]; !ok {
				order = append(order, key)
			}
			byFolder[key] = append(byFolder[key], p)
		}
		sort.SliceStable(order, func(i, j int) bool {
			if (order[i] == "未分类") != (order[j] == "未分类") {
				return order[j] == "未分类"
			}
			return order[i] < order[j]
		})
		var index []string
		usedNames := map[string]bool{}
		for _, folder := range order {
			if ctx.Err() != nil {
				return res, ctx.Err()
			}
			var b strings.Builder
			b.WriteString("# " + folder + "\n\n")
			b.WriteString(fmt.Sprintf("> 共 %d 条 · 导出时间 %s\n\n", len(byFolder[folder]), time.Now().Format("2006-01-02 15:04")))
			for i, p := range byFolder[folder] {
				if i > 0 {
					b.WriteString("\n---\n\n")
				}
				b.WriteString(NoteMarkdown(p.note, opt, p.img))
				res.Notes++
			}
			base := SafeFilename(folder, "未分类")
			name := base + ".md"
			for i := 2; usedNames[name]; i++ {
				name = fmt.Sprintf("%s_%d.md", base, i)
			}
			usedNames[name] = true
			if err := os.WriteFile(filepath.Join(opt.Dir, name), []byte(b.String()), 0o644); err != nil {
				return res, err
			}
			res.Files++
			index = append(index, fmt.Sprintf("- [%s](%s) — %d 条", folder, name, len(byFolder[folder])))
			e.progress("export", res.Files, len(order), folder, "")
		}
		idx := "# 小米笔记导出\n\n共 " + fmt.Sprint(res.Notes) + " 条，按文件夹合并。\n\n" + strings.Join(index, "\n") + "\n"
		if err := os.WriteFile(filepath.Join(opt.Dir, "index.md"), []byte(idx), 0o644); err != nil {
			return res, err
		}
		res.Files++
	}

	res.Bytes = dirSize(opt.Dir)
	res.Duration = time.Since(start).Round(time.Millisecond).String()
	res.Message = fmt.Sprintf("已导出 %d 条笔记、%d 张图片到 %s", res.Notes, res.Images, opt.Dir)
	return res, nil
}

func (e *Engine) exportZip(ctx context.Context, opt ExportOptions, plans []exportPlan,
	used map[string]string, res ExportResult, start time.Time) (ExportResult, error) {

	if err := os.MkdirAll(opt.Dir, 0o755); err != nil {
		return res, err
	}
	name := strings.TrimSpace(opt.ZipName)
	if name == "" {
		name = "小米笔记_" + time.Now().Format("20060102_1504")
	}
	name = strings.TrimSuffix(SafeFilename(name, "小米笔记"), ".zip") + ".zip"
	outPath := filepath.Join(opt.Dir, name)

	f, err := os.Create(outPath)
	if err != nil {
		return res, err
	}
	defer f.Close()
	zw := zip.NewWriter(f)
	written := map[string]bool{}

	add := func(path string, data []byte) error {
		if _, dup := written[path]; dup {
			return nil
		}
		written[path] = true
		w, err := zw.Create(path)
		if err != nil {
			return err
		}
		_, err = w.Write(data)
		return err
	}

	// 图片先入包，落盘顺序稳定
	names := make([]string, 0, len(used))
	for n := range used {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		src := used[n]
		data, err := os.ReadFile(src)
		if err != nil {
			continue
		}
		if err := add(opt.ImageFolder+"/"+n, data); err != nil {
			return res, err
		}
		res.Images++
	}

	byFolder := map[string][]exportPlan{}
	var order []string
	for _, p := range plans {
		key := p.note.FolderName
		if key == "" {
			key = "未分类"
		}
		if _, ok := byFolder[key]; !ok {
			order = append(order, key)
		}
		byFolder[key] = append(byFolder[key], p)
	}
	sort.Strings(order)

	var index []string
	for _, folder := range order {
		if ctx.Err() != nil {
			return res, ctx.Err()
		}
		var b strings.Builder
		b.WriteString("# " + folder + "\n\n")
		for i, p := range byFolder[folder] {
			if i > 0 {
				b.WriteString("\n---\n\n")
			}
			// 包内图片路径统一指向 images/
			md := NoteMarkdown(p.note, opt, p.img)
			b.WriteString(md)
			res.Notes++
		}
		entry := SafeFilename(folder, "未分类") + "/" + SafeFilename(folder, "未分类") + ".md"
		if err := add(entry, []byte(b.String())); err != nil {
			return res, err
		}
		res.Files++
		index = append(index, fmt.Sprintf("- [%s](%s) — %d 条", folder, entry, len(byFolder[folder])))
	}
	if err := add("index.md", []byte("# 小米笔记导出\n\n共 "+fmt.Sprint(res.Notes)+" 条。\n\n"+strings.Join(index, "\n")+"\n")); err != nil {
		return res, err
	}
	res.Files++
	if err := zw.Close(); err != nil {
		return res, err
	}
	if info, err := os.Stat(outPath); err == nil {
		res.Bytes = info.Size()
	}
	res.Path = outPath
	res.Duration = time.Since(start).Round(time.Millisecond).String()
	res.Message = fmt.Sprintf("已打包 %d 条笔记、%d 张图片", res.Notes, res.Images)
	return res, nil
}

func fallbackTitle(n Note) string {
	if strings.TrimSpace(n.Title) != "" && n.Title != "无标题" {
		return n.Title
	}
	if n.Snippet != "" {
		return n.Snippet
	}
	return "无标题"
}

func copyFile(src, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

func dirSize(dir string) int64 {
	var n int64
	_ = filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if info, err := d.Info(); err == nil {
			n += info.Size()
		}
		return nil
	})
	return n
}
