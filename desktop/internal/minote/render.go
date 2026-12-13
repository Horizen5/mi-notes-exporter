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

var oldImgLineRe = regexp.MustCompile(`☺\s*([0-9A-Za-z][0-9A-Za-z._-]{7,})`)

// 图片占位符在标题、摘要里必须清掉：云端清单的 snippet 经常是
// 「☺ 1155618816.AVRj-x7bQ…<0/>< />」这种原文，直接显示就是一串乱码。
// fileId 不一定是 40 位 sha1，新版会带点号和连字符，所以按「☺ 后面到空白或 < 为止」整体吃掉。
var (
	placeholderRe = regexp.MustCompile(`☺\s*[^\s<>]{4,}`)
	junkMarkRe    = regexp.MustCompile(`</?0\s*/?>|<\s*/\s*>|</>`)
	anyImgTagRe   = regexp.MustCompile(`(?is)<img\b[^>]*>`)
)

// CleanPlaceholder 把正文里跑出来的图片占位符换成「[图片]」，顺手清掉旧标记与空标签。
//
//	「☺ 1155618816.AVRj-x7bQ<0/>< />」 → 「[图片]」
//	「标题 ☺ abc…」                    → 「标题 [图片]」
func CleanPlaceholder(s string) string {
	if s == "" {
		return ""
	}
	out := placeholderRe.ReplaceAllString(s, "[图片]")
	out = anyImgTagRe.ReplaceAllString(out, "[图片]")
	out = junkMarkRe.ReplaceAllString(out, "")
	out = StripBidi(out)
	out = strings.ReplaceAll(out, "\u00a0", " ")
	out = strings.Join(strings.Fields(out), " ")
	return strings.TrimSpace(out)
}

// ImageToken 是图片占位符统一显示成的字。
const ImageToken = "[图片]"

// NormalizeTitle 把标题里的图片痕迹收拾干净。
//
// 清理前：「可能以后也不会再用了吧，希望如此吧 [图片] [图片] [图片] [图片]」
// 清理后：「可能以后也不会再用了吧，希望如此吧」
//
// 只有当整条笔记一个字都没有、纯粹是图时，标题才保留单个「[图片]」。
func NormalizeTitle(s string) string {
	s = CleanPlaceholder(s)
	if s == "" {
		return ""
	}
	hadImage := strings.Contains(s, ImageToken)
	rest := strings.Join(strings.Fields(strings.ReplaceAll(s, ImageToken, " ")), " ")
	if punctOnly(rest) {
		rest = ""
	}
	if rest == "" {
		if hadImage {
			return ImageToken
		}
		return ""
	}
	return rest
}

// CollapseImageTokens 只压缩连续重复的「[图片] [图片]」，不删夹在文字里的图片标记。
// 摘要用它：一篇纯图片笔记的摘要留一个「[图片]」就够，四个纯属噪音。
func CollapseImageTokens(s string) string {
	if s == "" {
		return ""
	}
	pair := ImageToken + " " + ImageToken
	for strings.Contains(s, pair) {
		s = strings.ReplaceAll(s, pair, ImageToken)
	}
	return strings.TrimSpace(s)
}

// punctOnly 判断去掉标点后是不是什么都不剩（「。。」「—— 」这类也算没有文字）。
func punctOnly(s string) bool {
	const punct = " \t\u00a0.,;:!?，。；：！？、…—～-·()（）[]【】「」《》<>\"'*#/\\|"
	return strings.Trim(s, punct) == ""
}

// ClipTitle 按字符数截断标题（中文按一个字算），超出补省略号。
// 没有 subject 的笔记用正文首行当标题，不限长会把整个 h1 撑成一段文章。
func ClipTitle(s string, limit int) string {
	s = strings.TrimSpace(s)
	if limit <= 0 || s == "" {
		return s
	}
	r := []rune(s)
	if len(r) <= limit {
		return s
	}
	return strings.TrimSpace(string(r[:limit])) + "…"
}

// firstLineOf 取一段纯文本的第一行，用来给无标题笔记生成标题。
func firstLineOf(s string) string {
	for _, line := range strings.Split(s, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			return line
		}
	}
	return ""
}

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

// imageRefOK 同上，但把「本地有没有这张图」如实告诉调用方。
// 阅读器拿它区分「正常图片」与「图片没下下来」，后者要显示占位而不是一个碎图标。
func (o RenderOptions) imageRefOK(ref string) (string, bool) {
	if ref == "" {
		return "", false
	}
	if o.Images != nil {
		if name, ok := o.Images(ref); ok && name != "" {
			return name, true
		}
	}
	return ref, false
}

