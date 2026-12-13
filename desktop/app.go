package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"minotesoffline/internal/config"
	"minotesoffline/internal/minote"
	"minotesoffline/internal/pathx"
	"minotesoffline/internal/weblogin"

	"github.com/wailsapp/wails/v2/pkg/runtime"
)

const appVersion = "1.13.8"

// App 是绑定给前端的主对象。所有导出方法都会变成 window.go.main.App.*。
type App struct {
	ctx context.Context

	mu       sync.Mutex
	layout   pathx.Layout
	db       *minote.DB
	store    *config.Store
	settings config.Settings

	client *minote.Client
	auth   *minote.Auth
	engine *minote.Engine
	web    *weblogin.Login

	syncMu   sync.Mutex
	syncing  bool
	syncStop context.CancelFunc
	webStop  context.CancelFunc
	boot     sync.Once
}

// NewApp 同步打开本地库：Wails 的 OnStartup 与前端首个请求存在竞争，
// 数据层必须在构造期就绪，否则首屏会打空。
func NewApp() *App {
	layout, err := pathx.Current()
	if err != nil {
		// 极端环境（LOCALAPPDATA 缺失）退到用户目录，保证还能启动
		home, _ := os.UserHomeDir()
		layout = pathx.At(filepath.Join(home, "MiNotesOffline"))
	}
	_ = layout.Ensure()

	settings, _ := config.LoadSettings(layout.AppSettings())
	settings.Normalize()

	dbPath := layout.DBPath()
	if settings.CustomDataDir != "" {
		custom := filepath.Join(settings.CustomDataDir, "notes.db")
		if _, err := os.Stat(custom); err == nil {
			dbPath = custom
		}
	}
	db, err := minote.OpenDB(dbPath)
	if err != nil {
		// 库坏了就换一个名字重来，不让用户卡在启动
		backup := dbPath + ".broken-" + time.Now().Format("20060102-150405")
		_ = os.Rename(dbPath, backup)
		db, _ = minote.OpenDB(dbPath)
	}

	store, _ := config.NewStore(layout.SyncConfig())
	client := minote.NewClient()
	if store != nil {
		adoptLegacySession(store)
		sess := store.Get()
		// 老账号可能从来没生成过 deviceId：续期时现造会换设备号，
		// 小米那边容易当新设备。这里补一次并落盘，之后一直用同一个。
		if sess.DeviceID == "" && (sess.PassToken != "" || sess.ServiceToken != "") {
			if saved, err := store.Patch(func(s *config.Session) {
				s.DeviceID = minote.NewDeviceID()
			}); err == nil {
				sess = saved
			}
		}
		applyCookies(client, sess)
	}

	app := &App{
		layout:   layout,
		db:       db,
		store:    store,
		settings: settings,
		client:   client,
	}
	app.auth = minote.NewAuth(client, store, app.emit)
	app.attachRenew(client)
	app.engine = &minote.Engine{
		DB:          db,
		Client:      client,
		Notify:      app.emit,
		ImagesDir:   layout.ImagesDir(),
		Concurrency: settings.Concurrency,
		ThrottleMs:  settings.ThrottleMs,
		Fresh:       app.auth.EnsureFresh,
	}
	app.web = weblogin.New(filepath.Join(layout.WebviewDir(), "login_profile"))
	return app
}

// adoptLegacySession 在本地没有任何凭据时，只读地看一眼兄弟工具 MiHealth Offline 的
// sync_config.json。passToken 是账号级票据，借过来就能免扫码续期。
//
// 只搬长期有效的字段；serviceToken 是按 sid 签发的，可能对应别的业务，
// 搬过来反而会让第一次请求撞 401，所以留空让启动时静默换一张新的。
func adoptLegacySession(store *config.Store) {
	if store == nil {
		return
	}
	if cur := store.Get(); cur.PassToken != "" || cur.ServiceToken != "" {
		return
	}
	legacy := pathx.LegacySyncConfig()
	if legacy == "" {
		return
	}
	src, err := config.LoadSessionFile(legacy)
	if err != nil || src.PassToken == "" {
		return
	}
	_, _ = store.Commit(config.Session{
		UserID:     src.UserID,
		CUserID:    src.CUserID,
		PassToken:  src.PassToken,
		Ssecurity:  src.Ssecurity,
		Nickname:   src.Nickname,
		Avatar:     src.Avatar,
		DeviceID:   src.DeviceID,
		LastSyncAt: src.LastSyncAt,
		LoginMode:  "inherit",
	})
}

// attachRenew 给客户端装上续期钩子：401 不再直接判过期，
// 先用本地 passToken 换一张新票，换不出来才算真过期。
func (a *App) attachRenew(c *minote.Client) {
	c.SetRenewHook(func(ctx context.Context) error {
		sess, err := a.auth.RenewSession(ctx)
		if err != nil {
			a.logLine("warn", "登录凭证续期失败："+err.Error())
			return err
		}
		a.logLine("ok", "登录凭证已自动续期，继续用同一个账号（"+sess.UserID+"）")
		return nil
	})
}

