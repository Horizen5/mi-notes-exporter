package minote

import (
	"html"
	"regexp"
	"strings"
)

// 正文解析：小米便签两代格式共用同一套渲染出口。
//
//	旧格式：纯文本行，图片单独一行「☺ <40位sha1>」
//	新格式：XML 行，<text indent="N">…</text> / <center> / <b> / <img fileid="sha1"/> / <input type="checkbox"/>
//
// 浏览器扩展只能读 DOM，这里直接解析原始标签，导出结果与扩展保持一致。

// 只认已知标签，避免正文里普通的「<」被吞掉。
var tagRe = regexp.MustCompile(`</?(?:text|center|right|background|size|mid-size|b|u|i|img|input|hr|new-format|0)\b[^>]*>|</>`)

var oldImgLineRe = regexp.MustCompile(`☺\s*([0-9a-f]{40})`)

var bidiRe = regexp.MustCompile("[\u200e\u200f\u061c\u202a-\u202e\u2066-\u2069\ufeff\u200b\u200c\u200d]")

// LooksEncrypted 粗判正文是不是私密笔记的整段密文（单行 base64，没有标签）。
func LooksEncrypted(body string) bool {
	s := strings.TrimSpace(body)
	if len(s) < 40 {
		return false
	}
	for _, r := range s {
		ok := (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') ||
			(r >= '0' && r <= '9') || r == '+' || r == '/' || r == '=' ||
			r == '\n' || r == '\r'
		if !ok {
			return false
		}
	}
	return true
}

var rloRunRe = regexp.MustCompile("\u202e([^\u202c]*)\u202c")

// StripBidi 清掉不可见控制符，并把被 RLO 倒序的片段还原。
func StripBidi(s string) string {
	if s == "" {
		return s
	}
	s = rloRunRe.ReplaceAllStringFunc(s, func(m string) string {
		inner := strings.TrimPrefix(m, "\u202e")
		inner = strings.TrimSuffix(inner, "\u202c")
		r := []rune(inner)
		for i, j := 0, len(r)-1; i < j; i, j = i+1, j-1 {
			r[i], r[j] = r[j], r[i]
		}
		return string(r)
	})
	return bidiRe.ReplaceAllString(s, "")
}

// NormalizeBody 把新旧写法统一成 XML 标签形式。
func NormalizeBody(body string) string {
	body = strings.ReplaceAll(body, "<0/></>", "")
	body = strings.ReplaceAll(body, "</>", "")
	body = StripBidi(body)
	return oldImgLineRe.ReplaceAllStringFunc(body, func(m string) string {
		sha := oldImgLineRe.FindStringSubmatch(m)[1]
		return `<img fileid="` + sha + `" />`
	})
}

// HasRealTitle 判断这条笔记是否真的写了标题。
// 列表里那一行「标题」在没写标题时其实是正文开头的预览，用「正文是否以它开头」区分。
func HasRealTitle(title, body string) bool {
	raw := strings.TrimSpace(title)
	if raw == "" || raw == "无标题" {
		return false
	}
	norm := func(s string) string {
		s = strings.Join(strings.Fields(s), "")
		var b strings.Builder
		for _, r := range s {
			if strings.ContainsRune(`*_`+"`"+`>#~-[]()（）【】「」《》"'.,，。！？!?：:；;…`, r) {
				continue
			}
			b.WriteRune(r)
		}
		return b.String()
	}
	t, text := norm(raw), norm(body)
	if t == "" {
		return false
	}
	if text == "" {
		return true
	}
	return !strings.HasPrefix(text, t)
}

// Heading 按四档样式输出标题行。
//
//	placeholder  浅灰「无标题」占位（默认，Obsidian / Typora 可渲染）
//	blank        空标题
//	plain        普通「无标题」
//	none         不输出标题行
func Heading(title string, real bool, style string, bodyForCheck string) string {
	if style == "" {
		style = "placeholder"
	}
	if style == "none" {
		return ""
	}
	if real || HasRealTitle(title, bodyForCheck) {
		return "## " + strings.TrimSpace(title) + "\n\n"
	}
	switch style {
	case "blank":
		return "##\n\n"
	case "plain":
		return "## 无标题\n\n"
	default:
		return "## <span style=\"color:#9aa3af;font-weight:400\">无标题</span>\n\n"
	}
}

// RenderOptions 控制正文渲染时图片如何落地。
type RenderOptions struct {
	// Images 把 fileid 或原始 URL 映射成本地缓存文件名；返回 false 时退回原引用。
	Images func(ref string) (name string, ok bool)
}

func (o RenderOptions) imageRef(ref string) string {
	if ref == "" {
		return ""
	}
	if o.Images != nil {
		if name, ok := o.Images(ref); ok && name != "" {
			return name
		}
	}
	return ref
}

var mdInline = map[string][2]string{
	"b":        {"**", "**"},
	"i":        {"*", "*"},
	"u":        {"<u>", "</u>"},
	"size":     {"", ""},
	"mid-size": {"", ""},
}

func mdEscape(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch r {
		case '\\', '`', '*', '_', '[', ']':
			b.WriteRune('\\')
			b.WriteRune(r)
		case '■':
			b.WriteString("☑")
		case '□':
			b.WriteString("☐")
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// BodyToMarkdown 把正文转成 Markdown（不含 frontmatter / 标题行）。
func BodyToMarkdown(body string, opt RenderOptions) string {
	if strings.TrimSpace(body) == "" {
		return ""
	}
	if !tagRe.MatchString(body) {
		return plainToMarkdown(body, opt)
	}
	body = NormalizeBody(body)
	var lines []string
	var buf strings.Builder
	indent := []string{}
	align := []string{}

	flush := func() {
		line := strings.TrimSpace(buf.String())
		buf.Reset()
		if line == "" {
			return
		}
		prefix := ""
		if len(indent) > 0 {
			if lv := atoiSafe(indent[len(indent)-1]); lv > 1 {
				prefix = strings.Repeat("  ", lv-1)
			}
		}
		if len(align) > 0 && align[len(align)-1] == "center" {
			line = "<div align=\"center\">\n\n" + line + "\n\n</div>"
		}
		if strings.HasPrefix(line, "☐") {
			line = "- [ ] " + strings.TrimSpace(strings.TrimPrefix(line, "☐"))
		} else if strings.HasPrefix(line, "☑") {
			line = "- [x] " + strings.TrimSpace(strings.TrimPrefix(line, "☑"))
		}
		lines = append(lines, prefix+line)
	}

	i, n := 0, len(body)
	for i < n {
		loc := tagRe.FindStringIndex(body[i:])
		var seg string
		if loc == nil {
			seg = body[i:]
			i = n
		} else {
			seg = body[i : i+loc[0]]
			i += loc[0]
		}
		for _, r := range seg {
			if r == '\n' {
				flush()
			} else {
				buf.WriteString(mdEscape(string(r)))
			}
		}
		if loc == nil {
			break
		}
		tag := body[i : i+loc[1]-loc[0]]
		i += loc[1] - loc[0]
		name, closing := tagName(tag)
		switch {
		case name == "img" && !closing:
			flush()
			ref := attrValue(tag, "fileid")
			if ref == "" {
				ref = attrValue(tag, "src")
			}
			if ref != "" {
				lines = append(lines, "![]("+opt.imageRef(ref)+")")
			}
		case name == "input" && !closing:
			lv := attrValue(tag, "level")
			done := lv != "" && lv != "0" && lv != "1"
			if done {
				buf.WriteString("☑")
			} else {
				buf.WriteString("☐")
			}
		case name == "hr":
			flush()
			lines = append(lines, "\n---\n")
		case name == "text":
			flush()
			if closing {
				if len(indent) > 0 {
					indent = indent[:len(indent)-1]
				}
			} else {
				indent = append(indent, attrValue(tag, "indent"))
			}
		case name == "center" || name == "right":
			flush()
			if closing {
				if len(align) > 0 {
					align = align[:len(align)-1]
				}
			} else {
				align = append(align, name)
			}
		case name == "background":
			if closing {
				flush()
			}
		}
		if pair, ok := mdInline[name]; ok && name != "size" && name != "mid-size" {
			if closing {
				buf.WriteString(pair[1])
			} else {
				buf.WriteString(pair[0])
			}
		}
	}
	flush()

	// 连续空行压成一个，行首尾空白去掉
	var out []string
	blank := 0
	for _, l := range lines {
		if strings.TrimSpace(l) == "" {
			blank++
			if blank > 1 {
				continue
			}
			out = append(out, "")
			continue
		}
		blank = 0
		out = append(out, l)
	}
	return strings.TrimSpace(strings.Join(out, "\n"))
}

var plainImgRe = regexp.MustCompile(`☺\s*([0-9a-f]{40})`)

func plainToMarkdown(body string, opt RenderOptions) string {
	var lines []string
	for _, raw := range strings.Split(body, "\n") {
		s := strings.TrimSpace(raw)
		if s == "" {
			lines = append(lines, "")
			continue
		}
		if strings.HasPrefix(s, "☺") {
			sha := strings.TrimSpace(strings.TrimPrefix(s, "☺"))
			if i := strings.IndexAny(sha, "< "); i > 0 {
				sha = sha[:i]
			}
			if sha != "" {
				lines = append(lines, "![]("+opt.imageRef(sha)+")")
				continue
			}
		}
		lines = append(lines, mdEscape(s))
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

func tagName(tag string) (string, bool) {
	closing := strings.HasPrefix(tag, "</")
	t := strings.TrimPrefix(strings.TrimPrefix(tag, "</"), "<")
	t = strings.TrimSuffix(t, ">")
	end := strings.IndexAny(t, " \t\r\n/>")
	if end >= 0 {
		t = t[:end]
	}
	return strings.ToLower(t), closing
}

func attrValue(tag, key string) string {
	re := regexp.MustCompile(`(?i)\b` + regexp.QuoteMeta(key) + `\s*=\s*"([^"]*)"`)
	if m := re.FindStringSubmatch(tag); len(m) > 1 {
		return m[1]
	}
	return ""
}

func atoiSafe(s string) int {
	n := 0
	for _, r := range s {
		if r < '0' || r > '9' {
			return 0
		}
		n = n*10 + int(r-'0')
	}
	return n
}

// BodyToHTML 给阅读器用：还原段落、缩进、对齐、图片、复选框。
func BodyToHTML(body string, opt RenderOptions) string {
	if strings.TrimSpace(body) == "" {
		return `<p class="empty">（正文为空）</p>`
	}
	body = NormalizeBody(body)
	if !tagRe.MatchString(body) {
		return plainToHTML(body, opt)
	}

	var out strings.Builder
	var buf strings.Builder
	indent := []string{}
	align := []string{}
	bg := []string{}

	flush := func() {
		text := buf.String()
		buf.Reset()
		if strings.TrimSpace(stripTags(text)) == "" && strings.TrimSpace(text) == "" {
			return
		}
		var styles []string
		if len(indent) > 0 {
			if lv := atoiSafe(indent[len(indent)-1]); lv > 1 {
				styles = append(styles, "margin-left:"+itoa(18*(lv-1))+"px")
			}
		}
		if len(align) > 0 {
			styles = append(styles, "text-align:"+align[len(align)-1])
		}
		if len(bg) > 0 && bg[len(bg)-1] != "" {
			styles = append(styles, "background:"+html.EscapeString(bg[len(bg)-1]))
		}
		if len(styles) > 0 {
			out.WriteString(`<p style="` + strings.Join(styles, ";") + `">` + text + "</p>")
		} else {
			out.WriteString("<p>" + text + "</p>")
		}
	}

	i, n := 0, len(body)
	for i < n {
		loc := tagRe.FindStringIndex(body[i:])
		var seg string
		if loc == nil {
			seg = body[i:]
			i = n
		} else {
			seg = body[i : i+loc[0]]
			i += loc[0]
		}
		// 文本段先整体还原实体，再逐字符转义：逐字符处理会把 &lt; 拆成 & + l + t
		seg = html.UnescapeString(seg)
		for _, r := range seg {
			if r == '\n' {
				flush()
			} else {
				buf.WriteString(htmlText(string(r)))
			}
		}
		if loc == nil {
			break
		}
		tag := body[i : i+loc[1]-loc[0]]
		i += loc[1] - loc[0]
		name, closing := tagName(tag)
		switch {
		case name == "img" && !closing:
			flush()
			ref := attrValue(tag, "fileid")
			if ref == "" {
				ref = attrValue(tag, "src")
			}
			if ref == "" {
				out.WriteString(`<p class="miss">[图片引用为空]</p>`)
			} else {
				src := "/img/" + opt.imageRef(ref)
				out.WriteString(`<img class="att" loading="lazy" src="` + html.EscapeString(src) + `" alt="">`)
			}
		case name == "input" && !closing:
			flush()
			lv := attrValue(tag, "level")
			done := lv != "" && lv != "0" && lv != "1"
			if done {
				out.WriteString(`<span class="cb on">☑</span>`)
			} else {
				out.WriteString(`<span class="cb">☐</span>`)
			}
		case name == "hr":
			flush()
			out.WriteString("<hr>")
		case name == "text":
			flush()
			if closing {
				if len(indent) > 0 {
					indent = indent[:len(indent)-1]
				}
			} else {
				indent = append(indent, attrValue(tag, "indent"))
			}
		case name == "center" || name == "right":
			flush()
			if closing {
				if len(align) > 0 {
					align = align[:len(align)-1]
				}
			} else {
				align = append(align, name)
			}
		case name == "background":
			flush()
			if closing {
				if len(bg) > 0 {
					bg = bg[:len(bg)-1]
				}
			} else {
				bg = append(bg, attrValue(tag, "color"))
			}
		}
		if pair, ok := mdInline[name]; ok {
			if name == "b" || name == "i" || name == "u" {
				if closing {
					out.WriteString(pair[1])
					buf.WriteString("")
				} else {
					buf.WriteString(pair[0])
				}
			}
		}
	}
	flush()
	return out.String()
}

func plainToHTML(body string, opt RenderOptions) string {
	var out strings.Builder
	for _, raw := range strings.Split(body, "\n") {
		s := strings.TrimSpace(raw)
		if s == "" {
			out.WriteString(`<p class="gap">&nbsp;</p>`)
			continue
		}
		s = html.UnescapeString(s)
		if strings.HasPrefix(s, "☺") {
			sha := strings.TrimSpace(strings.TrimPrefix(s, "☺"))
			if i := strings.IndexAny(sha, "< "); i > 0 {
				sha = sha[:i]
			}
			if sha != "" {
				out.WriteString(`<img class="att" loading="lazy" src="/img/` + html.EscapeString(opt.imageRef(sha)) + `" alt="">`)
				continue
			}
		}
		out.WriteString("<p>" + htmlText(s) + "</p>")
	}
	return out.String()
}

func htmlText(s string) string {
	s = html.EscapeString(s)
	s = strings.ReplaceAll(s, " ", "&nbsp;")
	s = strings.ReplaceAll(s, "■", `<span class="cb on">☑</span>`)
	s = strings.ReplaceAll(s, "□", `<span class="cb">☐</span>`)
	return s
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	return string(b)
}

func stripTags(s string) string {
	return tagRe.ReplaceAllString(s, "")
}

// PlainText 给全文检索用的可读文本：去标签、去图片占位、去控制符。
func PlainText(body string) string {
	if strings.TrimSpace(body) == "" {
		return ""
	}
	t := stripTags(NormalizeBody(body))
	t = strings.ReplaceAll(t, "&nbsp;", " ")
	t = html.UnescapeString(t)
	t = strings.ReplaceAll(t, "■", "")
	t = strings.ReplaceAll(t, "□", "")
	t = strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' || r == '\r' {
			return ' '
		}
		if r < 32 {
			return -1
		}
		return r
	}, t)
	return strings.Join(strings.Fields(t), " ")
}

// Snippet 从正文里截一段摘要。
func Snippet(plain, body string, limit int) string {
	src := strings.TrimSpace(plain)
	if src == "" {
		src = PlainText(body)
	}
	if limit <= 0 {
		limit = 120
	}
	r := []rune(src)
	if len(r) > limit {
		return string(r[:limit]) + "…"
	}
	return string(r)
}
