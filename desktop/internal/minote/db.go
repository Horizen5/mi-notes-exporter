package minote

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// Note 是本地库中的一条笔记。
type Note struct {
	ID         string `json:"id"`
	FolderID   string `json:"folderId"`
	FolderName string `json:"folderName"`
	Title      string `json:"title"`
	Snippet    string `json:"snippet"`
	Content    string `json:"content"` // 平台原始正文（XML / 纯文本）
	Plain      string `json:"plain"`   // 去标签后的可检索文本
	CreatedAt  int64  `json:"createdAt"`
	ModifiedAt int64  `json:"modifiedAt"`
	Private    bool   `json:"private"`
	Decrypted  bool   `json:"decrypted"`
	ImageCount int    `json:"imageCount"`
	// ImageRefs 是这条笔记「应该有」的全部图片 fileId，入库时一次算清写死。
	// 之后判断图片齐没齐只看它，不用再从正文里猜，也不会因为正文改版漏图。
	ImageRefs []string `json:"-"`
	// ImagesComplete 表示这条笔记的图片已经全部落地（含「云端已失效」的占位记录）。
	// 它是「这条笔记同步完了」的唯一标准：正文入库但这里是 false，下次同步必须重来。
	ImagesComplete bool   `json:"imagesComplete"`
	Color          string `json:"color"`
	Source         string `json:"source"` // cloud | localdb | adb
	FetchedAt      int64  `json:"fetchedAt"`
}

// NoteMeta 是列表用的轻量结构，不带正文。
type NoteMeta struct {
	ID         string `json:"id"`
	FolderID   string `json:"folderId"`
	FolderName string `json:"folderName"`
	Title      string `json:"title"`
	Snippet    string `json:"snippet"`
	ModifiedAt int64  `json:"modifiedAt"`
	CreatedAt  int64  `json:"createdAt"`
	Private    bool   `json:"private"`
	Decrypted  bool   `json:"decrypted"`
	ImageCount int    `json:"imageCount"`
	Source     string `json:"source"`
}

// Folder 是左栏条目。
type Folder struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Kind   string `json:"kind"` // user | private | uncategorized
	Count  int    `json:"count"`
	Order  int    `json:"order"`
	System bool   `json:"system"`
}

// 图片记录状态。gone 表示云端确实已经没有这张图（404/410），
// 留着这条记录是为了不再拿同一张死图反复撞接口。
const (
	ImageOK   = "ok"
	ImageGone = "gone"
)