func applyCookies(c *minote.Client, s config.Session) {
	if s.UserID != "" {
		c.SetCookie("userId", s.UserID)
	}
	if s.CUserID != "" {
		c.SetCookie("cUserId", s.CUserID)
	}
	if s.ServiceToken != "" {
		c.SetCookie("serviceToken", s.ServiceToken)
	}
	if s.PassToken != "" {
		c.SetCookie("passToken", s.PassToken)
	}
	if s.Ssecurity != "" {
		c.SetCookie("ssecurity", s.Ssecurity)
	}
	if s.DeviceID != "" {
		c.SetCookie("deviceId", s.DeviceID)
	}
	// 图片接口 /file/full 缺了这两个会直接 403，不只是正文接口需要
	c.SetCookie("uLocale", "zh_CN")
}

func (a *App) emit(event string, payload any) {
	if a.ctx == nil {
		return
	}
	runtime.EventsEmit(a.ctx, event, payload)
}

// logLine 把技术细节写进「实时同步日志」。界面提示条永远只用 Friendly 那句话。
func (a *App) logLine(level, msg string) {
	a.emit("sync:log", map[string]any{"level": level, "message": msg, "at": time.Now().UnixMilli()})
}

// reportAuthProblem 记录一条带阶段的技术日志（HTTP 状态、接口路径、响应摘要都在这儿）。
func (a *App) reportAuthProblem(stage string, err error) {
	if err == nil || stage == "" {
		return
	}
	a.logLine("error", stage+"："+err.Error())
}

// markExpired 统一标记登录过期：状态里只存一句人话，原始错误只进日志。
// 触发后前端把右上角胶囊切橙点，并把点击路由改成登录视图。
func (a *App) markExpired(stage string, err error) {
	text := minote.Friendly(err)
	if text == "" {
		text = "登录凭证已过期，请点「重新登录」"
	}
	if _, e := a.store.MarkExpired(text); e != nil {
		a.logLine("warn", "写入过期状态失败："+e.Error())
	}
	a.reportAuthProblem(stage, err)
	a.emit("auth:expired", map[string]any{"session": a.publicSession(), "message": text})
}

// startup 只做轻量动作：0ms 阻塞打开工作台，1s 后再验票。
func (a *App) startup(ctx context.Context) {
	a.ctx = ctx
	go func() {
		time.Sleep(1 * time.Second)
		a.bootCheck()
	}()
}

// bootCheck 启动自检：有效就静默增量同步，70016 才标过期，断网保留凭据。
// 用 sync.Once 保证一个进程里只验一次票。
func (a *App) bootCheck() {
	a.boot.Do(a.doBootCheck)
}

func (a *App) doBootCheck() {
	sess := a.store.Get()
	if sess.ServiceToken == "" && sess.PassToken == "" {
		a.emit("auth:state", map[string]any{"session": a.publicSession()})
		return
	}
	ctx, cancel := context.WithTimeout(a.baseCtx(), 25*time.Second)
	defer cancel()

	// 本地只有 passToken（例如刚从兄弟工具借过来的），先静默换一张 i.mi.com 的票
	if sess.ServiceToken == "" {
		if _, err := a.auth.RenewServiceToken(ctx); err != nil {
			a.reportAuthProblem("继承登录态换票", err)
		} else {
			sess = a.store.Get()
			applyCookies(a.client, sess)
		}
	}
	if sess.ServiceToken == "" {
		a.emit("auth:state", map[string]any{"session": a.publicSession()})
		return
	}

	// 启动就预刷新一次：票龄过 12 分钟的话，不修的话紧接着的验票必撞 401
	if err := a.auth.EnsureFresh(ctx); err != nil {
		a.reportAuthProblem("启动预刷新", err)
	}

	ok, expired, err := a.auth.Verify(ctx)
	switch {
	case ok:
		if _, e := a.store.MarkAlive(); e == nil {
			applyCookies(a.client, a.store.Get())
		}
		a.refreshProfile(ctx)
		a.emitSession("auth:alive")
		a.emit("toast", map[string]any{
			"kind": "ok", "text": "登录状态有效。要拉云端笔记时点「同步」，默认只取最新 10 条。",
		})
	case expired:
		// 到这一步说明 passToken 也换不出票了，只能重新登录
		a.markExpired("启动验票", err)
	default:
		// 网络类错误：只提示，不翻过期
		a.reportAuthProblem("启动验票", err)
		a.emit("toast", map[string]any{
			"kind": "warn", "text": "暂时连不上小米服务，已保留登录状态，稍后可手动同步",
		})
		a.emitSession("auth:alive")
	}
}

