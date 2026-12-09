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
	"sort"
	"strings"
	"sync"
	"time"
)

// 同步范围。默认值由上层给（安全模式 latest10），引擎只负责按范围裁清单。
const (
	RangeLatest10 = "latest10" // 测试模式：只碰最新 10 条
	RangeLatest30 = "latest30" // 小批量：最新 30 条
	RangeFolder   = "folder"   // 指定文件夹
	RangeAll      = "all"      // 全量
)

// SyncOptions 是一次同步的拉取范围。
type SyncOptions struct {
	Range    string `json:"range"`
	FolderID string `json:"folderId"`
}

func (o SyncOptions) normalize() SyncOptions {
	switch o.Range {
	case RangeLatest10, RangeLatest30, RangeFolder, RangeAll:
	default:
		o.Range = RangeAll
	}
	o.FolderID = strings.TrimSpace(o.FolderID)
	if o.Range == RangeFolder && o.FolderID == "" {
		o.Range = RangeAll
	}
	return o
}

// noteLimit 小批量模式的条数上限，0 表示不限制。
func (o SyncOptions) noteLimit() int {
	switch o.Range {
	case RangeLatest10:
		return 10
	case RangeLatest30:
		return 30
	}
	return 0
}

// indexPages 清单最多翻几页。小批量只看前两页（400 条元数据）就够挑最新的了，
// 不必为了拉 10 条把几万条清单全翻一遍，这也是防风控的一部分。
func (o SyncOptions) indexPages() int {
	switch o.Range {
	case RangeLatest10, RangeLatest30:
		return 2
	}
	return maxIndexPage
}

