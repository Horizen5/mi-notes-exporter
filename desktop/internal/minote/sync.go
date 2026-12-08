package minote

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// SyncStats 是一次同步的结果汇总。
type SyncStats struct {
	Folders  int    `json:"folders"`
	Total    int    `json:"total"`
	Added    int    `json:"added"`
	Updated  int    `json:"updated"`
	Skipped  int    `json:"skipped"`
	Images   int    `json:"images"`
	Failed   int    `json:"failed"`
	Deleted  int    `json:"deleted"`
	Duration string `json:"duration"`
	Message  string `json:"message"`
}

// indexNote 是云端清单里的一条元数据，只有标题不是正文。
type indexNote struct {
	ID         string
	FolderID   string
	ModifyDate int64
	CreateDate int64
	Snippet    string
}

type indexFolder struct {
	ID    string
	Name  string
	Count int
}

// Engine 负责云端增量同步与图片缓存。
type Engine struct {
	DB        *DB
	Client    *Client
	Notify    Notifier
	ImagesDir string

	Concurrency int
	ThrottleMs  int

	mu       sync.Mutex
	lastSlot time.Time
}

func (e *Engine) emit(event string, v any) {
	if e.Notify != nil {
		e.Notify(event, v)
	}
}

func (e *Engine) progress(phase string, done, total int, note, msg string) {
	e.emit("sync:progress", map[string]any{
		"phase": phase, "done": done, "total": total, "note": note, "message": msg,
	})
}

// Run 拉清单 → 比对 modifyDate → 抓取变化的笔记与图片。
func (e *Engine) Run(ctx context.Context) (SyncStats, error) {
	start := time.Now()
	stats := SyncStats{}

	e.progress("index", 0, 1, "", "读取云端清单…")
	notes, folders, err := e.fetchIndex(ctx)
	if err != nil {
		return stats, err
	}
	stats.Total = len(notes)
	stats.Folders = len(folders)

	for _, f := range folders {
		kind := "user"
		if f.Name == "私密笔记" {
			kind = "private"
		}
		_ = e.DB.UpsertFolder(Folder{ID: f.ID, Name: f.Name, Kind: kind, Order: 0})
	}
	// 未分类兜底：清单里 folderId=0 的笔记也要有归属
	_ = e.DB.UpsertFolder(Folder{ID: "0", Name: "未分类", Kind: "uncategorized", Order: 0})
	_ = e.DB.UpsertFolder(Folder{ID: "-4", Name: "私密笔记", Kind: "private", Order: 0})

	local, err := e.DB.ModifyMap()
	if err != nil {
		return stats, err
	}

	var todo []indexNote
	for _, n := range notes {
		if old, ok := local[n.ID]; ok && old == n.ModifyDate && e.DB.NoteExists(n.ID) {
			stats.Skipped++
			continue
		}
		todo = append(todo, n)
	}
	e.emit("sync:plan", map[string]any{"total": len(notes), "todo": len(todo), "skipped": stats.Skipped})

	failCh := make(chan string, len(todo))
	var done int64
	var mu sync.Mutex
	sem := make(chan struct{}, max(1, e.Concurrency))
	var wg sync.WaitGroup

	for _, meta := range todo {
		meta := meta
		if ctx.Err() != nil {
			break
		}
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			if ctx.Err() != nil {
				return
			}
			added, images, err := e.fetchOne(ctx, meta)
			mu.Lock()
			defer mu.Unlock()
			done++
			stats.Images += images
			if err != nil {
				stats.Failed++
				failCh <- meta.ID + ": " + err.Error()
			} else if added {
				stats.Added++
			} else {
				stats.Updated++
			}
			e.progress("notes", int(done), len(todo), meta.Snippet, "")
			time.Sleep(time.Duration(e.ThrottleMs) * time.Millisecond)
		}()
	}
	wg.Wait()
	close(failCh)

	var firstErr string
	for msg := range failCh {
		if firstErr == "" {
			firstErr = msg
		}
	}

	// 清单完整的场合，清掉云端已删除的笔记（只动 cloud 来源）
	idSet := make(map[string]bool, len(notes))
	for _, n := range notes {
		idSet[n.ID] = true
	}
	if removed, err := e.DB.DeleteNotesNotIn(idSet); err == nil {
		stats.Deleted = removed
	}

	stats.Duration = time.Since(start).Round(time.Millisecond).String()
	now := time.Now().Unix()
	_ = e.DB.SetMeta("last_sync_at", fmt.Sprint(now))
	if firstErr != "" {
		stats.Message = "部分笔记抓取失败，首条：" + firstErr
	} else {
		stats.Message = fmt.Sprintf("同步完成：新增 %d，更新 %d，跳过 %d，图片 %d 张",
			stats.Added, stats.Updated, stats.Skipped, stats.Images)
	}
	e.progress("done", len(todo), len(todo), "", stats.Message)
	return stats, nil
}