// refreshProfile 补真实昵称与头像，并把头像缓存到本机。失败不影响登录态。
func (a *App) refreshProfile(ctx context.Context) {
	nick, avatar, uid, err := a.auth.RefreshProfile(ctx)
	if err != nil {
		return
	}
	if nick == "" && avatar == "" && uid == "" {
		return
	}
	_, _ = a.store.Patch(func(s *config.Session) {
		if nick != "" {
			s.Nickname = nick
		}
		if avatar != "" {
			s.Avatar = avatar
		}
		if s.UserID == "" && uid != "" {
			s.UserID = uid
		}
	})
	if avatar != "" {
		a.cacheAvatar(avatar)
	}
}

// cacheAvatar 下载头像到 config\user_avatar.jpg，断网时前端仍能显示。
func (a *App) cacheAvatar(url string) {
	ctx, cancel := context.WithTimeout(a.baseCtx(), 15*time.Second)
	defer cancel()
	resp, err := a.client.Request(ctx, "GET", url, nil, map[string]string{
		"Referer": "https://i.mi.com/",
		"Accept":  "image/avif,image/webp,image/png,image/*,*/*;q=0.8",
	})
	if err != nil {
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil || len(data) < 256 {
		return
	}
	_ = os.MkdirAll(a.layout.ConfigDir(), 0o755)
	_ = os.WriteFile(a.layout.AvatarPath(), data, 0o644)
}

// avatarSrc 优先用本机缓存头像，其次退回远端 URL。
func (a *App) avatarSrc(remote string) string {
	if st, err := os.Stat(a.layout.AvatarPath()); err == nil && st.Size() > 0 {
		return "/avatar?v=" + fmt.Sprint(st.ModTime().Unix())
	}
	// 复用另一款离线工具留下的同款头像
	if legacy := pathx.LegacyAvatarPath(); legacy != "" {
		if st, err := os.Stat(legacy); err == nil && st.Size() > 0 {
			if data, err := os.ReadFile(legacy); err == nil {
				_ = os.MkdirAll(a.layout.ConfigDir(), 0o755)
				if os.WriteFile(a.layout.AvatarPath(), data, 0o644) == nil {
					return "/avatar?v=" + fmt.Sprint(st.ModTime().Unix())
				}
			}
		}
	}
	return remote
}

// AvatarFile 给 /avatar 路由用。
func (a *App) AvatarFile() string { return a.layout.AvatarPath() }

// publicSession 是带本机头像地址的对外会话。
func (a *App) publicSession() minote.PublicSession {
	sess := a.store.Get()
	pub := minote.Public(sess)
	pub.Avatar = a.avatarSrc(sess.Avatar)
	pub.LastError = sanitizeLastError(sess.LastError)
	return pub
}

// sanitizeLastError 兜住旧版本写进配置里的原始错误（HTTP 状态、JSON 响应体、完整 URL）。
// 这些内容只该待在日志里，绝不能顺着胶囊或弹窗糊到界面上面。
func sanitizeLastError(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	if strings.ContainsAny(s, "{}<>\"") || strings.Contains(s, "http") ||
		strings.Contains(s, "HTTP") || strings.Contains(s, "|") || strings.Contains(s, "code=") {
		return "登录凭证已过期，请点「重新登录」"
	}
	return s
}

func (a *App) emitSession(event string) {
	a.emit(event, map[string]any{"session": a.publicSession()})
}

// baseCtx 保证后台任务永远有一个可用 ctx。
func (a *App) baseCtx() context.Context {
	if a.ctx != nil {
		return a.ctx
	}
	return context.Background()
}

func (a *App) syncSilently() {
	opt := minote.SyncOptions{Range: minote.RangeLatest10}
	if _, err := a.SyncNow(opt); err != nil {
		a.emit("sync:error", map[string]any{"message": minote.Friendly(err), "detail": err.Error()})
	}
}

// ---------- 首屏 ----------

type FolderView struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Kind  string `json:"kind"`
	Count int    `json:"count"`
	Icon  string `json:"icon"`
}

type Bootstrap struct {
	Version  string               `json:"version"`
	Stats    minote.Stats         `json:"stats"`
	Session  minote.PublicSession `json:"session"`
	Settings config.Settings      `json:"settings"`
	Folders  []FolderView         `json:"folders"`
	DataDir  string               `json:"dataDir"`
	DBPath   string               `json:"dbPath"`
	ADB      bool                 `json:"adb"`
}

// Bootstrap 返回首屏所需的全部数据，一次调用完成。
func (a *App) Bootstrap() Bootstrap {
	stats := a.db.Stats()
	stats.DBBytes = fileSize(a.layout.DBPath())
	return Bootstrap{
		Version:  appVersion,
		Stats:    stats,
		Session:  a.publicSession(),
		Settings: a.settings,
		Folders:  a.folderViews(),
		DataDir:  a.layout.Root,
		DBPath:   a.layout.DBPath(),
		ADB:      minote.FindADB() != "",
	}
}

