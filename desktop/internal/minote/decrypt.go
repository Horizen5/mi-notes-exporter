package minote

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// 私密笔记解密参数（实测值，见 docs/原理-私密笔记加密.md）：
//
//	明文 = AES-256-CBC(key, IV).Decrypt(base64decode(data.content))
//	key  = files/miui_notes_secret_* 的 32 字节原文，不做任何派生
//	IV   = fc9710a048cd7a2e775396ee4280face，固定常量
//	note.plain_text 里存的是第二份密文，两处都要解
//
// 用户输入的隐私密码只决定手机界面能不能进这个文件夹，不参与运算。
var PrivateIV = mustHex("fc9710a048cd7a2e775396ee4280face")

const privateParentID = -4

func mustHex(s string) []byte {
	b, err := hex.DecodeString(s)
	if err != nil {
		panic(err)
	}
	return b
}

// FindSecretFile 在解包目录里找私密笔记密钥，取排序最后一个（_3 会比 _2 新）。
func FindSecretFile(dumpDir string) (string, error) {
	candidates := []string{
		filepath.Join(dumpDir, "files"),
		filepath.Join(dumpDir, "..", "files"),
		dumpDir,
	}
	for _, dir := range candidates {
		hits, _ := filepath.Glob(filepath.Join(dir, "miui_notes_secret_*"))
		if len(hits) > 0 {
			sort.Strings(hits)
			return hits[len(hits)-1], nil
		}
	}
	return "", errors.New("没找到 files/miui_notes_secret_*，这台设备可能没建过私密笔记")
}

// ReadSecretKey 读密钥文件；长度不是 16/32 时仍返回，由调用方决定是否继续。
func ReadSecretKey(path string) ([]byte, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if len(b) != 16 && len(b) != 32 {
		return b, fmt.Errorf("密钥文件是 %d 字节，不是 AES 的 16/32 字节", len(b))
	}
	return b, nil
}

// DecryptPrivate 解一条私密笔记正文；失败返回错误而不是原文，便于统计。
func DecryptPrivate(blob string, key []byte) (string, error) {
	s := strings.Join(strings.Fields(blob), "")
	if s == "" {
		return "", errors.New("密文为空")
	}
	if m := len(s) % 4; m != 0 {
		s += strings.Repeat("=", 4-m)
	}
	raw, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		return "", fmt.Errorf("base64 解码失败: %w", err)
	}
	if len(raw) == 0 || len(raw)%aes.BlockSize != 0 {
		return "", fmt.Errorf("密文长度 %d 不是 16 的整数倍", len(raw))
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	pt := make([]byte, len(raw))
	cipher.NewCBCDecrypter(block, PrivateIV).CryptBlocks(pt, raw)
	unpadded, err := pkcs7Unpad(pt)
	if err != nil {
		return "", err
	}
	if !isReadable(unpadded) {
		return "", errors.New("解出来不是可读文本，IV 或密钥可能变了")
	}
	return string(unpadded), nil
}

func pkcs7Unpad(b []byte) ([]byte, error) {
	if len(b) == 0 {
		return nil, errors.New("空明文")
	}
	pad := int(b[len(b)-1])
	if pad < 1 || pad > 16 || pad > len(b) {
		return nil, errors.New("PKCS7 填充不合法")
	}
	for _, c := range b[len(b)-pad:] {
		if int(c) != pad {
			return nil, errors.New("PKCS7 填充不合法")
		}
	}
	return b[:len(b)-pad], nil
}

// isReadable 粗判明文是否像 XML/文本，挡掉密钥不对时的乱码。
func isReadable(b []byte) bool {
	if len(b) == 0 {
		return false
	}
	ctrl := 0
	for _, c := range b {
		if c == 0 {
			return false
		}
		if c < 0x09 {
			ctrl++
		}
	}
	return ctrl*20 < len(b)
}

// GuessIV 从已知首块明文反推 IV：IV = D(C1) ^ P1。
// 只有首块恰好是 <text indent="1" 的新格式笔记才推得准，取出现次数最多的值。
func GuessIV(key []byte, blobs []string) (string, int) {
	first := []byte(`<text indent="1"`)
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", 0
	}
	counts := map[string]int{}
	for _, blob := range blobs {
		s := strings.Join(strings.Fields(blob), "")
		if m := len(s) % 4; m != 0 {
			s += strings.Repeat("=", 4-m)
		}
		raw, err := base64.StdEncoding.DecodeString(s)
		if err != nil || len(raw) < 16 {
			continue
		}
		d := make([]byte, 16)
		block.Decrypt(d, raw[:16])
		iv := make([]byte, 16)
		for i := range iv {
			iv[i] = d[i] ^ first[i]
		}
		counts[hex.EncodeToString(iv)]++
	}
	best, bestN := "", 0
	for k, v := range counts {
		if v > bestN {
			best, bestN = k, v
		}
	}
	return best, bestN
}