// fetchIndex 按 syncTag 游标翻页，兼容 {data:{...}} 与 {R,S,D} 两种外壳。
func (e *Engine) fetchIndex(ctx context.Context) ([]indexNote, []indexFolder, error) {
	var out []indexNote
	folderNames := map[string]string{}
	folderOrder := []string{}
	syncTag := ""
	pages := 0

	for pages < maxIndexPage {
		raw := withQuery(e.Client.baseIMi+PathIndex, map[string]string{
			"ts":      fmt.Sprint(time.Now().UnixMilli()),
			"limit":   fmt.Sprint(pageSize),
			"syncTag": syncTag,
		})
		obj, resp, err := e.Client.GetJSON(ctx, raw, map[string]string{
			"Referer": "https://i.mi.com/note/h5#/",
		})
		if err != nil {
			if pages == 0 {
				return nil, nil, err
			}
			break
		}
		if code, msg := apiCode(obj); code != "" && code != "0" {
			return nil, nil, &APIError{Stage: "云端清单", Status: resp.StatusCode, Code: code, Message: msg, URL: raw}
		}
		p := payload(obj)
		list := p["entries"]
		if list == nil {
			list = p["list"]
		}
		arr, _ := list.([]any)
		if arr == nil && p["entries"] == nil && p["list"] == nil {
			return nil, nil, &APIError{Stage: "云端清单", Message: "响应结构不认识（可能改版）", URL: raw}
		}

		for _, it := range Arr(p, "folders") {
			m, _ := it.(map[string]any)
			id := Str(m["id"])
			name := strings.TrimSpace(Str(m["subject"]))
			if name == "" {
				name = strings.TrimSpace(Str(m["name"]))
			}
			if id == "" || name == "" {
				continue
			}
			if _, seen := folderNames[id]; !seen {
				folderOrder = append(folderOrder, id)
			}
			folderNames[id] = name
		}

		for _, it := range arr {
			m, _ := it.(map[string]any)
			id := Str(m["id"])
			if id == "" {
				continue
			}
			fid := Str(m["folderId"])
			if fid == "" {
				fid = "0"
			}
			out = append(out, indexNote{
				ID:         id,
				FolderID:   fid,
				ModifyDate: Int(m["modifyDate"]),
				CreateDate: Int(m["createDate"]),
				Snippet:    strings.TrimSpace(Str(m["snippet"])),
			})
		}

		pages++
		if b, ok := p["lastPage"].(bool); ok && b {
			break
		}
		next := Str(p["syncTag"])
		if next == "" || next == syncTag {
			break
		}
		syncTag = next
	}

	counts := map[string]int{}
	for _, n := range out {
		counts[n.FolderID]++
	}
	var folders []indexFolder
	for _, id := range folderOrder {
		folders = append(folders, indexFolder{ID: id, Name: folderNames[id], Count: counts[id]})
	}
	return out, folders, nil
}

type detailNote struct {
	ID         string
	FolderID   string
	Title      string
	Content    string
	CreateDate int64
	ModifyDate int64
	Color      string
	Type       int64
	Private    bool
}