// Account 单独返回账号视图（前端在登录事件后刷新胶囊时用）。
func (a *App) Account() minote.PublicSession { return a.publicSession() }

func (a *App) folderViews() []FolderView {
	stats := a.db.Stats()
	out := []FolderView{
		{ID: "all", Name: "全部笔记", Kind: "all", Count: stats.Notes, Icon: "list"},
	}
	folders, err := a.db.Folders()
	if err == nil {
		var uncategorized, private *minote.Folder
		var users []minote.Folder
		for i := range folders {
			f := folders[i]
			switch f.ID {
			case "0":
				uncategorized = &folders[i]
			case "-4":
				private = &folders[i]
			default:
				users = append(users, f)
			}
		}
		if uncategorized != nil && uncategorized.Count > 0 {
			out = append(out, FolderView{ID: "0", Name: "未分类", Kind: "uncategorized", Count: uncategorized.Count, Icon: "doc"})
		}
		for _, f := range users {
			out = append(out, FolderView{ID: f.ID, Name: f.Name, Kind: "user", Count: f.Count, Icon: "folder"})
		}
		if private != nil {
			out = append(out, FolderView{ID: "-4", Name: "私密笔记", Kind: "private", Count: private.Count, Icon: "lock"})
		} else {
			out = append(out, FolderView{ID: "-4", Name: "私密笔记", Kind: "private", Count: 0, Icon: "lock"})
		}
	}
	return out
}

// NoteList 是第二栏列表的返回体。
// Truncated 表示命中条数超过 NoteListLimit，前端要提示「仅展示前 N 条」，
// 不能像以前那样悄悄砍掉几千条还装作全部都在。
type NoteList struct {
	Rows      []minote.NoteMeta `json:"rows"`
	Truncated bool              `json:"truncated"`
	Limit     int               `json:"limit"`
}

// ListNotes 按文件夹 + 关键词查询，排序由 sortBy/sortOrder 决定。
// 传空值就用设置里的偏好，保证重启后还是用户上次选的顺序。
func (a *App) ListNotes(folderID, query, sortBy, sortOrder string) (NoteList, error) {
	if sortBy == "" {
		sortBy = a.settings.SortBy
	}
	if sortOrder == "" {
		sortOrder = a.settings.SortOrder
	}
	rows, truncated, err := a.db.NotesInFolder(folderID, query, sortBy, sortOrder)
	return NoteList{Rows: rows, Truncated: truncated, Limit: minote.NoteListLimit}, err
}

// NoteView 是阅读器需要的数据。
type NoteView struct {
	Note       minote.Note    `json:"note"`
	HTML       string         `json:"html"`
	Markdown   string         `json:"markdown"`
	Images     []minote.Image `json:"images"`
	FolderName string         `json:"folderName"`
}

func (a *App) GetNote(id string) (NoteView, error) {
	n, err := a.db.GetNote(id)
	if err != nil {
		return NoteView{}, fmt.Errorf("笔记不存在或已删除")
	}
	imgs, _ := a.db.ImagesFor(n.ID)
	// 图片映射两条路都走：数据库里记的精确文件名优先，
	// 对不上（扩展名被换过、文件被挪过、老版本没写名字）就按 <urlSafeFileID>.*
	// 在磁盘上找一次，找到了顺手把库里的记录修正，免得下次又找不到。
	//
	// 索引按需创建：NewImageIndex 要 ReadDir 整个 images 目录，库里几千张图时
	// 每次点笔记都扫一遍纯属浪费。99% 的笔记映射是齐的，走不到这里。
	var idx *minote.ImageIndex
	ensureIdx := func() *minote.ImageIndex {
		if idx == nil {
			idx = minote.NewImageIndex(a.layout.ImagesDir())
		}
		return idx
	}
	imgDir := a.layout.ImagesDir()
	ref := map[string]string{}
	for i := range imgs {
		im := imgs[i]
		if im.Status == minote.ImageGone {
			continue
		}
		name := im.Name
		fileOK := name != "" && fileSize(filepath.Join(imgDir, name)) > 0
		if !fileOK {
			if fixed, ok := ensureIdx().Resolve(im.FileID); ok {
				name = fixed
				im.Name = fixed
				imgs[i] = im
				_ = a.db.UpsertImage(im)
				fileOK = true
			}
		}
		if fileOK {
			ref[im.FileID] = name
		}
	}
	html := minote.BodyToHTML(n.Content, minote.RenderOptions{Images: func(k string) (string, bool) {
		if v, ok := ref[k]; ok {
			return v, true
		}
		// 正文里引用了、但库里没登记过的图（老库、导入库）也按文件名兜底匹配
		if name, ok := idx.Resolve(k); ok {
			ref[k] = name
			return name, true
		}
		return "", false
	}})
	if n.Private && !n.Decrypted && minote.LooksEncrypted(n.Content) {
		html = `<p class="miss">这条私密笔记仍是密文。通过「导入」选择手机上的 note.db（含 files/miui_notes_secret_*）后会自动解密。</p>`
	}
	images := map[string]string{}
	for k, v := range ref {
		images[k] = a.settings.ImageFolder + "/" + v
	}
	md := minote.NoteMarkdown(n, minote.ExportOptions{
		TitleStyle:  a.settings.TitleStyle,
		Frontmatter: true,
		ImageFolder: a.settings.ImageFolder,
	}, images)
	return NoteView{Note: n, HTML: html, Markdown: md, Images: imgs, FolderName: n.FolderName}, nil
}

