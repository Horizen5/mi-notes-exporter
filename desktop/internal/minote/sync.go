package minote

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"mime"
	"net/http"
	"net/url"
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
	Range      string `json:"range"`
	Folders    int    `json:"folders"`
	Total      int    `json:"total"`
	Added      int    `json:"added"`
	Updated    int    `json:"updated"`
	Skipped    int    `json:"skipped"`
	MetaOnly   int    `json:"metaOnly"`
	Images     int    `json:"images"`
	Backfilled int    `json:"backfilled"`
	Failed     int    `json:"failed"`
	Deleted    int    `json:"deleted"`
	// Incomplete 是本次结束后仍然「正文在、图片没齐」的笔记数。
	// 它不是失败：下次点同步会接着补，直到这个数归零。
	Incomplete int `json:"incomplete"`
	// Pending 是本轮排队但没轮上的补图笔记数（补图批次有上限，避免一次拉几千张图撞风控）。
	Pending int `json:"pending"`
	// AuthFailed 表示这次失败里有登录失效。上层据此在同一次调用里续期后重跑，
	// 用户点一次「同步」就能一气呵成，不用再点第二下。
	AuthFailed bool   `json:"authFailed"`
	Canceled   bool   `json:"canceled"`
	Duration   string `json:"duration"`
	Message    string `json:"message"`
}

// maxBackfillPerRun 是单轮最多补多少条老笔记的图。
// 一千条老笔记一次全补会连续打几千次图片接口，风控和耗时都不划算；
// 分批补，每轮都从小批量范围之外单独开一条队列，点一次就有实打实的进展。
const maxBackfillPerRun = 60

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