var mdInline = map[string][2]string{
	"b":        {"**", "**"},
	"i":        {"*", "*"},
	"u":        {"<u>", "</u>"},
	"size":     {"", ""},
	"mid-size": {"", ""},
}

// inlineHTML 是正文 HTML 渲染用的开合标签。
// 不能复用 mdInline：那张表是给 Markdown 导出用的（b → **），
// 直接拿来渲染 HTML 会把「加粗」显示成字面的 **加粗**。
var inlineHTML = map[string][2]string{
	"b": {"<b>", "</b>"},
	"i": {"<i>", "</i>"},
	"u": {"<u>", "</u>"},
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

func plainToMarkdown(body string, opt RenderOptions) string {
	var lines []string
	for _, raw := range strings.Split(body, "\n") {
		s := strings.TrimSpace(raw)
		if s == "" {
			lines = append(lines, "")
			continue
		}
		if strings.HasPrefix(s, "☺") {
			ref, rest := splitCaretSegment(strings.TrimPrefix(s, "☺"))
			if ref != "" {
				lines = append(lines, "![]("+opt.imageRef(ref)+")")
			}
			if strings.TrimSpace(rest) != "" {
				lines = append(lines, mdEscape(strings.TrimSpace(rest)))
			}
			continue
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
			out.WriteString(imageHTML(attrValue(tag, "fileid"), attrValue(tag, "src"), opt))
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
		if pair, ok := inlineHTML[name]; ok {
			// 开合标签都要留在 buf 里，等 flush 时跟同一段文字一起包进 <p>。
			// 以前闭合标签直接写 out，</b> 会跑到 <p> 前面，整段标签错位。
			if closing {
				buf.WriteString(pair[1])
			} else {
				buf.WriteString(pair[0])
			}
		}
	}
	flush()
	return out.String()
}

// imageHTML 渲染一张内联图，fileid 优先、src 兜底。
// 本地缓存里找不到这张图时给一行占位说明，而不是塞一个必然 404 的 <img>，
// 否则纯图片笔记在阅读器里只剩一个碎图标，看不出到底缺了什么。
func imageHTML(fileID, srcRef string, opt RenderOptions) string {
	ref := cleanRef(fileID)
	if ref == "" {
		ref = cleanRef(srcRef)
	}
	if ref == "" {
		return `<p class="miss">[图片引用为空]</p>`
	}
	name, ok := opt.imageRefOK(ref)
	if !ok {
		return `<p class="img-miss">图片还没下载：` + html.EscapeString(ref) + `</p>`
	}
	return `<img class="att note-inline-img" loading="lazy" draggable="false" src="/api/images/` +
		html.EscapeString(name) + `" alt="">`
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
		// 一行里可能既有文字又有 ☺ 占位符，按 ☺ 切开逐段处理。
		// 以前只认「整行以 ☺ 开头」，图注写在图片后面的笔记整段都丢了图。
		if !strings.Contains(s, "☺") {
			out.WriteString("<p>" + htmlText(s) + "</p>")
			continue
		}
		parts := strings.Split(s, "☺")
		line := strings.TrimSpace(parts[0])
		var buf strings.Builder
		if line != "" {
			buf.WriteString(htmlText(line))
		}
		for _, seg := range parts[1:] {
			ref, rest := splitCaretSegment(seg)
			if ref == "" {
				continue
			}
			buf.WriteString(imageHTML(ref, "", opt))
			if rest = strings.TrimSpace(rest); rest != "" {
				buf.WriteString(htmlText(rest))
			}
		}
		if buf.Len() == 0 {
			continue
		}
		out.WriteString("<p>" + buf.String() + "</p>")
	}
	return out.String()
}

// splitCaretSegment 拆开「☺ 之后的片段」：开头是 fileId，剩下的是同行的文字。
// 「1155618816.AVRj-x7bQ<0/>< />」里的 <0/></> 是旧标记，不是正文。
func splitCaretSegment(seg string) (string, string) {
	seg = strings.TrimLeft(seg, " \t\u00a0")
	m := bareRefRe.FindStringSubmatch(seg)
	if m == nil {
		return "", strings.TrimSpace(junkMarkRe.ReplaceAllString(seg, ""))
	}
	rest := junkMarkRe.ReplaceAllString(seg[len(m[0]):], "")
	return cleanRef(m[1]), rest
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
	// 旧格式的 ☺ <fileId> 与残留的 <0/></> 一并清掉，摘要里不该出现图片串
	t = placeholderRe.ReplaceAllString(t, " ")
	t = junkMarkRe.ReplaceAllString(t, " ")
	t = strings.ReplaceAll(t, "☺", " ")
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