// ImportResult 汇总一次本地库导入。
type ImportResult struct {
	Notes      int    `json:"notes"`
	Private    int    `json:"private"`
	Decrypted  int    `json:"decrypted"`
	Failed     int    `json:"failed"`
	Folders    int    `json:"folders"`
	Images     int    `json:"images"`
	Source     string `json:"source"`
	SecretUsed bool   `json:"secretUsed"`
	Message    string `json:"message"`
}

// ImportLocalDB 把 Android 的 note.db 读进本地索引库。
// dumpDir 需要包含 databases/note.db（或 dbPath 直接指向 note.db）与 files/attachment。
func (e *Engine) ImportLocalDB(ctx context.Context, dbPath, dumpDir, source string) (ImportResult, error) {
	res := ImportResult{Source: source}
	if _, err := os.Stat(dbPath); err != nil {
		return res, fmt.Errorf("找不到 note.db：%s", dbPath)
	}

	var key []byte
	keyFile := ""
	if dumpDir != "" {
		if f, err := FindSecretFile(dumpDir); err == nil {
			keyFile = f
			if k, err := ReadSecretKey(f); err == nil {
				key = k
				res.SecretUsed = true
			} else if len(k) > 0 {
				key = k // 长度异常也先用着，解不出来会统计到失败
				res.SecretUsed = true
			}
		}
	}

	// 先连同 -wal / -shm 复制到临时目录再读：
	// 直接 immutable 打开会忽略 WAL，用户最近改的笔记就丢了。
	work, err := os.MkdirTemp("", "minotes-import-")
	if err != nil {
		return res, err
	}
	defer os.RemoveAll(work)
	localCopy := filepath.Join(work, "note.db")
	if err := copyFile(dbPath, localCopy); err != nil {
		return res, fmt.Errorf("复制 note.db 失败: %w", err)
	}
	for _, suf := range []string{"-wal", "-shm"} {
		if _, err := os.Stat(dbPath + suf); err == nil {
			// 源是用户的 note.db-wal / -shm，目标是临时目录里的副本。
			// 这里写反过一次：把临时目录的空文件盖回源文件，等于把 WAL 洗掉，
			// 手机上最近改的笔记全部丢。
			if err := copyFile(dbPath+suf, localCopy+suf); err != nil {
				return res, fmt.Errorf("复制 note.db%s 失败: %w", suf, err)
			}
		}
	}

	db, err := openReadOnly(localCopy)
	if err != nil {
		return res, err
	}
	defer db.Close()

	folderNames := map[int64]string{0: "未分类", -4: "私密笔记"}
	rows, err := db.Query(`select _id, subject from note where type=1 and subject is not null and subject!=''`)
	if err == nil {
		for rows.Next() {
			var id int64
			var subject string
			if rows.Scan(&id, &subject) == nil {
				folderNames[id] = strings.TrimSpace(subject)
			}
		}
		rows.Close()
	}

	for id, name := range folderNames {
		kind := "user"
		fid := fmt.Sprint(id)
		if id == 0 {
			kind = "uncategorized"
		} else if id == privateParentID {
			kind = "private"
		}
		_ = e.DB.UpsertFolder(Folder{ID: fid, Name: name, Kind: kind, Order: int(id)})
	}
	res.Folders = len(folderNames)

	bodies := map[int64]string{}
	if rows, err := db.Query(`select note_id, content from data where mime_type='vnd.android.cursor.item/text_note'`); err == nil {
		for rows.Next() {
			var id int64
			var content sql.NullString
			if rows.Scan(&id, &content) == nil {
				bodies[id] = content.String
			}
		}
		rows.Close()
	}
	imgMap := map[int64][]string{}
	if rows, err := db.Query(`select note_id, content from data where mime_type like 'image/%'`); err == nil {
		for rows.Next() {
			var id int64
			var sha sql.NullString
			if rows.Scan(&id, &sha) == nil {
				v := strings.TrimSpace(sha.String)
				if v != "" {
					imgMap[id] = append(imgMap[id], v)
				}
			}
		}
		rows.Close()
	}

	notes, err := db.Query(`select _id, parent_id, coalesce(title,''), coalesce(plain_text,''),
		coalesce(created_date,0), coalesce(modified_date,0), coalesce(note_content_type,0),
		coalesce(bg_color_id,'') from note where type=0 and parent_id!=-3 order by modified_date desc`)
	if err != nil {
		return res, fmt.Errorf("读取 note 表失败: %w", err)
	}
	defer notes.Close()

	attachDir := filepath.Join(dumpDir, "files", "attachment")
	for notes.Next() {
		if ctx.Err() != nil {
			return res, ctx.Err()
		}
		var id, parent, ctype int64
		var title, plain, color string
		var created, modified int64
		if err := notes.Scan(&id, &parent, &title, &plain, &created, &modified, &ctype, &color); err != nil {
			return res, err
		}
		body := bodies[id]
		isPrivate := parent == privateParentID
		if isPrivate && len(key) == 0 {
			// 没有密钥就只留元数据：把密文塞进正文会污染搜索与阅读器
			body = ""
			plain = ""
		}
		if isPrivate && len(key) > 0 {
			if body != "" {
				if text, err := DecryptPrivate(body, key); err == nil {
					body = text
					res.Decrypted++
				} else {
					res.Failed++
					// 解不开就保留密文，界面上会标「未解密」
					body = ""
				}
			}
			if plain != "" {
				if text, err := DecryptPrivate(plain, key); err == nil {
					plain = text
				}
			}
		}

		title = strings.TrimSpace(title)
		noteID := fmt.Sprint(id)
		plainText := PlainText(body)
		if plainText == "" && plain != "" {
			plainText = PlainText(plain)
		}
		n := Note{
			ID:         noteID,
			FolderID:   fmt.Sprint(parent),
			Title:      title,
			Snippet:    Snippet(plainText, body, 140),
			Content:    body,
			Plain:      plainText,
			CreatedAt:  created,
			ModifiedAt: modified,
			Private:    isPrivate,
			Decrypted:  isPrivate && body != "" && res.SecretUsed,
			ImageCount: len(imgMap[id]),
			Color:      color,
			Source:     source,
		}
		if isPrivate && body == "" {
			n.Decrypted = false
		}
		if err := e.DB.UpsertNote(n); err != nil {
			return res, err
		}
		res.Notes++
		if isPrivate {
			res.Private++
		}
		if attachDir != "" {
			if n, err := e.cacheLocalImages(noteID, imgMap[id], attachDir); err == nil {
				res.Images += n
			}
		}
	}

	res.Message = fmt.Sprintf("导入 %d 条（私密 %d 条，解开 %d 条），图片 %d 张",
		res.Notes, res.Private, res.Decrypted, res.Images)
	if res.Private > 0 && !res.SecretUsed {
		res.Message += "；未找到密钥文件，私密笔记正文保持密文"
	} else if res.Private > 0 && res.Failed > 0 {
		res.Message += fmt.Sprintf("；%d 条解密失败", res.Failed)
	}
	_ = keyFile
	return res, nil
}