// imageJob 是一条「正文已在本地、但图片没下全」的笔记。
// 它只补图，不再请求一次正文接口，省一半风控额度。
type imageJob struct {
	ID         string
	ModifyDate int64
	Refs       []string // 缺的那几张，不是全部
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

	// Fresh 由 app 层注入：票龄超过 12 分钟就静默换票。
	// 批量同步会跑很久，只靠 401 兜底意味着中途一定会撞一次过期。
	Fresh func(ctx context.Context) error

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

// progressImages 是补图阶段的进度事件，额外带当前「图片缓存」总数。
// 前端左下角那个数字不用等整轮同步结束才动，边补边涨。
func (e *Engine) progressImages(done, total, images int, msg string) {
	e.emit("sync:progress", map[string]any{
		"phase": "images", "done": done, "total": total, "note": "",
		"message": msg, "images": images,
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
	// 图片目录的一次快照：判齐、判缺、解析文件名都靠它，
	// 避免每张图都去 stat 磁盘。
	idx := NewImageIndex(e.ImagesDir)

	// ① 先排本地缺图的笔记。这一步不受清单范围限制：顶栏哪怕选的是「测试 · 最新 10 条」，
	// 已经躺在库里、只差图的老笔记也要优先补完，否则「图片缓存」永远长不动。
	jobs, incomplete, pendingTotal, err := e.pendingImageJobs(idx)
	if err != nil {
		return stats, fmt.Errorf("扫描本地缺图笔记失败: %w", err)
	}
	stats.Pending = pendingTotal - len(jobs)

	var todo []indexNote
	skipped := 0
	prioritized := 0
	for _, n := range notes {
		if opt.Range == RangeFolder && n.FolderID != opt.FolderID {
			continue
		}
		old, ok := local[n.ID]
		// 云端改过、或本地只有元数据 → 重新抓。正文与图片一起抓，一条笔记要么齐，要么不算完成。
		if !ok || old != n.ModifyDate || !e.DB.HasBody(n.ID) {
			todo = append(todo, n)
			continue
		}
		// 正文没变、图没齐 → 已经进了优先队列，这里不再重复抓一次正文
		if incomplete[n.ID] {
			prioritized++
			continue
		}
		skipped++
	}
	// 小批量按修改时间倒序取前 N 条
	if lim := opt.noteLimit(); lim > 0 {
		sort.Slice(todo, func(i, j int) bool { return todo[i].ModifyDate > todo[j].ModifyDate })
		if len(todo) > lim {
			todo = todo[:lim]
		}
	}
	// 既在补图队列里、又要重新抓正文的，去掉补图这一份，省一次图片请求
	inTodo := make(map[string]bool, len(todo))
	for _, n := range todo {
		inTodo[n.ID] = true
	}
	if len(inTodo) > 0 {
		kept := jobs[:0]
		for _, j := range jobs {
			if !inTodo[j.ID] {
				kept = append(kept, j)
			}
		}
		jobs = kept
	}

	stats.Skipped = skipped
	e.emit("sync:plan", map[string]any{
		"total": len(notes), "todo": len(todo), "skipped": skipped,
		"backfill": len(jobs), "prioritized": prioritized, "pending": stats.Pending,
		"range": opt.Range,
	})
	e.log("info", fmt.Sprintf("待抓取 %d 条，跳过 %d 条（%s）", len(todo), skipped, rangeText(opt)))
	if len(jobs) > 0 {
		e.log("info", fmt.Sprintf("优先补图 %d 条笔记（本地共 %d 条没齐）", len(jobs), pendingTotal))
	}
	if stats.Pending > 0 {
		e.log("info", fmt.Sprintf("还有 %d 条缺图笔记没排进这一轮，下次同步接着补", stats.Pending))
	}

	// ② 先补图再抓正文。用户点「同步」时最想看到的正是这一步，
	// 让它排在最前面，日志与「图片缓存」都会先动起来。
	backfilled, backfillImgs := e.runBackfill(ctx, jobs, idx)
	if backfilled > 0 || backfillImgs > 0 {
		e.log("info", fmt.Sprintf("补图完成：%d 条笔记，新增 %d 张图片", backfilled, backfillImgs))
	}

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
		authFail int
		imgCount = backfillImgs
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
			// 批量同步里每抓一条之前检查一次票龄：过了 12 分钟就先换票。
			// 失败只记日志，绝不在这里判过期；真失效由 401 拦截器兜底。
			if e.Fresh != nil {
				if err := e.Fresh(ctx); err != nil && ctx.Err() == nil {
					e.log("warn", "预刷新登录凭证没成功，继续用现有票据："+err.Error())
				}
			}
			note, images, newImgs, isNew, onlyMeta, err := e.fetchOne(ctx, meta, idx)

			// 更新已存在的笔记时先记下它原来在哪个文件夹：云端可能把一条笔记
			// 从 A 文件夹挪到 B，计数就要 A 减一、B 加一，否则同步越跑数字越虚。
			oldFolder := ""
			if !isNew {
				oldFolder, _ = e.DB.NoteFolder(meta.ID)
			}

			// 计数与事件推送独占锁。锁里只做内存操作，不放网络请求，也不 Sleep。
			func() {
				mu.Lock()
				defer mu.Unlock()
				done++
				imgCount += newImgs
				if err != nil {
					failed++
					if IsAuthFailure(err) {
						authFail++
					}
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
				// 立即落库（单条事务），不攒内存。
				// 图片没齐也照样入库 —— 正文比图片宝贵，但 images_complete 会是 0，
				// 下一次同步一定会把它重新排进队列，绝不会当成「同步完成」放过。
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
					counts[note.FolderID]++
				} else {
					updated++
					if oldFolder != "" && oldFolder != note.FolderID {
						if counts[oldFolder] > 0 {
							counts[oldFolder]--
						}
						counts[note.FolderID]++
					}
				}
				imgTotal += newImgs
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
			}()

			// 节流放到锁外，并且能被取消打断。以前这段 Sleep 在锁里，
			// 并发 worker 只能排队干等，点「停止同步」也得等它睡完这一拍。
			if e.ThrottleMs > 0 {
				select {
				case <-ctx.Done():
					return
				case <-time.After(time.Duration(e.ThrottleMs) * time.Millisecond):
				}
			}
		}()
	}
	wg.Wait()

	stats.Added = added
	stats.Updated = updated
	stats.Failed = failed
	stats.Images = imgCount
	stats.Backfilled = backfilled
	stats.MetaOnly = metaOnly
	stats.AuthFailed = authFail > 0
	stats.Canceled = ctx.Err() != nil
	// 收尾再数一次「还没齐」的笔记：这是判断下次同步要不要继续干活的依据，
	// 也直接对应左下角「图片缓存」还差多少条笔记。
	stats.Incomplete = e.DB.Stats().Incomplete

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
	case len(todo) == 0 && stats.Backfilled == 0:
		stats.Message = fmt.Sprintf("没有需要更新的笔记（清单 %d 条，跳过 %d 条）", stats.Total, stats.Skipped)
	case len(todo) == 0:
		stats.Message = fmt.Sprintf("没有需要更新的正文；补全 %d 条笔记的图片，新增 %d 张",
			stats.Backfilled, stats.Images)
	case stats.MetaOnly > 0:
		stats.Message = fmt.Sprintf("同步完成：新增 %d，更新 %d，其中 %d 条只拿到标题（正文接口未返回）",
			stats.Added, stats.Updated, stats.MetaOnly)
	default:
		stats.Message = fmt.Sprintf("同步完成：新增 %d，更新 %d，跳过 %d，图片 %d 张",
			stats.Added, stats.Updated, stats.Skipped, stats.Images)
		if stats.Backfilled > 0 {
			stats.Message += fmt.Sprintf("（另补全 %d 条老笔记的图）", stats.Backfilled)
		}
	}
	// 还有没齐的，就把话说在前面，别让用户以为已经全好了
	if stats.Incomplete > 0 && !stats.Canceled {
		stats.Message += fmt.Sprintf("；仍有 %d 条笔记缺图，再点一次同步继续补", stats.Incomplete)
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
	RealTitle  bool // 云端确实写了 subject，不是从正文首行推出来的
	Content    string
	CreateDate int64
	ModifyDate int64
	Color      string
	Type       int64
	Private    bool
	MetaOnly   bool // 只拿到元数据，正文接口没给内容
	// ImageRefs 是 setting.data 里图片资源的 fileId。
	// 正文只写占位符、真正的图片清单在 setting 里的笔记，靠它才补齐。
	ImageRefs []string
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
		rawTitle := strings.TrimSpace(firstNonEmpty(Str(d["subject"]), Str(d["title"])))
		dn := detailNote{
			ID:         meta.ID,
			FolderID:   IDStr(d["folderId"]),
			Title:      CleanPlaceholder(rawTitle),
			RealTitle:  rawTitle != "",
			Content:    pickContent(d),
			CreateDate: Int(d["createDate"]),
			ModifyDate: Int(d["modifyDate"]),
			Color:      Str(d["colorId"]),
			Type:       Int(d["type"]),
			// setting.data 里的图片资源：正文只留了占位符的笔记，图片清单只在这里
			ImageRefs: mergeRefs(settingImageRefs(d), settingImageRefs(payload(obj))),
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
			dn.Title = CleanPlaceholder(strings.TrimSpace(meta.Snippet))
			dn.RealTitle = false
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
			fallback.Title = CleanPlaceholder(strings.TrimSpace(meta.Snippet))
			fallback.RealTitle = false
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

// fetchOne 抓单条笔记：正文 + 这条笔记内的全部图片，一起回来才算完成。
// 返回的 note 与 images 由调用方放进同一个事务；newImgs 是本次真正下载成功的张数。
// 图片没齐时 note.ImagesComplete 为 false，上层照这个值入库，下次同步必然重来。
func (e *Engine) fetchOne(ctx context.Context, meta indexNote, idx *ImageIndex) (Note, []Image, int, bool, bool, error) {
	isNew := !e.DB.Exists(meta.ID)
	d, err := e.fetchNote(ctx, meta)
	if err != nil {
		return Note{}, nil, 0, isNew, false, err
	}
	// 图片清单三路合并：正文里的 <img fileid>、☺ <fileId> 占位符、
	// 详情接口 setting.data 里的图片资源。漏一路「图片缓存」就会偏小。
	refs := mergeRefs(imageRefs(d.Content), d.ImageRefs)
	images, newImgs, complete := e.syncImages(ctx, d.ID, refs, idx)
	if !complete {
		e.log("warn", fmt.Sprintf("笔记 %s 图片没下全，正文已入库并标记为「未完成」，下次同步自动补", meta.ID))
	}
	plain := PlainText(d.Content)
	// 标题：先洗掉图片痕迹，正文有字就用正文的字，整篇只有图才显示单个「[图片]」。
	// 以前这里会把每个占位符换成 [图片]，标题末尾就挂一串「[图片] [图片] [图片]」。
	//
	// 注意 d.Title 不一定是真标题：fetchNote 在接口没给 subject 时会拿清单里的 snippet
	// 兜底填进来（纯图片笔记的 snippet 常是「图文」这类描述）。所以只有 RealTitle
	// 才认 d.Title，否则一律以正文首行为准，避免假标题把「[图片]」判定顶掉。
	var title string
	if d.RealTitle {
		title = NormalizeTitle(d.Title)
	}
	if title == "" {
		title = NormalizeTitle(firstLineOf(plain))
	}
	if title == "" {
		if len(refs) > 0 {
			title = ImageToken
		} else {
			title = NormalizeTitle(meta.Snippet)
		}
	}
	if title == "" && !d.RealTitle {
		title = NormalizeTitle(d.Title)
	}
	if !d.RealTitle {
		// 没有 subject 的笔记标题是从正文首行推的，必须截断，不然整段长文会把 h1 撑爆
		title = ClipTitle(title, 36)
	}
	note := Note{
		ID:             d.ID,
		FolderID:       d.FolderID,
		Title:          title,
		Snippet:        Snippet(plain, d.Content, 140),
		Content:        d.Content,
		Plain:          plain,
		CreatedAt:      d.CreateDate,
		ModifiedAt:     d.ModifyDate,
		Private:        d.Private,
		ImageCount:     len(refs),
		ImageRefs:      refs,
		ImagesComplete: complete,
		Color:          d.Color,
		Source:         "cloud",
		FetchedAt:      time.Now().Unix(),
	}
	if note.Title == "" {
		note.Title = ClipTitle(NormalizeTitle(meta.Snippet), 36)
	}
	return note, images, newImgs, isNew, d.MetaOnly, nil
}

var (
	imgFileIDRe = regexp.MustCompile(`(?i)<img[^>]*fileid="([^"]+)"`)
	imgSrcRe    = regexp.MustCompile(`(?i)<img[^>]*src="([^"]+)"`)
	// 旧格式的图片占位符：「☺ 1155618816.AVRj-x7bQ<0/>< />」或「☺ <40位sha1>」。
	// 扩展里就是靠这个格式认图片的，正文解析以前完全没接这条，图片自然一张都抽不到。
	caretRefRe = regexp.MustCompile(`☺\s*([0-9A-Za-z][0-9A-Za-z._-]{7,})`)
	// bareRefRe 只匹配开头的引用本体，给「一行里既有文字又有 ☺」的场景定位用。
	bareRefRe = regexp.MustCompile(`^([0-9A-Za-z][0-9A-Za-z._-]{7,})`)
)

// cleanRef 去掉引用两侧的引号、尖括号和句尾标点。
// 「☺ abc.jpg<0/>」里的 <0/> 是旧标记，不是 fileId 的一部分。
func cleanRef(s string) string {
	s = strings.TrimSpace(s)
	s = strings.Trim(s, "<>\"'")
	s = strings.TrimRight(s, ".,;")
	return s
}

// localRef 判断这个引用是不是已经在本地缓存里的相对路径，是就跳过下载。
func localRef(ref string) bool {
	for _, p := range []string{"/img/", "images/", "/api/images/", "data/images/"} {
		if strings.HasPrefix(ref, p) {
			return true
		}
	}
	return false
}

// imageRefs 抽取正文里的图片引用：<img fileid> / <img src> / ☺ 占位符，三路都认。
func imageRefs(content string) []string {
	if content == "" {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	add := func(raw string) {
		ref := cleanRef(raw)
		if ref == "" || localRef(ref) || seen[ref] {
			return
		}
		seen[ref] = true
		out = append(out, ref)
	}
	for _, m := range imgFileIDRe.FindAllStringSubmatch(content, -1) {
		add(m[1])
	}
	for _, m := range imgSrcRe.FindAllStringSubmatch(content, -1) {
		add(m[1])
	}
	for _, m := range caretRefRe.FindAllStringSubmatch(content, -1) {
		add(m[1])
	}
	return out
}

// mergeRefs 按顺序合并多路引用并去重，前一路的次序优先。
func mergeRefs(groups ...[]string) []string {
	seen := map[string]bool{}
	var out []string
	for _, g := range groups {
		for _, ref := range g {
			ref = cleanRef(ref)
			if ref == "" || localRef(ref) || seen[ref] {
				continue
			}
			seen[ref] = true
			out = append(out, ref)
		}
	}
	return out
}

// syncImages 把一条笔记该有的图全部落到本地磁盘。
//
// 顺序：先认本地已有的（数据库精确映射 + 文件名前缀兜底），再并发下载缺的。
// 云端确实失效（404/410）的记一条 gone，同一张死图不会每轮都去撞一次；
// 其它失败算「还没完成」，笔记会被标成 images_complete=0，下次同步自动重来。
func (e *Engine) syncImages(ctx context.Context, noteID string, refs []string, idx *ImageIndex) ([]Image, int, bool) {
	if len(refs) == 0 {
		return nil, 0, true
	}
	if idx == nil {
		idx = NewImageIndex(e.ImagesDir)
	}
	existing, _ := e.DB.ImagesFor(noteID)
	known := make(map[string]Image, len(existing))
	for _, im := range existing {
		known[im.FileID] = im
	}

	var (
		out     []Image
		pending []string
	)
	for _, ref := range refs {
		im, has := known[ref]
		if has && im.Status == ImageGone {
			out = append(out, im)
			continue
		}
		// 第一顺位是数据库里的精确映射：file_id → 本地文件名。
		if has && im.Name != "" && idx.Has(im.Name) {
			out = append(out, im)
			continue
		}
		// 第二顺位才是按文件名前缀兜底（扩展名变了、老版本没写名字、文件被手动改名）。
		if name, ok := idx.Resolve(ref); ok {
			if !has {
				im = Image{NoteID: noteID, FileID: ref}
			}
			im.NoteID, im.FileID, im.Status = noteID, ref, ImageOK
			im.Name = name
			im.Ext = imageExtOf(name)
			im.Size = fileSize(filepath.Join(e.ImagesDir, name))
			out = append(out, im)
			continue
		}
		pending = append(pending, ref)
	}
	if len(pending) == 0 {
		return out, 0, true
	}

	var (
		wg         sync.WaitGroup
		mu         sync.Mutex
		downloaded int
		missing    int
	)
	// 图片一律 2 并发：正文接口本来就慢，图片再猛拉最容易撞风控。
	sem := make(chan struct{}, 2)
	for _, ref := range pending {
		if ctx.Err() != nil {
			missing++
			continue
		}
		ref := ref
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			// 随机延迟 60~260ms，避免一串图片请求整整齐齐打过去
			if !sleepCtx(ctx, time.Duration(60+randIntn(200))*time.Millisecond) {
				return
			}
			img, err := e.downloadImage(ctx, noteID, ref)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				if imageGone(err) {
					// 云端真没了：留一条 gone 记录，既不挡「完成」判定，也不再重试
					out = append(out, Image{NoteID: noteID, FileID: ref, Status: ImageGone})
					e.log("warn", imageFailText(ref, err)+"，云端已失效，标记后不再重试")
					return
				}
				missing++
				// 每一张失败都单独进同步日志，带 fileId 与 HTTP 状态码。
				// 图片是最容易被静默吞掉的一环，吞了用户就只看到「图片缓存: 0」。
				e.log("error", imageFailText(ref, err))
				return
			}
			idx.Add(img.Name)
			downloaded++
			out = append(out, img)
		}()
	}
	wg.Wait()
	return out, downloaded, missing == 0
}

// imageGone 判断这次失败是不是「云端确实没有这张图」。只有 404/410 算数：
// 网络抖动、5xx、403 都还有救，不能因为一次抽风就把图判死。
func imageGone(err error) bool {
	var ae *APIError
	if errors.As(err, &ae) {
		return ae.Status == http.StatusNotFound || ae.Status == http.StatusGone
	}
	return false
}

// imageExtOf 从文件名取扩展名，取不到退回 .jpg（库里这一列只用来展示）。
func imageExtOf(name string) string {
	if i := strings.LastIndex(name, "."); i >= 0 && i < len(name)-1 {
		return strings.ToLower(name[i:])
	}
	return ".jpg"
}

func fileSize(path string) int64 {
	if fi, err := os.Stat(path); err == nil {
		return fi.Size()
	}
	return 0
}

// imageHeaders 是图片请求的固定头。Referer 必须指到笔记页，
// 少了它 /file/full 会当成盗链直接 403。
func imageHeaders() map[string]string {
	return map[string]string{
		"Referer": "https://i.mi.com/note/h5",
		"Accept":  "image/avif,image/webp,image/apng,image/*,*/*;q=0.8",
	}
}

// imageURL 拼出单张原图的下载地址：
// https://i.mi.com/file/full?type=note_img&fileid=<url.QueryEscape(fileId)>
// 正文里如果是绝对 URL（老数据 / 已在 CDN 上的写法），直接用原地址。
func (e *Engine) imageURL(ref string) string {
	if strings.HasPrefix(ref, "http://") || strings.HasPrefix(ref, "https://") {
		return ref
	}
	q := url.Values{}
	q.Set("type", "note_img")
	q.Set("fileid", ref)
	return e.Client.baseIMi + PathFileFull + "?" + q.Encode()
}

func (e *Engine) downloadImage(ctx context.Context, noteID, ref string) (Image, error) {
	ref = cleanRef(ref)
	if ref == "" {
		return Image{}, fmt.Errorf("图片引用为空")
	}
	rawURL := e.imageURL(ref)
	// 请求间隔：按「发起时刻」排队，而不是每张图固定干等。
	// 点「停止同步」时这个等待要能被立刻打断，否则还要干等几秒才退出。
	if !e.waitSlot(ctx) {
		return Image{}, ctx.Err()
	}

	var lastErr error
	renewed := false
	for attempt := 0; attempt < 3; attempt++ {
		if ctx.Err() != nil {
			return Image{}, ctx.Err()
		}
		ct, data, err := e.fetchImage(ctx, rawURL)
		if err == nil {
			return e.saveImage(noteID, ref, ct, data)
		}
		lastErr = err
		// 404/410 是「云端确实没有这张图」，重试没有意义，直接交给上层记 gone
		if imageGone(err) {
			break
		}
		// 401/403 先静默续期一次再重试，图片链路不经过 GetJSON 的拦截器
		var ae *APIError
		if !renewed && errors.As(err, &ae) && (ae.Status == 401 || ae.Status == 403) {
			renewed = true
			if rerr := e.Client.RenewNow(ctx); rerr == nil {
				e.log("info", "下载图片遇到 401，已静默续期，重试这张图")
				continue
			}
		}
		if !sleepCtx(ctx, 400*time.Millisecond) {
			return Image{}, ctx.Err()
		}
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("未知失败")
	}
	return Image{}, lastErr
}

// fetchImage 取一张图的响应体。客户端为了 STS 换票关掉了自动跳转，
// 这里手动跟 302 到小米 CDN；跳过去以后不再带 Cookie —— 那是别的域，
// 把 serviceToken 发过去既没必要也不安全。
func (e *Engine) fetchImage(ctx context.Context, rawURL string) (string, []byte, error) {
	cur := rawURL
	for hop := 0; hop < 5; hop++ {
		opt := ReqOpt{NoCookie: hop > 0}
		resp, err := e.Client.RequestOpt(ctx, http.MethodGet, cur, nil, imageHeaders(), opt)
		if err != nil {
			return "", nil, err
		}
		if resp.StatusCode >= 300 && resp.StatusCode < 400 {
			loc := strings.TrimSpace(resp.Header.Get("Location"))
			io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			resp.Body.Close()
			if loc == "" {
				return "", nil, &APIError{Stage: "图片", Status: resp.StatusCode, URL: cur, Message: "跳转没有 Location"}
			}
			next, uerr := resolveRef(cur, loc)
			if uerr != nil {
				return "", nil, &APIError{Stage: "图片", Status: resp.StatusCode, URL: cur, Message: "跳转地址无法解析"}
			}
			cur = next
			continue
		}
		if resp.StatusCode != http.StatusOK {
			io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			resp.Body.Close()
			return "", nil, &APIError{Stage: "图片", Status: resp.StatusCode, URL: cur}
		}
		ct := resp.Header.Get("Content-Type")
		data, rerr := io.ReadAll(io.LimitReader(resp.Body, 12<<20))
		resp.Body.Close()
		if rerr != nil {
			return "", nil, rerr
		}
		if len(data) == 0 {
			return "", nil, &APIError{Stage: "图片", Status: 200, URL: cur, Message: "响应内容为空"}
		}
		return ct, data, nil
	}
	return "", nil, &APIError{Stage: "图片", URL: cur, Message: "跳转层数过多"}
}

// resolveRef 把 Location 解析成绝对地址（相对跳转也能跟）。
func resolveRef(base, loc string) (string, error) {
	b, err := url.Parse(base)
	if err != nil {
		return "", err
	}
	l, err := url.Parse(loc)
	if err != nil {
		return "", err
	}
	return b.ResolveReference(l).String(), nil
}

// saveImage 按 Content-Type 定扩展名落盘。
// 返回的不是图片（比如一段 JSON 错误页）时直接报错，不把垃圾当 .jpg 存进去。
func (e *Engine) saveImage(noteID, ref, contentType string, data []byte) (Image, error) {
	ext := extFromContentType(contentType)
	if ext == "" {
		ext = sniffImageExt(data)
	}
	if ext == "" {
		return Image{}, &APIError{Stage: "图片", Status: 200, Message: "返回的不是图片（Content-Type: " + firstNonEmpty(contentType, "空") + "）"}
	}
	sum := sha256.Sum256(data)
	hash := hex.EncodeToString(sum[:])
	// 文件名优先用 fileId（data\images\<fileId>.jpg），
	// fileId 含非法字符时退到「笔记ID_内容哈希」，保证磁盘上不会出现怪名字。
	base := safeName(ref)
	name := base + ext
	if base == "img" || len(base) < 6 {
		name = safeName(noteID) + "_" + hash[:12] + ext
	}
	full := filepath.Join(e.ImagesDir, name)
	if _, err := os.Stat(full); err != nil {
		if err := os.MkdirAll(e.ImagesDir, 0o755); err != nil {
			return Image{}, err
		}
		if err := os.WriteFile(full, data, 0o644); err != nil {
			return Image{}, err
		}
	}
	return Image{NoteID: noteID, FileID: ref, Name: name, Ext: ext, Size: int64(len(data)), SHA256: hash, Status: ImageOK}, nil
}

// sniffImageExt 在 Content-Type 缺失或不靠谱时靠文件头认格式。
func sniffImageExt(data []byte) string {
	if len(data) < 12 {
		return ""
	}
	switch {
	case data[0] == 0x89 && data[1] == 'P' && data[2] == 'N' && data[3] == 'G':
		return ".png"
	case data[0] == 0xFF && data[1] == 0xD8:
		return ".jpg"
	case data[0] == 'G' && data[1] == 'I' && data[2] == 'F':
		return ".gif"
	case data[0] == 'R' && data[1] == 'I' && data[2] == 'F' && data[8] == 'W' && data[9] == 'E':
		return ".webp"
	case data[0] == 'B' && data[1] == 'M':
		return ".bmp"
	}
	return ""
}

// imageFailText 把图片失败整理成一句带 fileId 与 HTTP 状态码的日志。
func imageFailText(ref string, err error) string {
	var ae *APIError
	if errors.As(err, &ae) {
		if ae.Status > 0 {
			return fmt.Sprintf("图片 %s 下载失败：HTTP %d", ref, ae.Status)
		}
		return "图片 " + ref + " 下载失败：" + firstNonEmpty(ae.Message, err.Error())
	}
	return "图片 " + ref + " 下载失败：" + err.Error()
}

// pendingImageJobs 扫一遍本地库，挑出「登记过图片、但磁盘上没齐」的笔记。
//
// 这是「图文原子绑定」的另一半：不看 modifyDate，只认文件到底在不在。
// 返回的 jobs 只含缺的那几张图（不含已有的），按修改时间倒序取前 maxBackfillPerRun 条；
// incomplete 含所有缺图笔记（包括本轮没排上的），供跳过逻辑判断，避免它们被当成「已同步」。
func (e *Engine) pendingImageJobs(idx *ImageIndex) (jobs []imageJob, incomplete map[string]bool, total int, err error) {
	cands, err := e.DB.ImageCandidates()
	if err != nil {
		return nil, nil, 0, err
	}
	gone, err := e.DB.GoneImages()
	if err != nil {
		return nil, nil, 0, err
	}
	names, err := e.DB.ImageNames()
	if err != nil {
		return nil, nil, 0, err
	}
	if idx == nil {
		idx = NewImageIndex(e.ImagesDir)
	}
	incomplete = map[string]bool{}
	var all []imageJob
	for _, c := range cands {
		refs := c.Refs
		if len(refs) == 0 {
			// 正文里也没有图片引用：这条笔记不需要补图，顺手把完成位扶正
			if !c.Complete {
				_ = e.DB.SetImagesComplete(c.ID, true)
			}
			continue
		}
		if c.DerivedRefs {
			// 旧库的图片清单是从正文现推的，写回库里，下次判定不用再解析正文
			_ = e.DB.SetImageRefs(c.ID, refs)
		}
		var miss []string
		for _, ref := range refs {
			if gone[c.ID][ref] {
				continue // 云端已经确认没有这张图，不再重试
			}
			// 数据库精确映射优先，其次才是文件名前缀兜底
			if name := names[c.ID][ref]; name != "" && idx.Has(name) {
				continue
			}
			if _, ok := idx.Resolve(ref); ok {
				continue // 磁盘上已经有（含扩展名不一致的兜底匹配）
			}
			miss = append(miss, ref)
		}
		if len(miss) == 0 {
			if !c.Complete {
				_ = e.DB.SetImagesComplete(c.ID, true)
			}
			continue
		}
		incomplete[c.ID] = true
		all = append(all, imageJob{ID: c.ID, ModifyDate: c.ModifiedAt, Refs: miss})
	}
	// 最近的笔记先补，用户翻开的概率最高
	sort.Slice(all, func(i, j int) bool {
		if all[i].ModifyDate == all[j].ModifyDate {
			return all[i].ID > all[j].ID
		}
		return all[i].ModifyDate > all[j].ModifyDate
	})
	total = len(all)
	if len(all) > maxBackfillPerRun {
		all = all[:maxBackfillPerRun]
	}
	return all, incomplete, total, nil
}

// runBackfill 给「正文已在库里、图片没齐」的笔记补图，返回补全的笔记数与新增张数。
// 只打图片接口，不重新抓正文，省一半请求。
func (e *Engine) runBackfill(ctx context.Context, jobs []imageJob, idx *ImageIndex) (int, int) {
	if len(jobs) == 0 {
		return 0, 0
	}
	if idx == nil {
		idx = NewImageIndex(e.ImagesDir)
	}
	notes, imgs := 0, 0
	// 左下角「图片缓存」跟着补图实时走：入口取一次当前总数，每补到新图就累加。
	imgTotal := e.DB.Stats().Images
	e.progressImages(0, len(jobs), imgTotal, fmt.Sprintf("补全 %d 条笔记的图片…", len(jobs)))
	for i, job := range jobs {
		if ctx.Err() != nil {
			break
		}
		if e.Fresh != nil {
			if err := e.Fresh(ctx); err != nil && ctx.Err() == nil {
				e.log("warn", "补图前预刷新没成功，继续用现有票据："+err.Error())
			}
		}
		list, added, complete := e.syncImages(ctx, job.ID, job.Refs, idx)
		for _, im := range list {
			if err := e.DB.UpsertImage(im); err != nil {
				e.log("error", "写入图片记录失败（file="+im.FileID+"）："+err.Error())
			}
		}
		imgs += added
		if added > 0 {
			imgTotal += added
		}
		if complete {
			// 齐了（含云端已失效的 gone）才敢翻正完成位
			if err := e.DB.SetImagesComplete(job.ID, true); err != nil {
				e.log("error", "更新图片完成状态失败（笔记 "+job.ID+"）："+err.Error())
			}
			notes++
		}
		e.progressImages(i+1, len(jobs), imgTotal, "")
	}
	return notes, imgs
}

// settingImageRefs 从笔记详情的 setting.data 里挑出图片资源项的 fileId。
// setting 可能是对象、数组，也可能是一段被转义的 JSON 字符串，三种都认。
func settingImageRefs(node map[string]any) []string {
	if node == nil {
		return nil
	}
	raw, ok := node["setting"]
	if !ok || raw == nil {
		return nil
	}
	tree := looseJSON(raw)
	if m, ok := tree.(map[string]any); ok {
		for _, key := range []string{"data", "resources", "files", "images", "list", "attachments"} {
			if v, ok := m[key]; ok && v != nil {
				tree = looseJSON(v)
				break
			}
		}
	}
	var out []string
	walkImageItems(tree, &out)
	return out
}

func walkImageItems(v any, out *[]string) {
	switch t := v.(type) {
	case []any:
		for _, it := range t {
			walkImageItems(it, out)
		}
	case map[string]any:
		if ref := mapFileID(t); ref != "" && imageItem(t) {
			*out = append(*out, ref)
			return
		}
		for _, it := range t {
			walkImageItems(it, out)
		}
	}
}

// mapFileID 找对象里的 fileId（大小写、下划线写法都认）。
func mapFileID(m map[string]any) string {
	for k, v := range m {
		if strings.EqualFold(strings.ReplaceAll(k, "_", ""), "fileid") {
			if s := cleanRef(IDStr(v)); s != "" {
				return s
			}
			return cleanRef(Str(v))
		}
	}
	return ""
}

// imageItem 判断资源项是不是图片。带了类型信息且明确不是图片的（语音、涂鸦元数据）跳过。
func imageItem(m map[string]any) bool {
	for _, key := range []string{"type", "fileType", "mimeType", "contentType", "mime", "suffix"} {
		v, ok := m[key]
		if !ok {
			continue
		}
		s := strings.ToLower(Str(v))
		if s == "" {
			continue
		}
		if strings.Contains(s, "img") || strings.Contains(s, "image") {
			return true
		}
		switch s {
		case "jpg", "jpeg", "png", "gif", "webp", "bmp":
			return true
		}
		return false
	}
	return true
}

// looseJSON 把「可能被转义成字符串的 JSON」展开成对象/数组，解析不了就返回 nil。
func looseJSON(v any) any {
	switch t := v.(type) {
	case string:
		s := strings.TrimSpace(t)
		if !strings.HasPrefix(s, "{") && !strings.HasPrefix(s, "[") {
			return nil
		}
		if out, err := DecodeJSONAny([]byte(s)); err == nil {
			return out
		}
		return nil
	case []byte:
		if out, err := DecodeJSONAny(t); err == nil {
			return out
		}
		return nil
	}
	return v
}

// waitSlot 按 ThrottleMs 给请求排队。返回 false 表示等待期间被取消，
// 调用方应当立刻放弃这次请求。
func (e *Engine) waitSlot(ctx context.Context) bool {
	gap := e.ThrottleMs
	if gap <= 0 {
		return ctx.Err() == nil
	}
	e.mu.Lock()
	now := time.Now()
	target := e.lastSlot.Add(time.Duration(gap) * time.Millisecond)
	if target.After(now) {
		e.lastSlot = target
		e.mu.Unlock()
		return sleepCtx(ctx, target.Sub(now))
	}
	e.lastSlot = now
	e.mu.Unlock()
	return ctx.Err() == nil
}

// sleepCtx 睡一段时间，ctx 取消时立刻醒。返回值表示「睡完了还是被打断了」。
func sleepCtx(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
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

// randIntn 给请求加一点随机抖动，避免整批请求同一毫秒打出去。
func randIntn(n int) int {
	if n <= 0 {
		return 0
	}
	return rand.Intn(n)
}
