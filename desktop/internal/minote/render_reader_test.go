package minote

import (
	"strings"
	"testing"
)

// 纯图片笔记（标题就是「[图片]」）在阅读器里也得看到原图，不能只剩空白。
func TestBodyToHTMLPureImageNote(t *testing.T) {
	body := "☺ 1155618816.AVRj-x7bQ<0/>< />"
	html := BodyToHTML(body, RenderOptions{Images: func(ref string) (string, bool) {
		if ref == "1155618816.AVRj-x7bQ" {
			return "1155618816AVRjx7bQ.jpg", true
		}
		return "", false
	}})
	if !strings.Contains(html, `/api/images/1155618816AVRjx7bQ.jpg`) {
		t.Fatalf("正文没指向本地图片：%s", html)
	}
	if !strings.Contains(html, "note-inline-img") {
		t.Errorf("缺 note-inline-img 类，前端自适应样式挂不上：%s", html)
	}
	if !strings.Contains(html, `draggable="false"`) {
		t.Errorf("阅读器图片应禁用拖拽：%s", html)
	}
}

// 图片没下下来时给一行明确的占位，别塞一个 404 的 <img> 让用户看碎图标。
func TestBodyToHTMLMissingImagePlaceholder(t *testing.T) {
	html := BodyToHTML(`<img fileid="abc"/>`, RenderOptions{})
	if !strings.Contains(html, "img-miss") {
		t.Fatalf("缺图应给占位提示：%s", html)
	}
	if strings.Contains(html, "<img") {
		t.Errorf("缺图时不应输出 <img>：%s", html)
	}
}

// 同一行既有文字又有占位符时，文字不能丢。
func TestBodyToHTMLInlineTextAroundImage(t *testing.T) {
	body := "图注前面 ☺ abcdefgh123 图注后面"
	html := BodyToHTML(body, RenderOptions{Images: func(ref string) (string, bool) {
		return "abcdefgh123.png", true
	}})
	for _, want := range []string{"图注前面", "图注后面", "/api/images/abcdefgh123.png"} {
		if !strings.Contains(html, want) {
			t.Errorf("缺少 %q：%s", want, html)
		}
	}
}

// NormalizeBody 现在也认新版带点号、连字符的 fileId（40 位 sha1 那套写法保留）。
func TestNormalizeBodyModernFileID(t *testing.T) {
	got := NormalizeBody("☺ 1155618816.AVRj-x7bQ<0/>< />")
	if !strings.Contains(got, `fileid="1155618816.AVRj-x7bQ"`) {
		t.Fatalf("新版 fileId 没转成 img 标签：%q", got)
	}
	sha := strings.Repeat("a", 40)
	if got := NormalizeBody("☺ " + sha); !strings.Contains(got, `fileid="`+sha+`"`) {
		t.Fatalf("旧的 40 位 sha1 也要认：%q", got)
	}
}
