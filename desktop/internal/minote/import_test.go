package minote

import (
	"bytes"
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// buildDump 造一个与手机 /data/data/com.miui.notes 同构的解包目录。
func buildDump(t *testing.T, key []byte) (dbPath, dump string) {
	t.Helper()
	dump = t.TempDir()
	dbDir := filepath.Join(dump, "databases")
	filesDir := filepath.Join(dump, "files")
	attachDir := filepath.Join(filesDir, "attachment")
	for _, d := range []string{dbDir, filesDir, attachDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	dbPath = filepath.Join(dbDir, "note.db")

	raw, err := sql.Open("sqlite", "file:"+filepath.ToSlash(dbPath))
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	ddl := `
	create table note(_id integer primary key, parent_id integer, title text, subject text,
		plain_text text, created_date integer, modified_date integer, type integer,
		note_content_type integer, bg_color_id text);
	create table data(note_id integer, mime_type text, content text);`
	if _, err := raw.Exec(ddl); err != nil {
		t.Fatal(err)
	}
	// 用户文件夹（type=1 的行 subject 就是名字）
	raw.Exec(`insert into note(_id,subject,type) values(100,'工作',1)`)
	// 普通笔记
	raw.Exec(`insert into note(_id,parent_id,title,plain_text,created_date,modified_date,type,note_content_type)
		values(1,100,'周报','本周完成三件事',1764900000000,1765000000000,0,0)`)
	raw.Exec(`insert into data values(1,'vnd.android.cursor.item/text_note',?)`,
		`<text indent="1">本周完成三件事</text>`)
	// 私密笔记（parent_id=-4，正文与 plain_text 都是密文）
	secret := encryptPrivate(`<text indent="1">私密正文</text>`, key)
	raw.Exec(`insert into note(_id,parent_id,title,plain_text,created_date,modified_date,type,note_content_type)
		values(2,-4,'计划',?,1764900000000,1765000000000,0,0)`, secret)
	raw.Exec(`insert into data values(2,'vnd.android.cursor.item/text_note',?)`, secret)
	// 附件：40 位 sha1 文件名 + PNG 头
	sha := strings.Repeat("a", 40)
	png := append([]byte("\x89PNG\r\n\x1a\n"), bytes.Repeat([]byte{1}, 32)...)
	os.WriteFile(filepath.Join(attachDir, sha), png, 0o644)
	raw.Exec(`insert into data values(1,'image/png',?)`, sha)
	return dbPath, dump
}

func TestImportLocalDBWithPrivate(t *testing.T) {
	key := bytes.Repeat([]byte{0x33}, 32)
	dbPath, dump := buildDump(t, key)
	os.WriteFile(filepath.Join(dump, "files", "miui_notes_secret_2"), key, 0o644)

	work := t.TempDir()
	store, err := OpenDB(filepath.Join(work, "notes.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	eng := &Engine{DB: store, ImagesDir: filepath.Join(work, "images")}

	res, err := eng.ImportLocalDB(context.Background(), dbPath, dump, "localdb")
	if err != nil {
		t.Fatal(err)
	}
	if res.Notes != 2 || res.Private != 1 || res.Decrypted != 1 || res.Images != 1 {
		t.Fatalf("导入统计不对: %+v", res)
	}
	n, err := store.GetNote("2")
	if err != nil {
		t.Fatal(err)
	}
	if !n.Private || !n.Decrypted {
		t.Fatalf("私密标记不对: %+v", n)
	}
	if !strings.Contains(n.Content, "私密正文") {
		t.Fatalf("密文未解开: %q", n.Content)
	}
	if n.FolderName != "私密笔记" {
		t.Fatalf("文件夹名不对: %q", n.FolderName)
	}
	imgs, _ := store.ImagesFor("1")
	if len(imgs) != 1 {
		t.Fatalf("附件没缓存: %+v", imgs)
	}
	if _, err := os.Stat(filepath.Join(eng.ImagesDir, imgs[0].Name)); err != nil {
		t.Fatalf("图片文件不在: %v", err)
	}
	// 文件头是 PNG，扩展名应为 .png
	if imgs[0].Ext != ".png" {
		t.Fatalf("扩展名判断错: %s", imgs[0].Ext)
	}
}

func TestImportWithoutSecret(t *testing.T) {
	key := bytes.Repeat([]byte{0x44}, 32)
	dbPath, dump := buildDump(t, key) // 故意不写密钥文件
	work := t.TempDir()
	store, err := OpenDB(filepath.Join(work, "notes.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	eng := &Engine{DB: store, ImagesDir: filepath.Join(work, "images")}

	res, err := eng.ImportLocalDB(context.Background(), dbPath, dump, "localdb")
	if err != nil {
		t.Fatal(err)
	}
	if res.SecretUsed || res.Decrypted != 0 || res.Private != 1 {
		t.Fatalf("无密钥时统计不对: %+v", res)
	}
	if !strings.Contains(res.Message, "未找到密钥") {
		t.Errorf("提示应说明缺密钥: %s", res.Message)
	}
	n, _ := store.GetNote("2")
	if n.Decrypted || n.Content != "" {
		t.Fatalf("无密钥不应解出正文: %+v", n)
	}
}

func TestLooksEncrypted(t *testing.T) {
	if !LooksEncrypted(strings.Repeat("QUJDRA+/", 10)) {
		t.Fatal("base64 应判为密文")
	}
	if LooksEncrypted("这是普通中文正文，里面有标点。") {
		t.Fatal("中文不应判为密文")
	}
	if LooksEncrypted("<text>abc</text>") {
		t.Fatal("带标签不应判为密文")
	}
}