// cacheLocalImages 把 files/attachment 里的原图复制进缓存，扩展名按文件头判断。
func (e *Engine) cacheLocalImages(noteID string, shas []string, attachDir string) (int, error) {
	if len(shas) == 0 {
		return 0, nil
	}
	count := 0
	for _, sha := range shas {
		if sha == "" {
			continue
		}
		src := filepath.Join(attachDir, sha)
		data, err := os.ReadFile(src)
		if err != nil {
			continue
		}
		sum := sha256.Sum256(data)
		hash := hex.EncodeToString(sum[:])
		ext := sniffExt(data)
		name := safeName(noteID) + "_" + hash[:12] + ext
		dst := filepath.Join(e.ImagesDir, name)
		if _, err := os.Stat(dst); err != nil {
			if err := os.MkdirAll(e.ImagesDir, 0o755); err != nil {
				return count, err
			}
			if err := os.WriteFile(dst, data, 0o644); err != nil {
				return count, err
			}
		}
		_ = e.DB.UpsertImage(Image{NoteID: noteID, FileID: sha, Name: name, Ext: ext, Size: int64(len(data)), SHA256: hash})
		count++
	}
	return count, nil
}

func sniffExt(data []byte) string {
	switch {
	case bytes.HasPrefix(data, []byte("\x89PNG\r\n\x1a\n")):
		return ".png"
	case bytes.HasPrefix(data, []byte{0xFF, 0xD8, 0xFF}):
		return ".jpg"
	case bytes.HasPrefix(data, []byte("GIF8")):
		return ".gif"
	case len(data) > 12 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WEBP":
		return ".webp"
	}
	return ".jpg"
}

func openReadOnly(path string) (*sql.DB, error) {
	dsn := "file:" + filepath.ToSlash(path) + "?mode=ro&_pragma=busy_timeout(3000)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	if err := db.Ping(); err != nil {
		db.Close()
		return nil, fmt.Errorf("打开 %s 失败: %w", filepath.Base(path), err)
	}
	return db, nil
}

// ---------- ADB ----------