// CopyMarkdown 返回单条笔记的 Markdown，前端写入剪贴板。
func (a *App) CopyMarkdown(id string) (string, error) {
	v, err := a.GetNote(id)
	if err != nil {
		return "", err
	}
	return v.Markdown, nil
}

// ---------- 同步 ----------

// SyncNow 单实例、可中断的增量同步。opt 决定拉取范围。
func (a *App) SyncNow(opt minote.SyncOptions) (minote.SyncStats, error) {
	if opt.Range == "" {
		opt.Range = a.settings.SyncRange
		if opt.Range == "" {
			opt.Range = minote.RangeLatest10
		}
	}
	if opt.Range == minote.RangeFolder && opt.FolderID == "" {
		opt.FolderID = a.settings.SyncFolder
	}

	a.syncMu.Lock()
	if a.syncing {
		a.syncMu.Unlock()
		return minote.SyncStats{}, errors.New("同步正在进行中")
	}
	sess := a.store.Get()
	if sess.ServiceToken == "" {
		a.syncMu.Unlock()
		return minote.SyncStats{}, errors.New("尚未登录")
	}
	ctx, cancel := context.WithCancel(a.baseCtx())
	a.syncing = true
	a.syncStop = cancel
	a.syncMu.Unlock()

	defer func() {
		cancel()
		a.syncMu.Lock()
		a.syncing = false
		a.syncStop = nil
		a.syncMu.Unlock()
	}()

	a.engine.Concurrency = a.settings.Concurrency
	a.engine.ThrottleMs = a.settings.ThrottleMs
	a.emit("sync:start", map[string]any{"at": time.Now().Unix(), "range": opt.Range})

	// 点「同步」时先预刷新：票龄超 12 分钟就先换票，用户看不到一次 401 的重试
	if err := a.auth.EnsureFresh(ctx); err != nil {
		a.reportAuthProblem("同步前预刷新", err)
	}

	// 记住这次选的范围，下次打开还是它
	if opt.Range != a.settings.SyncRange || opt.FolderID != a.settings.SyncFolder {
		a.settings.SyncRange = opt.Range
		a.settings.SyncFolder = opt.FolderID
		_ = config.SaveSettings(a.layout.AppSettings(), a.settings)
	}

	stats, err := a.engine.RunWith(ctx, opt)
	if err != nil {
		// 401/70016 到这里说明静默续期也没救回来，才翻过期
		if minote.IsAuthExpired(err) {
			a.markExpired("同步", err)
		} else {
			a.reportAuthProblem("同步", err)
		}
		// 回来的错误只带人话，前端直接 toast 也不会露出 JSON
		return stats, errors.New(minote.Friendly(err))
	}

	// 同步途中撞到失效的票：拦截器那次没救回来（比如换票时正好断网）。
	// 这里在同一调用链里强制换一次票，然后把本次同步接着跑完，
	// 用户点一次「同步」就够，不用自己再点第二下。
	if stats.AuthFailed && !stats.Canceled && ctx.Err() == nil {
		a.logLine("warn", "同步途中登录凭证失效，正在续期并接着把这次同步跑完…")
		if _, rerr := a.auth.RenewServiceToken(ctx); rerr != nil {
			a.markExpired("同步续期", rerr)
			return stats, errors.New(minote.Friendly(rerr))
		}
		// 新票已经在 renewLocked 里写回内存 jar 与配置，直接重跑即可：
		// 上一次没抓成功的笔记这次会重新进 todo，已入库的照常跳过。
		again, aerr := a.engine.RunWith(ctx, opt)
		if aerr != nil {
			if minote.IsAuthExpired(aerr) {
				a.markExpired("同步重试", aerr)
			} else {
				a.reportAuthProblem("同步重试", aerr)
			}
			return again, errors.New(minote.Friendly(aerr))
		}
		if again.AuthFailed {
			a.markExpired("同步重试", errors.New("续期后接口仍拒绝，需要重新登录"))
			return again, errors.New("登录凭证已过期，请重新登录后再同步")
		}
		a.logLine("ok", "续期后本次同步已跑完："+again.Message)
		stats = again
	}

	if !stats.Canceled {
		a.store.Patch(func(s *config.Session) { s.LastSyncAt = time.Now().Unix() })
	}
	a.emit("sync:done", stats)
	a.emit("folders:refresh", a.folderViews())
	a.emit("notes:refresh", nil)
	return stats, nil
}