// SyncStats 是一次同步的结果汇总。
type SyncStats struct {
	Range    string `json:"range"`
	Folders  int    `json:"folders"`
	Total    int    `json:"total"`
	Added    int    `json:"added"`
	Updated  int    `json:"updated"`
	Skipped  int    `json:"skipped"`
	MetaOnly int    `json:"metaOnly"`
	Images   int    `json:"images"`
	Failed   int    `json:"failed"`
	Deleted  int    `json:"deleted"`
	Canceled bool   `json:"canceled"`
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

// FolderCount 是流式事件里带的一格文件夹计数。
type FolderCount struct {
	ID    string `json:"id"`
	Count int    `json:"count"`
}

// NoteSyncedEvent 每入库一条就推一次，前端拿去节流刷新左栏与中栏。
type NoteSyncedEvent struct {
	ID         string        `json:"id"`
	FolderID   string        `json:"folderId"`
	Title      string        `json:"title"`
	Snippet    string        `json:"snippet"`
	ModifiedAt int64         `json:"modifiedAt"`
	ImageCount int           `json:"imageCount"`
	IsNew      bool          `json:"isNew"`
	Done       int           `json:"done"`
	Total      int           `json:"total"`
	Added      int           `json:"added"`
	Updated    int           `json:"updated"`
	Failed     int           `json:"failed"`
	Notes      int           `json:"notes"`
	Images     int           `json:"images"`
	Folders    []FolderCount `json:"folders"`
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

// log 把过程写进前端可展开的同步日志。
func (e *Engine) log(level, msg string) {
	e.emit("sync:log", map[string]any{"level": level, "message": msg, "at": time.Now().UnixMilli()})
}

// Run 全量同步，保留给测试与旧的调用方。
func (e *Engine) Run(ctx context.Context) (SyncStats, error) {
	return e.RunWith(ctx, SyncOptions{Range: RangeAll})
}

// RunWith 按范围拉清单 → 比对 modifyDate → 逐条抓正文与图片 → 逐条入库并推送事件。
func (e *Engine) RunWith(ctx context.Context, opt SyncOptions) (SyncStats, error) {
	opt = opt.normalize()
	start := time.Now()
	stats := SyncStats{Range: opt.Range}

	e.progress("index", 0, 1, "", "读取云端清单…")
	notes, folders, complete, err := e.fetchIndex(ctx, opt)
	if err != nil {
		return stats, err
	}
	stats.Total = len(notes)
	stats.Folders = len(folders)
	e.log("info", fmt.Sprintf("清单：%d 条笔记 / %d 个文件夹（%s）", len(notes), len(folders), completeText(complete)))

	for _, f := range folders {
		kind := "user"
		if f.Name == "私密笔记" {
			kind = "private"
		}
		if err := e.DB.UpsertFolder(Folder{ID: f.ID, Name: f.Name, Kind: kind, Order: 0}); err != nil {
			stats.Failed++
			stats.Message = "文件夹写入失败：" + err.Error()
			e.log("error", "写入文件夹失败（id="+f.ID+"）："+err.Error())
		}
	}
	// 未分类兜底：清单里 folderId=0 的笔记也要有归属
	if err := e.DB.UpsertFolder(Folder{ID: "0", Name: "未分类", Kind: "uncategorized", Order: 0}); err != nil {
		e.log("error", "写入「未分类」失败："+err.Error())
	}
	if err := e.DB.UpsertFolder(Folder{ID: "-4", Name: "私密笔记", Kind: "private", Order: 0}); err != nil {
		e.log("error", "写入「私密笔记」失败："+err.Error())
	}

	local, err := e.DB.ModifyMap()
	if err != nil {
		return stats, fmt.Errorf("读取本地索引失败: %w", err)
	}

	var todo []indexNote
	skipped := 0
	for _, n := range notes {
		if opt.Range == RangeFolder && n.FolderID != opt.FolderID {
			continue
		}
		// 只有「修改时间一致且正文已落地」才跳过；只有元数据的记录会被重抓
		if old, ok := local[n.ID]; ok && old == n.ModifyDate && e.DB.HasBody(n.ID) {
			skipped++
			continue
		}
		todo = append(todo, n)
	}
	// 小批量按修改时间倒序取前 N 条
	if lim := opt.noteLimit(); lim > 0 {
		sort.Slice(todo, func(i, j int) bool { return todo[i].ModifyDate > todo[j].ModifyDate })
		if len(todo) > lim {
			todo = todo[:lim]
		}
	}
	stats.Skipped = skipped
	e.emit("sync:plan", map[string]any{
		"total": len(notes), "todo": len(todo), "skipped": skipped, "range": opt.Range,
	})
	e.log("info", fmt.Sprintf("待抓取 %d 条，跳过 %d 条（%s）", len(todo), skipped, rangeText(opt)))

	// 本地基线计数，边入库边累加，事件里带上，左栏数字就能跟着跳
	counts, _ := e.DB.FolderCounts()
	base := e.DB.Stats()
	noteTotal := base.Notes
	imgTotal := base.Images

	var (
		mu       sync.Mutex
		done     int
		added    int
		updated  int
		failed   int
		imgCount int
		metaOnly int
		failMsgs []string
		failText string // 第一处失败的人话版本，只它进 stats.Message
	)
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
			note, images, isNew, onlyMeta, err := e.fetchOne(ctx, meta)

			mu.Lock()
			defer mu.Unlock()
			done++
			imgCount += len(images)
			if err != nil {
				failed++
				if len(failMsgs) < 20 {
					failMsgs = append(failMsgs, meta.ID+": "+err.Error())
				}
				if failText == "" {
					failText = Friendly(err)
				}
				e.log("error", "笔记 "+meta.ID+" 抓取失败："+err.Error())
				e.progress("notes", done, len(todo), meta.Snippet, "")
				return
			}
			// 立即落库（单条事务），不攒内存
			if err := e.DB.UpsertNoteTx(note, images); err != nil {
				failed++
				if len(failMsgs) < 20 {
					failMsgs = append(failMsgs, meta.ID+": "+err.Error())
				}
				if failText == "" {
					failText = "本地数据库写入失败"
				}
				e.log("error", err.Error())
				e.progress("notes", done, len(todo), meta.Snippet, "")
				return
			}
			if isNew {
				added++
				noteTotal++
			} else {
				updated++
			}
			imgTotal += len(images)
			counts[note.FolderID]++
			if onlyMeta {
				metaOnly++
				e.log("warn", "笔记 "+meta.ID+" 只拿到标题，正文接口没返回内容，已先入库")
			}
			e.progress("notes", done, len(todo), note.Title, "")
			// 逐条事件：前端节流后立即刷新左栏计数、统计与卡片列表
			e.emit("sync:note_synced", NoteSyncedEvent{
				ID:         note.ID,
				FolderID:   note.FolderID,
				Title:      note.Title,
				Snippet:    note.Snippet,
				ModifiedAt: note.ModifiedAt,
				ImageCount: note.ImageCount,
				IsNew:      isNew,
				Done:       done,
				Total:      len(todo),
				Added:      added,
				Updated:    updated,
				Failed:     failed,
				Notes:      noteTotal,
				Images:     imgTotal,
				Folders:    folderCountList(counts),
			})
			time.Sleep(time.Duration(e.ThrottleMs) * time.Millisecond)
		}()
	}
	wg.Wait()

	stats.Added = added
	stats.Updated = updated
	stats.Failed = failed
	stats.Images = imgCount
	stats.MetaOnly = metaOnly
	stats.Canceled = ctx.Err() != nil

	// 只有清单完整、且是全量范围时才敢清理云端已删除的笔记，
	// 否则小批量同步会把没进清单的笔记当删掉的清掉。
	if complete && opt.Range == RangeAll && !stats.Canceled {
		idSet := make(map[string]bool, len(notes))
		for _, n := range notes {
			idSet[n.ID] = true
		}
		if removed, err := e.DB.DeleteNotesNotIn(idSet); err == nil {
			stats.Deleted = removed
		} else {
			e.log("error", "清理已删除笔记失败："+err.Error())
		}
	}

	stats.Duration = time.Since(start).Round(time.Millisecond).String()
	if !stats.Canceled {
		_ = e.DB.SetMeta("last_sync_at", fmt.Sprint(time.Now().Unix()))
	}
	switch {
	case stats.Canceled:
		stats.Message = fmt.Sprintf("已停止同步：本次新增 %d，更新 %d，已入库的保留", stats.Added, stats.Updated)
	case len(failMsgs) > 0:
		stats.Message = fmt.Sprintf("同步完成：新增 %d，更新 %d，失败 %d（%s）",
			stats.Added, stats.Updated, stats.Failed, failText)
	case len(todo) == 0:
		stats.Message = fmt.Sprintf("没有需要更新的笔记（清单 %d 条，跳过 %d 条）", stats.Total, stats.Skipped)
	case stats.MetaOnly > 0:
		stats.Message = fmt.Sprintf("同步完成：新增 %d，更新 %d，其中 %d 条只拿到标题（正文接口未返回）",
			stats.Added, stats.Updated, stats.MetaOnly)
	default:
		stats.Message = fmt.Sprintf("同步完成：新增 %d，更新 %d，跳过 %d，图片 %d 张",
			stats.Added, stats.Updated, stats.Skipped, stats.Images)
	}
	e.progress("done", done, len(todo), "", stats.Message)
	if len(failMsgs) > 0 {
		e.log("error", "失败明细（前 %d 条）："+strings.Join(failMsgs, "；"))
	}
	return stats, nil
}