// fetchNote 取正文。主接口失败时换一条路径再试一次，两次都失败才报错。
func (e *Engine) fetchNote(ctx context.Context, id string) (detailNote, error) {
	urls := []string{
		withQuery(e.Client.baseIMi+fmt.Sprintf(PathNote, id), map[string]string{"ts": fmt.Sprint(time.Now().UnixMilli())}),
		withQuery(e.Client.baseIMi+fmt.Sprintf(PathNoteAlt, id), map[string]string{"ts": fmt.Sprint(time.Now().UnixMilli())}),
	}
	var lastErr error
	for i, raw := range urls {
		obj, resp, err := e.Client.GetJSON(ctx, raw, map[string]string{
			"Referer": "https://i.mi.com/note/h5#/",
		})
		if err != nil {
			lastErr = err
			continue
		}
		if code, msg := apiCode(obj); code != "" && code != "0" {
			lastErr = &APIError{Stage: "笔记正文", Status: resp.StatusCode, Code: code, Message: msg, URL: raw}
			continue
		}
		d := payload(obj)
		if nested, ok := d["note"].(map[string]any); ok {
			d = nested
		}
		content := Str(d["content"])
		if content == "" {
			content = Str(d["text"])
		}
		if content == "" {
			lastErr = &APIError{Stage: "笔记正文", Message: fmt.Sprintf("第 %d 条通道返回空正文", i+1), URL: raw}
			continue
		}
		fid := Str(d["folderId"])
		if fid == "" {
			fid = "0"
		}
		title := Str(d["subject"])
		if title == "" {
			title = Str(d["title"])
		}
		return detailNote{
			ID:         id,
			FolderID:   fid,
			Title:      strings.TrimSpace(title),
			Content:    content,
			CreateDate: Int(d["createDate"]),
			ModifyDate: Int(d["modifyDate"]),
			Color:      Str(d["colorId"]),
			Type:       Int(d["type"]),
		}, nil
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("两条正文通道都没有返回内容")
	}
	return detailNote{}, lastErr
}

// fetchOne 抓单条笔记并下载其图片。返回是否为新笔记。
func (e *Engine) fetchOne(ctx context.Context, meta indexNote) (bool, int, error) {
	isNew := !e.DB.NoteExists(meta.ID)
	d, err := e.fetchNote(ctx, meta.ID)
	if err != nil {
		return isNew, 0, err
	}
	if d.ModifyDate == 0 {
		d.ModifyDate = meta.ModifyDate
	}
	if d.CreateDate == 0 {
		d.CreateDate = meta.CreateDate
	}
	refs := imageRefs(d.Content)
	images, err := e.syncImages(ctx, d.ID, refs)
	if err != nil {
		// 图片失败不影响正文入库
		e.emit("sync:log", map[string]any{"level": "warning", "message": "图片抓取部分失败：" + err.Error()})
	}
	plain := PlainText(d.Content)
	note := Note{
		ID:         d.ID,
		FolderID:   d.FolderID,
		Title:      d.Title,
		Snippet:    Snippet(plain, d.Content, 140),
		Content:    d.Content,
		Plain:      plain,
		CreatedAt:  d.CreateDate,
		ModifiedAt: d.ModifyDate,
		Private:    d.Private,
		ImageCount: len(refs),
		Color:      d.Color,
		Source:     "cloud",
		FetchedAt:  time.Now().Unix(),
	}
	if err := e.DB.UpsertNote(note); err != nil {
		return isNew, images, err
	}
	return isNew, images, nil
}

var (
	imgFileIDRe = regexp.MustCompile(`(?i)<img[^>]*fileid="([^"]+)"`)
	imgSrcRe    = regexp.MustCompile(`(?i)<img[^>]*src="([^"]+)"`)
)

// imageRefs 抽取正文里的图片引用（fileid 优先，其次绝对 URL）。
func imageRefs(content string) []string {
	seen := map[string]bool{}
	var out []string
	for _, m := range imgFileIDRe.FindAllStringSubmatch(content, -1) {
		ref := strings.TrimSpace(m[1])
		if ref != "" && !seen[ref] {
			seen[ref] = true
			out = append(out, ref)
		}
	}
	for _, m := range imgSrcRe.FindAllStringSubmatch(content, -1) {
		ref := strings.TrimSpace(m[1])
		// 已经缓存在本地的相对引用不再处理
		if ref == "" || strings.HasPrefix(ref, "/img/") || strings.HasPrefix(ref, "images/") || seen[ref] {
			continue
		}
		seen[ref] = true
		out = append(out, ref)
	}
	return out
}

