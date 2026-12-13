package minote

import (
	"strings"
	"testing"
)

func TestHasRealTitle(t *testing.T) {
	cases := []struct {
		title, body string
		want        bool
	}{
		{"周报", "本周完成三件事", true},
		{"本周完成三件事", "本周完成三件事，另外…", false}, // 标题只是正文预览
		{"", "正文", false},
		{"无标题", "正文", false},
		{"真实标题", "", true},
		{"记 录: 2026 计划", "别的内容", true},
	}
	for _, c := range cases {
		if got := HasRealTitle(c.title, c.body); got != c.want {
			t.Errorf("HasRealTitle(%q,%q)=%v want %v", c.title, c.body, got, c.want)
		}
	}
}

func TestHeadingStyles(t *testing.T) {
	cases := map[string]string{
		"placeholder": "## <span style=\"color:#9aa3af;font-weight:400\">无标题</span>\n\n",
		"blank":       "##\n\n",
		"plain":       "## 无标题\n\n",
		"none":        "",
	}
	for style, want := range cases {
		if got := Heading("", false, style, "正文"); got != want {
			t.Errorf("style %s got %q want %q", style, got, want)
		}
	}
	if got := Heading("标题", true, "none", "标题"); got != "" {
		t.Errorf("none 样式不应输出标题，got %q", got)
	}
	if got := Heading("标题", true, "placeholder", "标题在正文里出现"); got != "## 标题\n\n" {
		t.Errorf("真实标题应输出二级标题，got %q", got)
	}
}

func TestBodyToMarkdownXML(t *testing.T) {
	body := `<text indent="1">第一行</text>
<text indent="2">缩进行</text>
<center>居中</center>
<text indent="1"><b>加粗</b>与<input type="checkbox" level="2"/>任务</text>
<hr>
<img fileid="abc"/>`
	md := BodyToMarkdown(body, RenderOptions{Images: func(ref string) (string, bool) {
		return "images/" + ref + ".jpg", true
	}})
	for _, want := range []string{"第一行", "缩进行", "居中", "**加粗**", "☑", "---", "![](images/abc.jpg)"} {
		if !strings.Contains(md, want) {
			t.Errorf("Markdown 缺少 %q：\n%s", want, md)
		}
	}
}

func TestBodyToMarkdownPlain(t *testing.T) {
	body := "第一段\n☺ " + strings.Repeat("a", 40) + "\n第二段"
	md := BodyToMarkdown(body, RenderOptions{Images: func(ref string) (string, bool) {
		return "x_" + ref + ".jpg", true
	}})
	if !strings.Contains(md, "第一段") || !strings.Contains(md, "![](x_") {
		t.Errorf("旧格式图片行未转换：\n%s", md)
	}
}

func TestBodyToHTML(t *testing.T) {
	body := `<text indent="1">正文 &lt;不是标签&gt;</text><img fileid="f1"/><input level="2"/>`
	h := BodyToHTML(body, RenderOptions{Images: func(k string) (string, bool) { return "f1.jpg", true }})
	if !strings.Contains(h, "&lt;不是标签&gt;") {
		t.Errorf("HTML 未转义：%s", h)
	}
	if !strings.Contains(h, `/api/images/f1.jpg`) {
		t.Errorf("图片路径未指向本地缓存：%s", h)
	}
	if !strings.Contains(h, "☑") {
		t.Errorf("复选框未还原：%s", h)
	}
}

func TestPlainTextStripsTags(t *testing.T) {
	body := `<text indent="1">今天 开会</text><img fileid="abc"/><input type="checkbox"/>`
	got := PlainText(body)
	if strings.Contains(got, "<") || strings.Contains(got, "abc") {
		t.Errorf("PlainText 未清干净: %q", got)
	}
	if !strings.Contains(got, "今天 开会") {
		t.Errorf("PlainText 丢了正文: %q", got)
	}
}

func TestStripBidi(t *testing.T) {
	in := "abc\u202e123\u202c尾"
	got := StripBidi(in)
	if strings.ContainsAny(got, "\u202e\u202c") {
		t.Errorf("控制符未清: %q", got)
	}
	if !strings.Contains(got, "321") {
		t.Errorf("RLO 片段未还原: %q", got)
	}
}