func completeText(ok bool) string {
	if ok {
		return "清单完整"
	}
	return "清单未翻完"
}

func rangeText(opt SyncOptions) string {
	switch opt.Range {
	case RangeLatest10:
		return "测试模式：最新 10 条"
	case RangeLatest30:
		return "小批量：最新 30 条"
	case RangeFolder:
		return "指定文件夹 " + opt.FolderID
	}
	return "全量"
}

func folderCountList(counts map[string]int) []FolderCount {
	out := make([]FolderCount, 0, len(counts))
	for id, n := range counts {
		out = append(out, FolderCount{ID: id, Count: n})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// extractEntries 从一页清单里找笔记数组，同时告诉调用方命中的字段名。
// 线上一直是 entries / list，这里把 notes、items 也认了，字段改名时不至于直接零条。
func extractEntries(p map[string]any) ([]any, string, bool) {
	for _, key := range []string{"entries", "list", "notes", "noteList", "items"} {
		v, ok := p[key]
		if !ok || v == nil {
			continue
		}
		if arr, ok := v.([]any); ok {
			return arr, key, true
		}
		// 少数版本会包一层 {list:[...]}
		if m, ok := v.(map[string]any); ok {
			for _, k2 := range []string{"list", "entries", "notes", "items"} {
				if arr, ok := m[k2].([]any); ok {
					return arr, key + "." + k2, true
				}
			}
		}
		return nil, key, true
	}
	return nil, "", false
}

// fetchIndex 按 syncTag 游标翻页，兼容 {data:{...}} 与 {R,S,D} 两种外壳。
// 返回的 complete 表示清单是否翻到底（只有翻到底才允许做删除清理）。
func (e *Engine) fetchIndex(ctx context.Context, opt SyncOptions) ([]indexNote, []indexFolder, bool, error) {
	var out []indexNote
	folderNames := map[string]string{}
	folderOrder := []string{}
	syncTag := ""
	pages := 0
	complete := false
	limitPages := opt.indexPages()

	for pages < limitPages {
		if ctx.Err() != nil {
			break
		}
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
				return nil, nil, false, err
			}
			break
		}
		if code, msg := apiCode(obj); code != "" && code != "0" {
			return nil, nil, false, &APIError{Stage: "云端清单", Status: resp.StatusCode, Code: code, Message: msg, URL: raw}
		}
		p := payload(obj)
		arr, key, found := extractEntries(p)
		if !found {
			return nil, nil, false, &APIError{Stage: "云端清单", Message: "响应里既没有 entries 也没有 list（可能改版）", URL: raw}
		}
		if arr == nil {
			// 字段在但不是数组：记一笔，别当成「零条笔记」直接吞掉
			e.log("warn", "清单字段 "+key+" 不是数组，已跳过这一页")
		}

		for _, it := range Arr(p, "folders") {
			m, _ := it.(map[string]any)
			id := IDStr(m["id"])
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
			m, ok := it.(map[string]any)
			if !ok {
				continue
			}
			id := IDStr(m["id"])
			if id == "" || id == "0" {
				continue
			}
			fid := IDStr(m["folderId"])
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
			complete = true
			break
		}
		next := Str(p["syncTag"])
		if next == "" || next == syncTag {
			// 没有下一页游标：这一页就是尾页
			complete = true
			break
		}
		syncTag = next
		if pages >= limitPages {
			break
		}
	}

	counts := map[string]int{}
	for _, n := range out {
		counts[n.FolderID]++
	}
	var folders []indexFolder
	for _, id := range folderOrder {
		folders = append(folders, indexFolder{ID: id, Name: folderNames[id], Count: counts[id]})
	}
	return out, folders, complete, nil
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
	MetaOnly   bool // 只拿到元数据，正文接口没给内容
}