// CancelSync 立即中断同步：后续网络请求按 ctx 取消，已入库的笔记保留。
func (a *App) CancelSync() bool {
	a.syncMu.Lock()
	defer a.syncMu.Unlock()
	if a.syncStop == nil {
		return false
	}
	a.syncStop()
	return true
}

// VerifyNow 手动验票。401 会先走静默续期，续不回来才算过期。
func (a *App) VerifyNow() (minote.PublicSession, error) {
	ctx, cancel := context.WithTimeout(a.baseCtx(), 20*time.Second)
	defer cancel()
	if err := a.auth.EnsureFresh(ctx); err != nil {
		a.reportAuthProblem("手动验票预刷新", err)
	}
	ok, expired, err := a.auth.Verify(ctx)
	if expired {
		a.markExpired("手动验票", err)
		return a.publicSession(), errors.New(minote.Friendly(err))
	}
	if ok {
		a.store.MarkAlive()
		a.refreshProfile(ctx)
		a.emitSession("auth:alive")
		return a.publicSession(), nil
	}
	if err != nil {
		a.reportAuthProblem("手动验票", err)
		return a.publicSession(), errors.New(minote.Friendly(err))
	}
	return a.publicSession(), errors.New("尚未登录")
}

// ---------- 登录 ----------

// LoginQRStart 生成二维码并启动单实例长轮询。
func (a *App) LoginQRStart() (minote.QRInfo, error) {
	ctx, cancel := context.WithTimeout(a.ctx, 25*time.Second)
	defer cancel()
	return a.auth.StartQR(ctx)
}

// LoginQRStop 关闭登录弹窗时停止轮询。
func (a *App) LoginQRStop() { a.auth.StopQR() }

// LoginWebStart 打开 WebView2 内核的官方登录窗口，成功后自动接管 Cookie。
func (a *App) LoginWebStart() error {
	a.LoginWebStop()
	ctx, cancel := context.WithCancel(a.ctx)
	a.webStop = cancel
	a.emit("weblogin:opening", map[string]any{"url": a.web.StartURL})
	go func() {
		defer cancel()
		cookies, err := a.web.Run(ctx)
		if err != nil {
			a.reportAuthProblem("网页登录", err)
			a.emit("weblogin:fail", map[string]any{
				"message": minote.Friendly(err), "detail": err.Error(),
			})
			return
		}
		sess, err := a.auth.AdoptCookies(a.ctx, cookies)
		if err != nil {
			a.reportAuthProblem("网页登录接管", err)
			a.emit("weblogin:fail", map[string]any{
				"message": minote.Friendly(err), "detail": err.Error(),
			})
			return
		}
		if sess.Avatar != "" {
			a.cacheAvatar(sess.Avatar)
		}
		// 登录成功即翻正状态：过期标记、错误横幅一起清掉
		if _, e := a.store.MarkAlive(); e == nil {
			applyCookies(a.client, a.store.Get())
		}
		a.emit("weblogin:ok", map[string]any{"session": a.publicSession()})
	}()
	return nil
}

// RefreshAccount 主动刷新一次昵称与头像（登录成功后前端调它把胶囊换成真头像）。
func (a *App) RefreshAccount() minote.PublicSession {
	ctx, cancel := context.WithTimeout(a.baseCtx(), 15*time.Second)
	defer cancel()
	a.refreshProfile(ctx)
	return a.publicSession()
}

// LoginWebStop 取消登录窗口。
func (a *App) LoginWebStop() {
	if a.webStop != nil {
		a.webStop()
		a.webStop = nil
	}
	a.web.Stop()
}

// Logout 清空凭据，本地笔记保留。
func (a *App) Logout() error {
	a.auth.StopQR()
	a.LoginWebStop()
	if err := a.store.Clear(); err != nil {
		return err
	}
	a.client = minote.NewClient()
	a.auth.Client = a.client
	a.engine.Client = a.client
	a.attachRenew(a.client)
	a.emitSession("auth:logout")
	return nil
}

// ---------- 设置 ----------

func (a *App) GetSettings() config.Settings { return a.settings }