// syncImages 并发下载图片，按 sha256 去重，已存在直接复用。
func (e *Engine) syncImages(ctx context.Context, noteID string, refs []string) (int, error) {
	if len(refs) == 0 {
		return 0, nil
	}
	existing, _ := e.DB.ImagesFor(noteID)
	have := map[string]bool{}
	for _, im := range existing {
		if im.Name != "" {
			if _, err := os.Stat(filepath.Join(e.ImagesDir, im.Name)); err == nil {
				have[im.FileID] = true
			}
		}
	}

	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		okCount int
		errs    []string
	)
	sem := make(chan struct{}, max(1, e.Concurrency))
	for _, ref := range refs {
		if have[ref] {
			continue
		}
		ref := ref
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			if ctx.Err() != nil {
				return
			}
			img, err := e.downloadImage(ctx, noteID, ref)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				errs = append(errs, ref+": "+err.Error())
				return
			}
			okCount++
			_ = e.DB.UpsertImage(img)
		}()
	}
	wg.Wait()
	if len(errs) > 0 {
		return okCount, fmt.Errorf("%d 张失败（%s）", len(errs), errs[0])
	}
	return okCount, nil
}

func (e *Engine) downloadImage(ctx context.Context, noteID, ref string) (Image, error) {
	url := ref
	if !strings.HasPrefix(ref, "http://") && !strings.HasPrefix(ref, "https://") {
		url = e.Client.baseIMi + fmt.Sprintf(PathImage, ref)
	}
	// 请求间隔：按「发起时刻」排队，而不是每张图固定干等
	e.waitSlot()

	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		if ctx.Err() != nil {
			return Image{}, ctx.Err()
		}
		resp, err := e.Client.Request(ctx, "GET", url, nil, map[string]string{
			"Referer": "https://i.mi.com/note/h5#/",
			"Accept":  "image/avif,image/webp,image/*,*/*;q=0.8",
		})
		if err != nil {
			lastErr = err
			time.Sleep(400 * time.Millisecond)
			continue
		}
		if resp.StatusCode != http.StatusOK {
			io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			resp.Body.Close()
			lastErr = &APIError{Stage: "图片", Status: resp.StatusCode, URL: url}
			time.Sleep(400 * time.Millisecond)
			continue
		}
		data, err := io.ReadAll(io.LimitReader(resp.Body, 12<<20))
		resp.Body.Close()
		if err != nil {
			lastErr = err
			continue
		}
		ext := extFromContentType(resp.Header.Get("Content-Type"))
		if ext == "" {
			ext = ".jpg"
		}
		sum := sha256.Sum256(data)
		hash := hex.EncodeToString(sum[:])
		name := safeName(noteID) + "_" + hash[:12] + ext
		full := filepath.Join(e.ImagesDir, name)
		if _, err := os.Stat(full); err != nil {
			if err := os.MkdirAll(e.ImagesDir, 0o755); err != nil {
				return Image{}, err
			}
			if err := os.WriteFile(full, data, 0o644); err != nil {
				return Image{}, err
			}
		}
		return Image{NoteID: noteID, FileID: ref, Name: name, Ext: ext, Size: int64(len(data)), SHA256: hash}, nil
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("未知失败")
	}
	return Image{}, lastErr
}

func (e *Engine) waitSlot() {
	gap := e.ThrottleMs
	if gap <= 0 {
		return
	}
	e.mu.Lock()
	now := time.Now()
	target := e.lastSlot.Add(time.Duration(gap) * time.Millisecond)
	if target.After(now) {
		e.lastSlot = target
		e.mu.Unlock()
		time.Sleep(target.Sub(now))
		return
	}
	e.lastSlot = now
	e.mu.Unlock()
}

func extFromContentType(ct string) string {
	if ct == "" {
		return ""
	}
	if mt, _, err := mime.ParseMediaType(ct); err == nil {
		ct = mt
	}
	switch ct {
	case "image/png":
		return ".png"
	case "image/jpeg", "image/jpg":
		return ".jpg"
	case "image/gif":
		return ".gif"
	case "image/webp":
		return ".webp"
	case "image/bmp":
		return ".bmp"
	}
	if strings.HasPrefix(ct, "image/") {
		return "." + strings.TrimPrefix(ct, "image/")
	}
	return ""
}

func safeName(s string) string {
	var b strings.Builder
	for _, r := range s {
		if (r >= '0' && r <= '9') || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || r == '-' || r == '_' {
			b.WriteRune(r)
		}
	}
	if b.Len() == 0 {
		return "img"
	}
	return b.String()
}

func max(a, b int) int {
	if a > b {
		return a
	}
	return b
}