// noteObject 在几种外壳里挑出真正的笔记对象。
func noteObject(p map[string]any) map[string]any {
	if p == nil {
		return nil
	}
	for _, key := range []string{"note", "entry", "item", "noteInfo"} {
		if m, ok := p[key].(map[string]any); ok {
			return m
		}
	}
	for _, key := range []string{"notes", "entries", "list", "items"} {
		if arr, ok := p[key].([]any); ok && len(arr) > 0 {
			if m, ok := arr[0].(map[string]any); ok {
				return m
			}
		}
	}
	// 没有任何包装，但自己就带正文字段
	for _, key := range []string{"content", "text", "body", "html"} {
		if _, ok := p[key]; ok {
			return p
		}
	}
	return p
}

// pickContent 正文可能叫 content / text / body，也可能被转义成 html。
func pickContent(d map[string]any) string {
	for _, key := range []string{"content", "text", "body", "html", "contentText", "noteContent"} {
		if v := Str(d[key]); strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// fetchNote 取正文。主接口失败时换一条路径再试，两条都不通才报错。
// 正文为空但元数据可用时不算失败：返回 MetaOnly 让上层先入库，避免整批 0 条。
func (e *Engine) fetchNote(ctx context.Context, meta indexNote) (detailNote, error) {
	urls := []string{
		withQuery(e.Client.baseIMi+fmt.Sprintf(PathNote, meta.ID), map[string]string{"ts": fmt.Sprint(time.Now().UnixMilli())}),
		withQuery(e.Client.baseIMi+fmt.Sprintf(PathNoteAlt, meta.ID), map[string]string{"ts": fmt.Sprint(time.Now().UnixMilli())}),
	}
	var lastErr error
	fallback := detailNote{}
	for i, raw := range urls {
		if ctx.Err() != nil {
			return detailNote{}, ctx.Err()
		}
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
		d := noteObject(payload(obj))
		dn := detailNote{
			ID:         meta.ID,
			FolderID:   IDStr(d["folderId"]),
			Title:      strings.TrimSpace(firstNonEmpty(Str(d["subject"]), Str(d["title"]))),
			Content:    pickContent(d),
			CreateDate: Int(d["createDate"]),
			ModifyDate: Int(d["modifyDate"]),
			Color:      Str(d["colorId"]),
			Type:       Int(d["type"]),
		}
		if dn.FolderID == "" {
			dn.FolderID = meta.FolderID
		}
		if dn.FolderID == "" {
			dn.FolderID = "0"
		}
		if dn.CreateDate == 0 {
			dn.CreateDate = meta.CreateDate
		}
		if dn.ModifyDate == 0 {
			dn.ModifyDate = meta.ModifyDate
		}
		if dn.Title == "" {
			dn.Title = strings.TrimSpace(meta.Snippet)
		}
		if dn.Content != "" {
			return dn, nil
		}
		fallback = dn
		lastErr = &APIError{Stage: "笔记正文", Status: resp.StatusCode,
			Message: fmt.Sprintf("第 %d 条通道返回空正文", i+1), URL: raw}
	}
	if fallback.ID != "" {
		fallback.MetaOnly = true
		if fallback.Title == "" {
			fallback.Title = strings.TrimSpace(meta.Snippet)
		}
		return fallback, nil
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("两条正文通道都没有返回内容")
	}
	return detailNote{}, lastErr
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// fetchOne 抓单条笔记（含图片）并组装成待入库的 Note，不在这里写库。
// 返回的 images 与 note 由调用方放进同一个事务。
func (e *Engine) fetchOne(ctx context.Context, meta indexNote) (Note, []Image, bool, bool, error) {
	isNew := !e.DB.Exists(meta.ID)
	d, err := e.fetchNote(ctx, meta)
	if err != nil {
		return Note{}, nil, isNew, false, err
	}
	refs := imageRefs(d.Content)
	images, err := e.syncImages(ctx, d.ID, refs)
	if err != nil {
		// 图片失败不影响正文入库
		e.log("warning", "图片抓取部分失败（"+meta.ID+"）："+err.Error())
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
	if note.Title == "" {
		note.Title = strings.TrimSpace(meta.Snippet)
	}
	return note, images, isNew, d.MetaOnly, nil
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

// syncImages 并发下载图片，按 sha256 去重，已存在直接复用。返回待入库的图片记录。
func (e *Engine) syncImages(ctx context.Context, noteID string, refs []string) ([]Image, error) {
	if len(refs) == 0 {
		return nil, nil
	}
	existing, _ := e.DB.ImagesFor(noteID)
	have := map[string]bool{}
	var reused []Image
	for _, im := range existing {
		if im.Name != "" {
			if _, err := os.Stat(filepath.Join(e.ImagesDir, im.Name)); err == nil {
				have[im.FileID] = true
				reused = append(reused, im)
			}
		}
	}

	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		imgs []Image
		errs []string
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
			imgs = append(imgs, img)
		}()
	}
	wg.Wait()
	out := append(reused, imgs...)
	if len(errs) > 0 {
		return out, fmt.Errorf("%d 张失败（%s）", len(errs), errs[0])
	}
	return out, nil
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