// SaveSettings 持久化并即时生效。
func (a *App) SaveSettings(s config.Settings) (config.Settings, error) {
	s.Normalize()
	if s.CustomDataDir != "" {
		if st, err := os.Stat(s.CustomDataDir); err != nil || !st.IsDir() {
			return a.settings, errors.New("自定义数据目录不存在")
		}
	}
	if err := config.SaveSettings(a.layout.AppSettings(), s); err != nil {
		return a.settings, err
	}
	a.settings = s
	a.engine.Concurrency = s.Concurrency
	a.engine.ThrottleMs = s.ThrottleMs
	return s, nil
}

// PickExportDir 打开 Windows 原生目录选择器。
func (a *App) PickExportDir() (string, error) {
	dir, err := runtime.OpenDirectoryDialog(a.ctx, runtime.OpenDialogOptions{
		Title:                "选择导出目录（可直接选 Obsidian 仓库）",
		DefaultDirectory:     a.defaultExportDir(),
		CanCreateDirectories: true,
	})
	return dir, err
}

func (a *App) defaultExportDir() string {
	if a.settings.ExportDir != "" {
		return a.settings.ExportDir
	}
	if home, err := os.UserHomeDir(); err == nil {
		return filepath.Join(home, "Desktop")
	}
	return a.layout.Root
}

// RevealDir 在资源管理器里打开目录。
func (a *App) RevealDir(path string) {
	if path == "" {
		path = a.layout.Root
	}
	openFolder(path)
}

// OpenExternalURL 仅允许 http/https 协议，防止恶意协议注入，并交由系统默认浏览器打开。
// 正文里的链接跑在 WebView 里，任何情况下都不该让它在应用窗口内导航；
// 白名单两道：协议只认 http/https，且必须带 host（"http:///x" 这类没有主机的也算无效）。
func (a *App) OpenExternalURL(rawURL string) error {
	target, err := normalizeExternalURL(rawURL)
	if err != nil {
		return err
	}
	if a.ctx != nil {
		runtime.BrowserOpenURL(a.ctx, target)
		return nil
	}
	return execCommand("rundll32.exe", "url.dll,FileProtocolHandler", target).Start()
}

// normalizeExternalURL 是 OpenExternalURL 的校验部分，单独拆出来是为了能在测试里
// 只验白名单、不真的拉起浏览器（测试进程一旦真开浏览器就失控了）。
func normalizeExternalURL(rawURL string) (string, error) {
	rawURL = strings.TrimSpace(rawURL)
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" {
		return "", errors.New("无效的网址")
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", errors.New("仅支持打开 http 或 https 链接")
	}
	return u.String(), nil
}

// ---------- 导出 ----------

// Export 执行导出，返回落盘结果。
func (a *App) Export(opt minote.ExportOptions) (minote.ExportResult, error) {
	if opt.TitleStyle == "" {
		opt.TitleStyle = a.settings.TitleStyle
	}
	if opt.ImageFolder == "" {
		opt.ImageFolder = a.settings.ImageFolder
	}
	res, err := a.engine.Export(a.ctx, opt)
	if err != nil {
		return res, err
	}
	a.settings.ExportDir = filepath.Dir(res.Path)
	if opt.Mode != minote.ModeZip {
		a.settings.ExportDir = opt.Dir
	}
	a.settings.LastExportMode = opt.Mode
	a.settings.LastExportAt = time.Now().Unix()
	_ = config.SaveSettings(a.layout.AppSettings(), a.settings)
	return res, nil
}

// ---------- 本地库导入 ----------

// PickNoteDB 选择本地 note.db。
func (a *App) PickNoteDB() (string, error) {
	return runtime.OpenFileDialog(a.ctx, runtime.OpenDialogOptions{
		Title: "选择 note.db（小米便签本地数据库）",
		Filters: []runtime.FileFilter{
			{DisplayName: "SQLite 数据库 (*.db)", Pattern: "*.db"},
			{DisplayName: "所有文件", Pattern: "*.*"},
		},
	})
}

// ImportLocalDB 导入 note.db，自动在上级目录找密钥与附件。
func (a *App) ImportLocalDB(dbPath string) (minote.ImportResult, error) {
	if dbPath == "" {
		return minote.ImportResult{}, errors.New("没有选择数据库文件")
	}
	if st, err := os.Stat(dbPath); err != nil || st.IsDir() {
		return minote.ImportResult{}, errors.New("数据库文件不存在")
	}
	a.emit("import:start", map[string]any{"path": dbPath})
	dumpDir := filepath.Dir(filepath.Dir(dbPath)) // .../databases/note.db → 上一级
	res, err := a.engine.ImportLocalDB(a.ctx, dbPath, dumpDir, "localdb")
	if err != nil {
		return res, err
	}
	a.emit("import:done", res)
	a.emit("folders:refresh", a.folderViews())
	a.emit("notes:refresh", nil)
	return res, nil
}

