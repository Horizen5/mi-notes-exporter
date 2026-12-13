package main

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"minotesoffline/internal/config"
	"minotesoffline/internal/minote"
	"minotesoffline/internal/pathx"
)

// runSelfTest 是无窗口自检：不建窗口、不写桌面，只在控制台输出结果。
// 用法：MiNotesOffline_v1.13.2.exe --selftest
func runSelfTest() {
	pass, fail := 0, 0
	check := func(name string, err error) {
		if err != nil {
			fail++
			fmt.Printf("FAIL  %-34s %v\n", name, err)
			return
		}
		pass++
		fmt.Printf("ok    %s\n", name)
	}

	// 1. 数据目录
	layout := pathx.CurrentOrFallback()
	check("数据目录可创建", layout.Ensure())
	defer os.RemoveAll(filepath.Join(layout.Root, "selftest_tmp"))

	// 2. 凭据 AES-GCM
	sample := config.Session{UserID: "1234567890", ServiceToken: "tok", CUserID: "cuid"}
	check("凭据加密往返", func() error {
		enc, err := config.Seal([]byte(sample.UserID))
		if err != nil {
			return err
		}
		if strings.Contains(enc, sample.UserID) {
			return fmt.Errorf("密文里出现了明文")
		}
		dec, err := config.Open(enc)
		if err != nil {
			return err
		}
		if string(dec) != sample.UserID {
			return fmt.Errorf("解密结果不一致: %s", dec)
		}
		return nil
	}())

	// 3. 本地库
	tmp := filepath.Join(layout.Root, "selftest_tmp")
	_ = os.MkdirAll(tmp, 0o755)
	db, err := minote.OpenDB(filepath.Join(tmp, "notes.db"))
	check("本地库打开", err)
	if db != nil {
		defer db.Close()
		check("写入文件夹", db.UpsertFolder(minote.Folder{ID: "100", Name: "工作", Kind: "user"}))
		check("写入笔记", db.UpsertNote(minote.Note{
			ID: "9001", FolderID: "100", Title: "周报",
			Content: `<text indent="1">本周完成三件事</text>`, Plain: "本周完成三件事",
			ModifiedAt: 1765000000000, Source: "cloud",
		}))
		check("日期精度", func() error {
			got, err := db.GetNote("9001")
			if err != nil {
				return err
			}
			if got.ModifiedAt != 1765000000000 {
				return fmt.Errorf("modifyDate 被截断: %d", got.ModifiedAt)
			}
			return nil
		}())
		check("全文检索", func() error {
			list, _, err := db.NotesInFolder("100", "三件事", "modified", "desc")
			if err != nil {
				return err
			}
			if len(list) != 1 {
				return fmt.Errorf("命中 %d 条", len(list))
			}
			return nil
		}())
	}

	// 4. 私密笔记解密：用固定密钥与 IV 造一条密文，解回来必须逐字节一致
	check("私密笔记 AES-256-CBC", func() error {
		key := bytes.Repeat([]byte{0x2a}, 32)
		plain := "测试私密笔记 <text indent=\"1\">正文</text>"
		blob, err := encryptCBC([]byte(plain), key)
		if err != nil {
			return err
		}
		got, err := minote.DecryptPrivate(blob, key)
		if err != nil {
			return err
		}
		if got != plain {
			return fmt.Errorf("解出内容不一致")
		}
		return nil
	}())

	// 5. 四档标题
	check("四档标题样式", func() error {
		cases := map[string]string{
			"none":        "",
			"blank":       "##\n\n",
			"plain":       "## 无标题\n\n",
			"placeholder": `## <span style="color:#9aa3af;font-weight:400">无标题</span>` + "\n\n",
		}
		for style, want := range cases {
			got := minote.Heading("", false, style, "正文")
			if got != want {
				return fmt.Errorf("%s: %q != %q", style, got, want)
			}
		}
		got := minote.Heading("真实标题", true, "placeholder", "")
		if got != "## 真实标题\n\n" {
			return fmt.Errorf("真实标题应输出二级标题，得到 %q", got)
		}
		preview := minote.Heading("正文开头", false, "placeholder", "正文开头还有别的内容")
		if !strings.Contains(preview, "无标题") {
			return fmt.Errorf("预览式标题不应重复成标题行，得到 %q", preview)
		}
		return nil
	}())

	// 6. 渲染
	check("XML 转 Markdown", func() error {
		body := `<text indent="1">第一行</text><text indent="2">缩进行</text><img fileid="abc"/>`
		md := minote.BodyToMarkdown(body, minote.RenderOptions{Images: func(k string) (string, bool) {
			return "images/" + k + ".jpg", k == "abc"
		}})
		if !strings.Contains(md, "缩进行") || !strings.Contains(md, "images/abc.jpg") {
			return fmt.Errorf("渲染结果缺少内容: %s", md)
		}
		html := minote.BodyToHTML(body, minote.RenderOptions{})
		if !strings.Contains(html, "<p") || !strings.Contains(html, "img") {
			return fmt.Errorf("HTML 渲染异常")
		}
		return nil
	}())

	// 7. 三种导出
	check("导出（合并 / 逐条 / ZIP）", func() error {
		if db == nil {
			return fmt.Errorf("库未打开")
		}
		eng := &minote.Engine{DB: db, ImagesDir: filepath.Join(tmp, "images")}
		_ = os.MkdirAll(eng.ImagesDir, 0o755)
		out := filepath.Join(tmp, "out")
		for _, mode := range []string{minote.ModeMerge, minote.ModeSingle, minote.ModeZip} {
			dir := filepath.Join(out, mode)
			res, err := eng.Export(context.Background(), minote.ExportOptions{
				Dir: dir, Mode: mode, IncludeImages: true, TitleStyle: "placeholder",
			})
			if err != nil {
				return fmt.Errorf("%s: %w", mode, err)
			}
			if res.Notes == 0 {
				return fmt.Errorf("%s: 没导出任何笔记", mode)
			}
			if mode == minote.ModeZip {
				if _, err := os.Stat(res.Path); err != nil {
					return fmt.Errorf("zip 不在: %s", res.Path)
				}
			}
		}
		return nil
	}())

	// 8. 时间格式
	check("时间戳格式化", func() error {
		if got := minote.FormatTime(1765000000000); !strings.HasPrefix(got, "2025-") {
			return fmt.Errorf("格式异常: %s", got)
		}
		return nil
	}())

	fmt.Printf("\n%d passed, %d failed\n", pass, fail)
	if fail > 0 {
		os.Exit(1)
	}
}

// encryptCBC 仅自检用：按私密笔记的算法造一条密文。
func encryptCBC(plain, key []byte) (string, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	pad := aes.BlockSize - len(plain)%aes.BlockSize
	data := append(append([]byte{}, plain...), bytes.Repeat([]byte{byte(pad)}, pad)...)
	out := make([]byte, len(data))
	cipher.NewCBCEncrypter(block, minote.PrivateIV).CryptBlocks(out, data)
	return base64.StdEncoding.EncodeToString(out), nil
}