// FindADB 依次在 PATH 与常见 SDK 位置找 adb。
func FindADB() string {
	if p, err := exec.LookPath("adb.exe"); err == nil {
		return p
	}
	if p, err := exec.LookPath("adb"); err == nil {
		return p
	}
	candidates := []string{
		filepath.Join(os.Getenv("LOCALAPPDATA"), "Android", "Sdk", "platform-tools", "adb.exe"),
		`D:\platform-tools\adb.exe`,
		`C:\platform-tools\adb.exe`,
		`D:\Tools\platform-tools\adb.exe`,
	}
	for _, c := range candidates {
		if _, err := os.Stat(c); err == nil {
			return c
		}
	}
	return ""
}

// Device 是 adb devices 里的一条。
type Device struct {
	Serial string `json:"serial"`
	State  string `json:"state"`
}

func ListDevices(ctx context.Context, adb string) ([]Device, error) {
	out, err := runCmd(ctx, adb, "devices")
	if err != nil {
		return nil, err
	}
	var devs []Device
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "List of devices") {
			continue
		}
		f := strings.Fields(line)
		if len(f) >= 2 {
			devs = append(devs, Device{Serial: f[0], State: f[1]})
		}
	}
	return devs, nil
}

// PullDump 通过 root 把 note.db、密钥与附件拉到本地临时目录，结构模拟解包目录。
func PullDump(ctx context.Context, adb, serial, workDir string) (string, error) {
	if adb == "" {
		return "", errors.New("没有找到 adb.exe，请把 platform-tools 加入 PATH")
	}
	pkg := "/data/data/com.miui.notes"
	dump := filepath.Join(workDir, "dump")
	for _, d := range []string{filepath.Join(dump, "databases"), filepath.Join(dump, "files")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return "", err
		}
	}
	prefix := []string{}
	if serial != "" {
		prefix = append(prefix, "-s", serial)
	}

	pull := func(remote, local string) error {
		args := append(append([]string{}, prefix...), "exec-out", "su", "-c", "cat "+remote)
		data, err := runCmdBytes(ctx, adb, args...)
		if err != nil {
			return fmt.Errorf("%s: %w", remote, err)
		}
		if len(data) == 0 {
			return fmt.Errorf("%s 读出 0 字节（手机是否已授权 root？）", remote)
		}
		return os.WriteFile(local, data, 0o644)
	}

	if err := pull(pkg+"/databases/note.db", filepath.Join(dump, "databases", "note.db")); err != nil {
		return "", err
	}
	// wal 里是最近改动，有就一起拿
	_ = pull(pkg+"/databases/note.db-wal", filepath.Join(dump, "databases", "note.db-wal"))

	// 密钥文件名带编号，先列目录再逐个取
	listArgs := append(append([]string{}, prefix...), "exec-out", "su", "-c", "ls "+pkg+"/files")
	listing, _ := runCmdBytes(ctx, adb, listArgs...)
	for _, name := range strings.Split(string(listing), "\n") {
		name = strings.TrimSpace(name)
		if strings.HasPrefix(name, "miui_notes_secret_") {
			_ = pull(pkg+"/files/"+name, filepath.Join(dump, "files", name))
		}
	}

	// 附件目录整体打 tar，逐张 cat 太慢
	tarArgs := append(append([]string{}, prefix...), "exec-out", "su", "-c",
		"tar -cf - -C "+pkg+" files/attachment")
	tarData, err := runCmdBytes(ctx, adb, tarArgs...)
	if err == nil && len(tarData) > 0 {
		attach := filepath.Join(dump, "files", "attachment")
		_ = os.MkdirAll(attach, 0o755)
		if err := extractTar(bytes.NewReader(tarData), attach); err != nil {
			return dump, fmt.Errorf("附件解包失败: %w", err)
		}
	}
	return dump, nil
}

var tarUnsafe = regexp.MustCompile(`(^|/)\.\.(/|$)`)

func extractTar(r io.Reader, dstRoot string) error {
	tr := tar.NewReader(r)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		name := strings.TrimPrefix(filepath.ToSlash(hdr.Name), "./")
		if tarUnsafe.MatchString(name) || strings.HasPrefix(name, "/") {
			continue
		}
		base := filepath.Base(name)
		if hdr.Typeflag != tar.TypeReg || base == "" {
			continue
		}
		target := filepath.Join(dstRoot, base)
		f, err := os.Create(target)
		if err != nil {
			continue
		}
		_, err = io.Copy(f, io.LimitReader(tr, 64<<20))
		f.Close()
		if err != nil {
			return err
		}
	}
}

func runCmd(ctx context.Context, name string, args ...string) (string, error) {
	b, err := runCmdBytes(ctx, name, args...)
	return string(b), err
}

func runCmdBytes(ctx context.Context, name string, args ...string) ([]byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	cctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(cctx, name, args...)
	var out, errb bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errb
	err := cmd.Run()
	if err != nil {
		msg := strings.TrimSpace(errb.String())
		if msg == "" {
			msg = err.Error()
		}
		return nil, errors.New(msg)
	}
	return out.Bytes(), nil
}