// ADBDevices 列出已连接设备。
func (a *App) ADBDevices() ([]minote.Device, error) {
	adb := minote.FindADB()
	if adb == "" {
		return nil, errors.New("没有找到 adb.exe，请安装 platform-tools 并加入 PATH")
	}
	return minote.ListDevices(a.ctx, adb)
}

// ADBPull 通过 root 拉取手机库并自动解密导入。
func (a *App) ADBPull(serial string) (minote.ImportResult, error) {
	adb := minote.FindADB()
	if adb == "" {
		return minote.ImportResult{}, errors.New("没有找到 adb.exe")
	}
	work := filepath.Join(a.layout.DataDir(), "import_tmp", time.Now().Format("20060102-150405"))
	defer os.RemoveAll(work)
	a.emit("import:start", map[string]any{"path": "adb:" + serial})
	dump, err := minote.PullDump(a.ctx, adb, serial, work)
	if err != nil {
		return minote.ImportResult{}, err
	}
	res, err := a.engine.ImportLocalDB(a.ctx,
		filepath.Join(dump, "databases", "note.db"), dump, "adb")
	if err != nil {
		return res, err
	}
	a.emit("import:done", res)
	a.emit("folders:refresh", a.folderViews())
	a.emit("notes:refresh", nil)
	return res, nil
}

// ---------- 数据目录迁移 ----------

// MigrateDataDir 把 config/ 与 data/ 复制到新目录并切换指针。
// WebView 缓存不搬，重启后自动重建。
func (a *App) MigrateDataDir(newRoot string) (string, error) {
	if newRoot == "" {
		return "", errors.New("请选择目录")
	}
	abs, err := filepath.Abs(newRoot)
	if err != nil {
		return "", err
	}
	if samePath(abs, a.layout.Root) {
		return abs, errors.New("目标目录与当前目录相同")
	}
	if err := os.MkdirAll(abs, 0o755); err != nil {
		return "", err
	}
	a.syncMu.Lock()
	defer a.syncMu.Unlock()
	if a.syncing {
		return "", errors.New("同步进行中，稍后再迁移")
	}
	// 先关库，避免复制到半截 WAL
	if a.db != nil {
		a.db.Close()
	}
	for _, sub := range []string{"config", "data"} {
		if err := copyTree(filepath.Join(a.layout.Root, sub), filepath.Join(abs, sub)); err != nil {
			a.reopenDB()
			return "", fmt.Errorf("复制 %s 失败: %w", sub, err)
		}
	}
	if err := pathx.SetRoot(abs); err != nil {
		a.reopenDB()
		return "", err
	}
	a.layout = pathx.At(abs)
	a.reopenDB()
	// 依赖路径的组件全部改指向新目录，避免继续读写旧位置
	a.engine.ImagesDir = a.layout.ImagesDir()
	a.engine.DB = a.db
	sess := a.store.Get()
	if st, err := config.NewStore(a.layout.SyncConfig()); err == nil {
		if _, err := st.Commit(sess); err == nil {
			a.store = st
			a.auth.Store = st
		}
	}
	a.web = weblogin.New(filepath.Join(a.layout.WebviewDir(), "login_profile"))
	a.settings.CustomDataDir = abs
	_ = config.SaveSettings(a.layout.AppSettings(), a.settings)
	return abs, nil
}

func (a *App) reopenDB() {
	db, err := minote.OpenDB(a.layout.DBPath())
	if err == nil {
		a.db = db
		a.engine.DB = db
	}
}

// ReloadDB 重新打开本地库（外部替换了 notes.db 时用）。
func (a *App) ReloadDB() Bootstrap {
	a.syncMu.Lock()
	defer a.syncMu.Unlock()
	if a.db != nil {
		a.db.Close()
	}
	a.reopenDB()
	return a.Bootstrap()
}

// RestartApp 由前端「立即重启」调用。
func (a *App) RestartApp() {
	exe, err := os.Executable()
	if err != nil {
		return
	}
	cmd := execCommand(exe, "--restarted")
	_ = cmd.Start()
	runtime.Quit(a.ctx)
}

func samePath(a, b string) bool {
	aa, _ := filepath.Abs(a)
	bb, _ := filepath.Abs(b)
	return strings.EqualFold(filepath.Clean(aa), filepath.Clean(bb))
}

func copyTree(src, dst string) error {
	info, err := os.Stat(src)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if !info.IsDir() {
		return copyFileContent(src, dst)
	}
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return err
	}
	entries, err := os.ReadDir(src)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if err := copyTree(filepath.Join(src, e.Name()), filepath.Join(dst, e.Name())); err != nil {
			return err
		}
	}
	return nil
}

func copyFileContent(src, dst string) error {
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

func fileSize(p string) int64 {
	if st, err := os.Stat(p); err == nil {
		return st.Size()
	}
	return 0
}
