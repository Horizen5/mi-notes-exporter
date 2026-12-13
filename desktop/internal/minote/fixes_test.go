package minote

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 同一行里的 <b>/<i>/<u> 必须留在 <p> 内部，闭合标签不能跑到段落前面。
func TestBodyToHTMLInlineTagsStayInParagraph(t *testing.T) {
	cases := []struct {
		body string
		want string
	}{
		{`<text>正常<b>加粗</b>后面</text>`, `<p>正常<b>加粗</b>后面</p>`},
		{`<text>前<i>斜体</i>后</text>`, `<p>前<i>斜体</i>后</p>`},
		{`<text><u>整段下划线</u></text>`, `<p><u>整段下划线</u></p>`},
	}
	for _, c := range cases {
		got := BodyToHTML(c.body, RenderOptions{})
		if got != c.want {
			t.Errorf("BodyToHTML(%q)\n  得到 %q\n  期望 %q", c.body, got, c.want)
		}
		if strings.HasPrefix(got, "</") {
			t.Errorf("闭合标签跑到段落前面了：%q", got)
		}
	}
}

// 第二栏排序必须按白名单映射列名，非法参数回落默认值，不把前端字符串拼进 SQL。
func TestNotesInFolderSort(t *testing.T) {
	db, err := OpenDB(filepath.Join(t.TempDir(), "notes.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	// 创建时间与修改时间刻意反向，才能区分排序字段
	for _, n := range []Note{
		{ID: "a", FolderID: "1", Title: "A", CreatedAt: 100, ModifiedAt: 300},
		{ID: "b", FolderID: "1", Title: "B", CreatedAt: 200, ModifiedAt: 200},
		{ID: "c", FolderID: "1", Title: "C", CreatedAt: 300, ModifiedAt: 100},
	} {
		if err := db.UpsertNote(n); err != nil {
			t.Fatal(err)
		}
	}

	ids := func(list []NoteMeta) string {
		var sb strings.Builder
		for _, m := range list {
			sb.WriteString(m.ID)
		}
		return sb.String()
	}

	cases := []struct {
		sortBy, order string
		want          string
	}{
		{"modified", "desc", "abc"},
		{"modified", "asc", "cba"},
		{"created", "desc", "cba"},
		{"created", "asc", "abc"},
		// 非法值一律回落默认：修改时间倒序
		{"id; drop table notes", "desc; --", "abc"},
		{"", "", "abc"},
	}
	for _, c := range cases {
		list, truncated, err := db.NotesInFolder("1", "", c.sortBy, c.order)
		if err != nil {
			t.Fatalf("sortBy=%q order=%q: %v", c.sortBy, c.order, err)
		}
		if truncated {
			t.Errorf("三条笔记不该触发截断")
		}
		if got := ids(list); got != c.want {
			t.Errorf("sortBy=%q order=%q 得到 %s，期望 %s", c.sortBy, c.order, got, c.want)
		}
	}
}

// 本地解密过的私密笔记，不能被云端回来的密文覆盖掉正文和 decrypted 位。
func TestUpsertKeepsDecryptedPrivateNote(t *testing.T) {
	db, err := OpenDB(filepath.Join(t.TempDir(), "notes.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	if err := db.UpsertNote(Note{
		ID: "p1", FolderID: "-4", Title: "私密", Private: true, Decrypted: true,
		Content: "已经解开的明文", Plain: "已经解开的明文", ModifiedAt: 100,
	}); err != nil {
		t.Fatal(err)
	}

	// 云端回来的仍是密文：必须保住本地明文
	cipherText := strings.Repeat("QUJD", 20) // 60 个 base64 字符，LooksEncrypted 会认
	if err := db.UpsertNoteTx(Note{
		ID: "p1", FolderID: "-4", Title: "私密", Private: true, Decrypted: false,
		Content: cipherText, Plain: "", ModifiedAt: 200,
	}, nil); err != nil {
		t.Fatal(err)
	}
	n, err := db.GetNote("p1")
	if err != nil {
		t.Fatal(err)
	}
	if n.Content != "已经解开的明文" || !n.Decrypted || !n.Private {
		t.Fatalf("密文把本地明文覆盖了：content=%q decrypted=%v private=%v",
			n.Content, n.Decrypted, n.Private)
	}
	if n.ModifiedAt != 200 {
		t.Fatalf("元数据应该更新，实际 modified=%d", n.ModifiedAt)
	}

	// 云端给的是真正的新明文：正常覆盖，不能一味护着旧内容
	if err := db.UpsertNoteTx(Note{
		ID: "p1", FolderID: "-4", Title: "私密", Private: true, Decrypted: false,
		Content: "云端更新后的明文", Plain: "云端更新后的明文", ModifiedAt: 300,
	}, nil); err != nil {
		t.Fatal(err)
	}
	n, _ = db.GetNote("p1")
	if n.Content != "云端更新后的明文" {
		t.Fatalf("云端明文更新被拦了：%q", n.Content)
	}
}

// 导入手机 note.db 时，-wal 里的最新改动必须在副本里生效。
// 复制方向写反过一次：WAL 被空副本盖掉，最近改的笔记全丢。
func TestImportLocalDBKeepsWAL(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "note.db")

	live, err := sql.Open("sqlite", "file:"+filepath.ToSlash(src))
	if err != nil {
		t.Fatal(err)
	}
	defer live.Close() // 关连接时 SQLite 会自己 checkpoint 并删掉 WAL，这是正常行为
	live.SetMaxOpenConns(1)
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := live.Exec(q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	exec(`pragma journal_mode=wal`)
	exec(`create table note(
		_id integer primary key, parent_id integer default 0, title text, plain_text text,
		type integer default 0, subject text, created_date integer default 0,
		modified_date integer default 0, note_content_type integer default 0,
		bg_color_id text default '')`)
	exec(`create table data(note_id integer, mime_type text, content text)`)

	// 第一条先 checkpoint 落进主库，保证副本即使没 WAL 也能打开
	exec(`insert into note(_id,title,plain_text,type,created_date,modified_date) values(1,'旧的','旧的',0,100,100)`)
	exec(`insert into data(note_id,mime_type,content) values(1,'vnd.android.cursor.item/text_note','<text>旧的</text>')`)
	exec(`pragma wal_checkpoint(truncate)`)

	// 第二条只写在 WAL 里
	exec(`insert into note(_id,title,plain_text,type,created_date,modified_date) values(2,'刚改的','刚改的',0,200,200)`)
	exec(`insert into data(note_id,mime_type,content) values(2,'vnd.android.cursor.item/text_note','<text>刚改的</text>')`)

	if fi, err := os.Stat(src + "-wal"); err != nil || fi.Size() == 0 {
		t.Fatalf("测试前置条件不成立：WAL 不存在或为空（%v）", err)
	}

	out, err := OpenDB(filepath.Join(dir, "out.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	imgDir := filepath.Join(dir, "images")
	os.MkdirAll(imgDir, 0o755)

	eng := &Engine{DB: out, ImagesDir: imgDir, Concurrency: 1}
	res, err := eng.ImportLocalDB(context.Background(), src, "", "test")
	if err != nil {
		t.Fatal(err)
	}
	if res.Notes != 2 {
		t.Fatalf("WAL 里的笔记丢了：只导入 %d 条，期望 2 条", res.Notes)
	}
	if n, err := out.GetNote("2"); err != nil || n.Title != "刚改的" {
		t.Fatalf("WAL 里的新笔记内容不对：%+v err=%v", n, err)
	}
	// 导入只读源库：连接还开着，WAL 必须原样在
	if _, err := os.Stat(src + "-wal"); err != nil {
		t.Fatalf("导入把源库的 WAL 弄没了：%v", err)
	}
}
