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
	Color      string `json:"color"`
	Source     string `json:"source"` // cloud | localdb | adb
	FetchedAt  int64  `json:"fetchedAt"`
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

// Image 是图片缓存记录。
type Image struct {
	NoteID string `json:"noteId"`
	FileID string `json:"fileId"`
	Name   string `json:"name"`
	Ext    string `json:"ext"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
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
  color       text not null default '',
  source      text not null default 'cloud',
  fetched_at  integer not null default 0
);
create index if not exists idx_notes_folder on notes(folder_id);
create index if not exists idx_notes_modified on notes(modified_at desc);
create table if not exists images(
  note_id text not null,
  file_id text not null,
  name    text not null,
  ext     text not null default '.jpg',
  size    integer not null default 0,
  sha256  text not null default '',
  primary key(note_id, file_id)
);
create table if not exists meta(k text primary key, v text not null default '');
`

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

	if _, err := tx.Exec(`insert into notes(
		id,folder_id,title,snippet,content,plain,created_at,modified_at,private,decrypted,image_count,color,source,fetched_at)
		values(?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		on conflict(id) do update set
			folder_id=excluded.folder_id, title=excluded.title, snippet=excluded.snippet,
			content=excluded.content, plain=excluded.plain, created_at=excluded.created_at,
			modified_at=excluded.modified_at, private=excluded.private, decrypted=excluded.decrypted,
			image_count=excluded.image_count, color=excluded.color, source=excluded.source,
			fetched_at=excluded.fetched_at`,
		n.ID, n.FolderID, n.Title, n.Snippet, n.Content, n.Plain, n.CreatedAt, n.ModifiedAt,
		boolInt(n.Private), boolInt(n.Decrypted), n.ImageCount, n.Color, n.Source, n.FetchedAt); err != nil {
		return fmt.Errorf("写入 notes 失败（id=%s, folder=%s）: %w", n.ID, n.FolderID, err)
	}
	for _, img := range imgs {
		if _, err := tx.Exec(`insert into images(note_id,file_id,name,ext,size,sha256) values(?,?,?,?,?,?)
			on conflict(note_id,file_id) do update set name=excluded.name, ext=excluded.ext,
			size=excluded.size, sha256=excluded.sha256`,
			img.NoteID, img.FileID, img.Name, img.Ext, img.Size, img.SHA256); err != nil {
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

// NotesInFolder 列出某个文件夹（"all" 表示全部）下的笔记，query 为空时不过滤。
func (d *DB) NotesInFolder(folderID, query string) ([]NoteMeta, error) {
	var sb strings.Builder
	sb.WriteString(`select n.id,n.folder_id,coalesce(f.name,''),n.title,n.snippet,n.modified_at,n.created_at,
		n.private,n.decrypted,n.image_count,n.source from notes n left join folders f on f.id=n.folder_id where 1=1`)
	args := []any{}
	if folderID != "" && folderID != "all" {
		sb.WriteString(` and n.folder_id=?`)
		args = append(args, folderID)
	}
	if q := strings.TrimSpace(query); q != "" {
		sb.WriteString(` and (n.title like ? or n.plain like ? or n.content like ?)`)
		like := "%" + q + "%"
		args = append(args, like, like, like)
	}
	sb.WriteString(` order by n.modified_at desc, n.id desc limit 5000`)
	rows, err := d.sql.Query(sb.String(), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []NoteMeta{}
	for rows.Next() {
		var m NoteMeta
		var priv, dec int
		if err := rows.Scan(&m.ID, &m.FolderID, &m.FolderName, &m.Title, &m.Snippet,
			&m.ModifiedAt, &m.CreatedAt, &priv, &dec, &m.ImageCount, &m.Source); err != nil {
			return nil, err
		}
		m.Private = priv == 1
		m.Decrypted = dec == 1
		out = append(out, m)
	}
	return out, rows.Err()
}

// GetNote 取单条完整笔记。
func (d *DB) GetNote(id string) (Note, error) {
	var n Note
	var priv, dec int
	err := d.sql.QueryRow(`select n.id,n.folder_id,coalesce(f.name,''),n.title,n.snippet,n.content,n.plain,
		n.created_at,n.modified_at,n.private,n.decrypted,n.image_count,n.color,n.source,n.fetched_at
		from notes n left join folders f on f.id=n.folder_id where n.id=?`, id).
		Scan(&n.ID, &n.FolderID, &n.FolderName, &n.Title, &n.Snippet, &n.Content, &n.Plain,
			&n.CreatedAt, &n.ModifiedAt, &priv, &dec, &n.ImageCount, &n.Color, &n.Source, &n.FetchedAt)
	if err != nil {
		return n, err
	}
	n.Private = priv == 1
	n.Decrypted = dec == 1
	return n, nil
}

// AllNotes 返回全部笔记（导出用）。
func (d *DB) AllNotes(folderIDs []string) ([]Note, error) {
	var sb strings.Builder
	sb.WriteString(`select n.id,n.folder_id,coalesce(f.name,''),n.title,n.snippet,n.content,n.plain,
		n.created_at,n.modified_at,n.private,n.decrypted,n.image_count,n.color,n.source,n.fetched_at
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
		var priv, dec int
		if err := rows.Scan(&n.ID, &n.FolderID, &n.FolderName, &n.Title, &n.Snippet, &n.Content, &n.Plain,
			&n.CreatedAt, &n.ModifiedAt, &priv, &dec, &n.ImageCount, &n.Color, &n.Source, &n.FetchedAt); err != nil {
			return nil, err
		}
		n.Private = priv == 1
		n.Decrypted = dec == 1
		out = append(out, n)
	}
	return out, rows.Err()
}

// UpsertImage 记录图片缓存。
func (d *DB) UpsertImage(img Image) error {
	_, err := d.sql.Exec(`insert into images(note_id,file_id,name,ext,size,sha256) values(?,?,?,?,?,?)
		on conflict(note_id,file_id) do update set name=excluded.name, ext=excluded.ext,
		size=excluded.size, sha256=excluded.sha256`,
		img.NoteID, img.FileID, img.Name, img.Ext, img.Size, img.SHA256)
	return err
}

// ImagesFor 取某条笔记的图片。
func (d *DB) ImagesFor(noteID string) ([]Image, error) {
	rows, err := d.sql.Query(`select note_id,file_id,name,ext,size,sha256 from images where note_id=? order by file_id`, noteID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Image
	for rows.Next() {
		var im Image
		if err := rows.Scan(&im.NoteID, &im.FileID, &im.Name, &im.Ext, &im.Size, &im.SHA256); err != nil {
			return nil, err
		}
		out = append(out, im)
	}
	return out, rows.Err()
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
}

func (d *DB) Stats() Stats {
	var s Stats
	_ = d.sql.QueryRow(`select count(*), coalesce(sum(private),0), coalesce(sum(image_count),0),
		coalesce(sum(case when source!='cloud' then 1 else 0 end),0) from notes`).
		Scan(&s.Notes, &s.Private, &s.Images, &s.LocalOnly)
	_ = d.sql.QueryRow(`select count(*) from folders where kind='user'`).Scan(&s.Folders)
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

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