// Image 是图片缓存记录。
type Image struct {
	NoteID string `json:"noteId"`
	FileID string `json:"fileId"`
	Name   string `json:"name"`
	Ext    string `json:"ext"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
	Status string `json:"status"`
}

// DB 封装本地索引库。
type DB struct {
	sql *sql.DB
}

const schema = `
create table if not exists folders(
  id   text primary key,
  name text not null,
  kind text not null default 'user',
  sort integer not null default 0
);
create table if not exists notes(
  id          text primary key,
  folder_id   text not null default '0',
  title       text not null default '',
  snippet     text not null default '',
  content     text not null default '',
  plain       text not null default '',
  created_at  integer not null default 0,
  modified_at integer not null default 0,
  private     integer not null default 0,
  decrypted   integer not null default 0,
  image_count integer not null default 0,
  image_refs  text not null default '',
  images_complete integer not null default 0,
  color       text not null default '',
  source      text not null default 'cloud',
  fetched_at  integer not null default 0
);
create index if not exists idx_notes_folder on notes(folder_id);
create index if not exists idx_notes_modified on notes(modified_at desc);
create index if not exists idx_notes_created on notes(created_at desc);
-- 列表的两种排序都带 folder_id 过滤，复合索引让 order by 直接走索引，
-- 免得每次切文件夹都全表扫一遍再排序。
create index if not exists idx_notes_folder_modified on notes(folder_id, modified_at desc, id desc);
create index if not exists idx_notes_folder_created on notes(folder_id, created_at desc, id desc);
create table if not exists images(
  note_id text not null,
  file_id text not null,
  name    text not null,
  ext     text not null default '.jpg',
  size    integer not null default 0,
  sha256  text not null default '',
  status  text not null default 'ok',
  primary key(note_id, file_id)
);
create table if not exists meta(k text primary key, v text not null default '');
`

// ensureColumns 给老库补列。1.13.4 及更早的库没有 image_refs / images_complete /
// status 三列，直接 alter 加，已经存在就跳过（SQLite 没有 if not exists 写法）。
func ensureColumns(s *sql.DB) error {
	adds := [][3]string{
		{"notes", "image_refs", "text not null default ''"},
		{"notes", "images_complete", "integer not null default 0"},
		{"images", "status", "text not null default 'ok'"},
	}
	for _, a := range adds {
		if hasColumn(s, a[0], a[1]) {
			continue
		}
		if _, err := s.Exec("alter table " + a[0] + " add column " + a[1] + " " + a[2]); err != nil {
			if strings.Contains(err.Error(), "duplicate column") {
				continue
			}
			return fmt.Errorf("升级本地库失败（%s.%s）: %w", a[0], a[1], err)
		}
	}
	return nil
}

func hasColumn(s *sql.DB, table, name string) bool {
	rows, err := s.Query("pragma table_info(" + table + ")")
	if err != nil {
		return false
	}
	defer rows.Close()
	for rows.Next() {
		var (
			cid     int
			colName string
			colType string
			notNull int
			dflt    any
			pk      int
		)
		if err := rows.Scan(&cid, &colName, &colType, &notNull, &dflt, &pk); err != nil {
			return false
		}
		if strings.EqualFold(colName, name) {
			return true
		}
	}
	return false
}

// OpenDB 打开（必要时创建）本地索引库。
func OpenDB(path string) (*DB, error) {
	dsn := fmt.Sprintf("file:%s?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)",
		filepath.ToSlash(path))
	s, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	s.SetMaxOpenConns(4)
	s.SetConnMaxIdleTime(5 * time.Minute)
	if _, err := s.Exec(schema); err != nil {
		s.Close()
		return nil, fmt.Errorf("初始化本地库失败: %w", err)
	}
	if err := ensureColumns(s); err != nil {
		s.Close()
		return nil, err
	}
	return &DB{sql: s}, nil
}

func (d *DB) Close() error { return d.sql.Close() }

// UpsertFolder 写入或更新一个文件夹。
func (d *DB) UpsertFolder(f Folder) error {
	_, err := d.sql.Exec(`insert into folders(id,name,kind,sort) values(?,?,?,?)
		on conflict(id) do update set name=excluded.name, kind=excluded.kind, sort=excluded.sort`,
		f.ID, f.Name, f.Kind, f.Order)
	return err
}

// UpsertNote 写入或更新一条笔记。
func (d *DB) UpsertNote(n Note) error {
	return d.UpsertNoteTx(n, nil)
}

// UpsertNoteTx 在一个事务里写笔记与它的图片记录。
// 同步引擎每抓完一条就调一次，错一条不影响已入库的其它笔记。
// 写库失败必须带上具体 SQL 上下文，方便在同步日志里定位。
func (d *DB) UpsertNoteTx(n Note, imgs []Image) error {
	if n.FetchedAt == 0 {
		n.FetchedAt = time.Now().Unix()
	}
	if n.Source == "" {
		n.Source = "cloud"
	}
	tx, err := d.sql.Begin()
	if err != nil {
		return fmt.Errorf("开启事务失败（id=%s）: %w", n.ID, err)
	}
	defer tx.Rollback()

	// 本地已经解密过的私密笔记不能被云端密文盖回去。
	// 云端接口拿到的私密笔记正文仍是密文（或干脆没给正文），
	// 直接覆盖会让用户手里唯一一份明文消失，而且 decrypted 位一丢，
	// 下次还得重新导入手机库才能解。
	var localPriv, localDec int
	var localContent, localPlain string
	switch err := tx.QueryRow(`select private, decrypted, content, plain from notes where id=?`, n.ID).
		Scan(&localPriv, &localDec, &localContent, &localPlain); {
	case err == nil:
		if localPriv == 1 && localDec == 1 &&
			(LooksEncrypted(n.Content) || strings.TrimSpace(n.Content) == "") {
			n.Content = localContent
			n.Plain = localPlain
			n.Decrypted = true
			n.Private = true
		}
	}

	if _, err := tx.Exec(`insert into notes(
		id,folder_id,title,snippet,content,plain,created_at,modified_at,private,decrypted,image_count,
		image_refs,images_complete,color,source,fetched_at)
		values(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		on conflict(id) do update set
			folder_id=excluded.folder_id, title=excluded.title, snippet=excluded.snippet,
			content=excluded.content, plain=excluded.plain, created_at=excluded.created_at,
			modified_at=excluded.modified_at, private=excluded.private, decrypted=excluded.decrypted,
			image_count=excluded.image_count, image_refs=excluded.image_refs,
			images_complete=excluded.images_complete, color=excluded.color,
			source=excluded.source, fetched_at=excluded.fetched_at`,
		n.ID, n.FolderID, n.Title, n.Snippet, n.Content, n.Plain, n.CreatedAt, n.ModifiedAt,
		boolInt(n.Private), boolInt(n.Decrypted), n.ImageCount,
		joinRefs(n.ImageRefs), boolInt(n.ImagesComplete), n.Color, n.Source, n.FetchedAt); err != nil {
		return fmt.Errorf("写入 notes 失败（id=%s, folder=%s）: %w", n.ID, n.FolderID, err)
	}
	for _, img := range imgs {
		if img.Status == "" {
			img.Status = ImageOK
		}
		if _, err := tx.Exec(`insert into images(note_id,file_id,name,ext,size,sha256,status)
			values(?,?,?,?,?,?,?)
			on conflict(note_id,file_id) do update set name=excluded.name, ext=excluded.ext,
			size=excluded.size, sha256=excluded.sha256, status=excluded.status`,
			img.NoteID, img.FileID, img.Name, img.Ext, img.Size, img.SHA256, img.Status); err != nil {
			return fmt.Errorf("写入 images 失败（note=%s, file=%s）: %w", img.NoteID, img.FileID, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("提交事务失败（id=%s）: %w", n.ID, err)
	}
	return nil
}

// TouchNote 只更新时间戳，避免把已抓到的正文覆盖成空。
func (d *DB) TouchNote(id string, modified int64) error {
	_, err := d.sql.Exec(`update notes set modified_at=?, fetched_at=? where id=?`, modified, time.Now().Unix(), id)
	return err
}

// Exists 只判断本地有没有这条记录（不看正文是否为空）。
func (d *DB) Exists(id string) bool {
	var n int
	err := d.sql.QueryRow(`select 1 from notes where id=? limit 1`, id).Scan(&n)
	return err == nil
}

// HasBody 判断正文是否已抓下来。只有元数据的记录会被下次同步重新抓一遍。
func (d *DB) HasBody(id string) bool {
	var n int
	err := d.sql.QueryRow(`select 1 from notes where id=? and content!='' limit 1`, id).Scan(&n)
	return err == nil
}

// NoteExists 保留旧语义：本地存在且正文非空。
func (d *DB) NoteExists(id string) bool { return d.HasBody(id) }

// NoteContent 只取正文，用于「正文没变但图片文件缺了」的补下载判断。
func (d *DB) NoteContent(id string) (string, error) {
	var c string
	err := d.sql.QueryRow(`select content from notes where id=?`, id).Scan(&c)
	return c, err
}

// FolderCounts 返回 folderId → 条数，供同步过程里增量更新左栏数字。
func (d *DB) FolderCounts() (map[string]int, error) {
	rows, err := d.sql.Query(`select folder_id, count(*) from notes group by folder_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var id string
		var n int
		if err := rows.Scan(&id, &n); err != nil {
			return nil, err
		}
		out[id] = n
	}
	return out, rows.Err()
}

// ModifyMap 返回 id → modify_at，用于增量比对。
func (d *DB) ModifyMap() (map[string]int64, error) {
	rows, err := d.sql.Query(`select id, modified_at from notes`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var id string
		var mt int64
		if err := rows.Scan(&id, &mt); err != nil {
			return nil, err
		}
		out[id] = mt
	}
	return out, rows.Err()
}

// Folders 返回用户文件夹 + 私密 + 未分类，并带上条数。
func (d *DB) Folders() ([]Folder, error) {
	rows, err := d.sql.Query(`select f.id, f.name, f.kind, f.sort,
		(select count(*) from notes n where n.folder_id=f.id) from folders f order by f.sort, f.name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Folder
	for rows.Next() {
		var f Folder
		if err := rows.Scan(&f.ID, &f.Name, &f.Kind, &f.Order, &f.Count); err != nil {
			return nil, err
		}
		f.System = f.Kind != "user"
		out = append(out, f)
	}
	return out, rows.Err()
}

// NoteFolder 返回一条笔记当前所在的文件夹。同步更新笔记时用它算计数差：
// 云端把笔记从 A 挪到 B，A 要减一、B 要加一。
func (d *DB) NoteFolder(id string) (string, error) {
	var fid string
	err := d.sql.QueryRow(`select folder_id from notes where id=?`, id).Scan(&fid)
	return fid, err
}

// NoteListLimit 是列表查询的硬上限。原来写死 5000，笔记多的账号会静默丢旧笔记。
const NoteListLimit = 20000

// NotesInFolder 列出某个文件夹（"all" 表示全部）下的笔记，query 为空时不过滤。
//
// sortBy 只接受 modified / created，order 只接受 desc / asc，其余一律回落默认值。
// 列名与方向都用白名单映射，不把前端字符串直接拼进 SQL。
// 返回的 truncated 表示命中条数超过 NoteListLimit，前端需要提示「仅展示前 N 条」。
func (d *DB) NotesInFolder(folderID, query, sortBy, order string) ([]NoteMeta, bool, error) {
	return d.NotesInFolderFiltered(folderID, query, sortBy, order, nil)
}

// NotesInFolderFiltered 在 NotesInFolder 的基础上屏蔽一批文件夹。
//
// 只在「全部笔记」或全局搜索时生效：点进某个具体文件夹时，
// 是否给数据由 App 层判断（加锁的文件夹整列都不返回），不必在这里再过滤一遍。
// 参数全部走占位符，不拼字符串。
func (d *DB) NotesInFolderFiltered(folderID, query, sortBy, order string, excludeFolders []string) ([]NoteMeta, bool, error) {
	col, dir := listSort(sortBy, order)

	var sb strings.Builder
	sb.WriteString(`select n.id,n.folder_id,coalesce(f.name,''),n.title,n.snippet,n.modified_at,n.created_at,
		n.private,n.decrypted,n.image_count,n.source from notes n left join folders f on f.id=n.folder_id where 1=1`)
	args := []any{}
	if folderID != "" && folderID != "all" {
		sb.WriteString(` and n.folder_id=?`)
		args = append(args, folderID)
	} else if len(excludeFolders) > 0 {
		sb.WriteString(` and n.folder_id not in (` + placeholders(len(excludeFolders)) + `)`)
		for _, id := range excludeFolders {
			args = append(args, id)
		}
	}
	if q := strings.TrimSpace(query); q != "" {
		sb.WriteString(` and (n.title like ? or n.plain like ? or n.content like ?)`)
		like := "%" + q + "%"
		args = append(args, like, like, like)
	}
	// 第二排序键用 id，方向跟主键一致，翻页/截断时顺序稳定
	// （同一条时间戳的笔记不会因为查询计划变化而跳来跳去）。
	sb.WriteString(` order by `)
	if sortBy == "created" {
		// 极少数笔记的 created_at 是 0（云端没给创建时间，导入库也可能缺）。
		// 升序时它会顶到最前面，看着像「1970 年的笔记」压着全部真实笔记，
		// 先按「有没有创建时间」分一层，缺时间的沉底。
		sb.WriteString(`(n.created_at <= 0) asc, `)
	}
	sb.WriteString(col + ` ` + dir + `, n.id ` + dir + ` limit ?`)
	args = append(args, NoteListLimit+1)

	rows, err := d.sql.Query(sb.String(), args...)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	out := []NoteMeta{}
	for rows.Next() {
		var m NoteMeta
		var priv, dec int
		if err := rows.Scan(&m.ID, &m.FolderID, &m.FolderName, &m.Title, &m.Snippet,
			&m.ModifiedAt, &m.CreatedAt, &priv, &dec, &m.ImageCount, &m.Source); err != nil {
			return nil, false, err
		}
		m.Private = priv == 1
		m.Decrypted = dec == 1
		// 旧版本入库的标题/摘要可能还带着 ☺ <fileId> 占位符或一串 [图片]，
		// 读出来时统一洗一遍，列表不该出现「[图片] [图片] [图片]」。
		m.Title = NormalizeTitle(m.Title)
		m.Snippet = CollapseImageTokens(CleanPlaceholder(m.Snippet))
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	truncated := len(out) > NoteListLimit
	if truncated {
		out = out[:NoteListLimit]
	}
	return out, truncated, nil
}

// listSort 把前端传来的排序参数映射成 SQL 列与方向。
func listSort(sortBy, order string) (col, dir string) {
	switch sortBy {
	case "created":
		col = "n.created_at"
	default:
		col = "n.modified_at"
	}
	if order == "asc" {
		dir = "asc"
	} else {
		dir = "desc"
	}
	return col, dir
}

// GetNote 取单条完整笔记。
func (d *DB) GetNote(id string) (Note, error) {
	var n Note
	var priv, dec, complete int
	var refs string
	err := d.sql.QueryRow(`select n.id,n.folder_id,coalesce(f.name,''),n.title,n.snippet,n.content,n.plain,
		n.created_at,n.modified_at,n.private,n.decrypted,n.image_count,n.image_refs,n.images_complete,
		n.color,n.source,n.fetched_at
		from notes n left join folders f on f.id=n.folder_id where n.id=?`, id).
		Scan(&n.ID, &n.FolderID, &n.FolderName, &n.Title, &n.Snippet, &n.Content, &n.Plain,
			&n.CreatedAt, &n.ModifiedAt, &priv, &dec, &n.ImageCount, &refs, &complete,
			&n.Color, &n.Source, &n.FetchedAt)
	if err != nil {
		return n, err
	}
	n.Private = priv == 1
	n.Decrypted = dec == 1
	n.ImageRefs = splitRefs(refs)
	n.ImagesComplete = complete == 1
	n.Title = NormalizeTitle(n.Title)
	n.Snippet = CollapseImageTokens(CleanPlaceholder(n.Snippet))
	return n, nil
}

// AllNotes 返回全部笔记（导出用）。
func (d *DB) AllNotes(folderIDs []string) ([]Note, error) {
	var sb strings.Builder
	sb.WriteString(`select n.id,n.folder_id,coalesce(f.name,''),n.title,n.snippet,n.content,n.plain,
		n.created_at,n.modified_at,n.private,n.decrypted,n.image_count,n.image_refs,n.images_complete,
		n.color,n.source,n.fetched_at
		from notes n left join folders f on f.id=n.folder_id`)
	args := []any{}
	if len(folderIDs) > 0 {
		sb.WriteString(` where n.folder_id in (` + placeholders(len(folderIDs)) + `)`)
		for _, id := range folderIDs {
			args = append(args, id)
		}
	}
	sb.WriteString(` order by coalesce(f.name,''), n.modified_at desc`)
	rows, err := d.sql.Query(sb.String(), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Note
	for rows.Next() {
		var n Note
		var priv, dec, complete int
		var refs string
		if err := rows.Scan(&n.ID, &n.FolderID, &n.FolderName, &n.Title, &n.Snippet, &n.Content, &n.Plain,
			&n.CreatedAt, &n.ModifiedAt, &priv, &dec, &n.ImageCount, &refs, &complete,
			&n.Color, &n.Source, &n.FetchedAt); err != nil {
			return nil, err
		}
		n.Private = priv == 1
		n.Decrypted = dec == 1
		n.ImageRefs = splitRefs(refs)
		n.ImagesComplete = complete == 1
		n.Title = NormalizeTitle(n.Title)
		out = append(out, n)
	}
	return out, rows.Err()
}

// UpsertImage 记录图片缓存。
func (d *DB) UpsertImage(img Image) error {
	if img.Status == "" {
		img.Status = ImageOK
	}
	_, err := d.sql.Exec(`insert into images(note_id,file_id,name,ext,size,sha256,status)
		values(?,?,?,?,?,?,?)
		on conflict(note_id,file_id) do update set name=excluded.name, ext=excluded.ext,
		size=excluded.size, sha256=excluded.sha256, status=excluded.status`,
		img.NoteID, img.FileID, img.Name, img.Ext, img.Size, img.SHA256, img.Status)
	return err
}

// ImagesFor 取某条笔记的图片。
func (d *DB) ImagesFor(noteID string) ([]Image, error) {
	rows, err := d.sql.Query(`select note_id,file_id,name,ext,size,sha256,status from images where note_id=? order by file_id`, noteID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Image
	for rows.Next() {
		var im Image
		if err := rows.Scan(&im.NoteID, &im.FileID, &im.Name, &im.Ext, &im.Size, &im.SHA256, &im.Status); err != nil {
			return nil, err
		}
		out = append(out, im)
	}
	return out, rows.Err()
}

// GoneImages 一次性取出全库「云端已失效」的图片，供补图判定用。
// 一张图在云端被删掉不该让笔记永远停在「未完成」，但也不能每轮都再去撞一次 404。
func (d *DB) GoneImages() (map[string]map[string]bool, error) {
	rows, err := d.sql.Query(`select note_id,file_id from images where status='gone'`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]map[string]bool{}
	for rows.Next() {
		var noteID, fileID string
		if err := rows.Scan(&noteID, &fileID); err != nil {
			return nil, err
		}
		if out[noteID] == nil {
			out[noteID] = map[string]bool{}
		}
		out[noteID][fileID] = true
	}
	return out, rows.Err()
}

// ImageNames 一次性取出全库「file_id → 本地文件名」的映射（只取已落地的）。
// 补图判定用它做第一顺位的精确匹配：文件名不一定是 fileId 派生的，
// 只能以数据库里记的为准。
func (d *DB) ImageNames() (map[string]map[string]string, error) {
	rows, err := d.sql.Query(`select note_id,file_id,name from images where status!='gone' and name!=''`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]map[string]string{}
	for rows.Next() {
		var noteID, fileID, name string
		if err := rows.Scan(&noteID, &fileID, &name); err != nil {
			return nil, err
		}
		if out[noteID] == nil {
			out[noteID] = map[string]string{}
		}
		out[noteID][fileID] = name
	}
	return out, rows.Err()
}

// ImageCandidate 是一条「库里登记过图片」的本地笔记，用来核对磁盘上到底齐不齐。
type ImageCandidate struct {
	ID         string
	FolderID   string
	ModifiedAt int64
	Refs       []string
	Complete   bool
	// DerivedRefs 表示 Refs 是从正文现推出来的（旧库没有 image_refs 列），
	// 调用方补完图后应该把它写回库里，省掉以后的正文解析。
	DerivedRefs bool
}

// ImageCandidates 返回所有可能含图片的本地笔记。
// 1.13.4 及更早的库没有 image_refs 列，那些行用正文现推一次（只在缺列时读 content）。
func (d *DB) ImageCandidates() ([]ImageCandidate, error) {
	rows, err := d.sql.Query(`select id, folder_id, modified_at, image_refs, images_complete,
		case when image_refs='' then content else '' end from notes`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ImageCandidate
	for rows.Next() {
		var c ImageCandidate
		var refs string
		var complete int
		var content string
		if err := rows.Scan(&c.ID, &c.FolderID, &c.ModifiedAt, &refs, &complete, &content); err != nil {
			return nil, err
		}
		c.Complete = complete == 1
		c.Refs = splitRefs(refs)
		if len(c.Refs) == 0 && content != "" {
			c.Refs = imageRefs(content)
			c.DerivedRefs = len(c.Refs) > 0
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// SetImagesComplete 单独翻一条笔记的图片完成位（补图成功后调用）。
func (d *DB) SetImagesComplete(id string, complete bool) error {
	_, err := d.sql.Exec(`update notes set images_complete=? where id=?`, boolInt(complete), id)
	return err
}

// SetImageRefs 把从正文推出来的图片清单写回库，下次判定就不用再解析正文。
func (d *DB) SetImageRefs(id string, refs []string) error {
	_, err := d.sql.Exec(`update notes set image_refs=?, image_count=? where id=?`,
		joinRefs(refs), len(refs), id)
	return err
}

// Stats 是启动时给前端的总览。
type Stats struct {
	Notes     int   `json:"notes"`
	Private   int   `json:"private"`
	Folders   int   `json:"folders"`
	Images    int   `json:"images"`
	LastSync  int64 `json:"lastSync"`
	DBBytes   int64 `json:"dbBytes"`
	LocalOnly int   `json:"localOnly"`
	// Incomplete 是「正文在、图片还没齐」的笔记数。每次同步会优先啃它们。
	Incomplete int `json:"incomplete"`
}

func (d *DB) Stats() Stats {
	var s Stats
	_ = d.sql.QueryRow(`select count(*), coalesce(sum(private),0),
		coalesce(sum(case when source!='cloud' then 1 else 0 end),0) from notes`).
		Scan(&s.Notes, &s.Private, &s.LocalOnly)
	// 图片数以 images 表里「真的落地」的记录为准：正文里的 image_count 只是引用数，
	// 下载失败时那个数会虚高，左下角「图片缓存」应该反映磁盘上到底有多少张。
	_ = d.sql.QueryRow(`select count(*) from images where name!='' and status!='gone'`).Scan(&s.Images)
	_ = d.sql.QueryRow(`select count(*) from folders where kind='user'`).Scan(&s.Folders)
	_ = d.sql.QueryRow(`select count(*) from notes where images_complete=0 and image_refs!=''`).Scan(&s.Incomplete)
	if v, err := d.GetMeta("last_sync_at"); err == nil {
		fmt.Sscan(v, &s.LastSync)
	}
	return s
}

func (d *DB) SetMeta(k, v string) error {
	_, err := d.sql.Exec(`insert into meta(k,v) values(?,?) on conflict(k) do update set v=excluded.v`, k, v)
	return err
}

func (d *DB) GetMeta(k string) (string, error) {
	var v string
	err := d.sql.QueryRow(`select v from meta where k=?`, k).Scan(&v)
	return v, err
}

// DeleteNotesNotIn 清理云端已删除的笔记（只清 cloud 来源，保留本地导入）。
func (d *DB) DeleteNotesNotIn(ids map[string]bool) (int, error) {
	rows, err := d.sql.Query(`select id from notes where source='cloud'`)
	if err != nil {
		return 0, err
	}
	var doomed []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, err
		}
		if !ids[id] {
			doomed = append(doomed, id)
		}
	}
	rows.Close()
	for _, id := range doomed {
		if _, err := d.sql.Exec(`delete from notes where id=?`, id); err != nil {
			return 0, err
		}
		if _, err := d.sql.Exec(`delete from images where note_id=?`, id); err != nil {
			return 0, err
		}
	}
	return len(doomed), nil
}

// ClearFolder 在重新导入本地库前清掉同源数据。
func (d *DB) ClearSource(source string) error {
	_, err := d.sql.Exec(`delete from notes where source=?`, source)
	if err != nil {
		return err
	}
	_, err = d.sql.Exec(`delete from folders where kind='user' and id not in (select distinct folder_id from notes)`)
	return err
}

func placeholders(n int) string {
	if n <= 0 {
		return ""
	}
	return strings.TrimSuffix(strings.Repeat("?,", n), ",")
}

// joinRefs / splitRefs 用换行分隔图片 fileId：fileId 本身不含空白与换行，
// 比 JSON 省事，也不用为了一列数组去引入序列化开销。
func joinRefs(refs []string) string {
	if len(refs) == 0 {
		return ""
	}
	return strings.Join(refs, "\n")
}

func splitRefs(s string) []string {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	var out []string
	for _, line := range strings.Split(s, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			out = append(out, line)
		}
	}
	return out
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
