package minote

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

// ImageIndex 是 data\images 目录的一次快照，负责「fileId → 本地文件名」的兜底匹配。
//
// 数据库里的精确映射是第一顺位，但历史版本换过扩展名（同一张图可能存成 .jpg，
// 也可能存成 .webp），或者用户手动挪过文件，只靠数据库就会误判「图片还没下载」。
// 这里额外按 <urlSafeFileID>.<任意扩展名> 前缀匹配一次，两边都认。
type ImageIndex struct {
	mu     sync.RWMutex
	dir    string
	files  map[string]bool
	byBase map[string][]string // 去扩展名的文件名 → 实际文件名
	byFlat map[string][]string // 去掉 . - _ 并转小写 → 实际文件名，兜住特殊字符差异
}

// NewImageIndex 扫描一次图片目录。目录不存在不算错，返回空索引。
func NewImageIndex(dir string) *ImageIndex {
	ix := &ImageIndex{dir: dir, files: map[string]bool{}, byBase: map[string][]string{}, byFlat: map[string][]string{}}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return ix
	}
	for _, en := range entries {
		if en.IsDir() {
			continue
		}
		ix.addLocked(en.Name())
	}
	ix.sortLocked()
	return ix
}

// Dir 返回索引对应的目录。
func (ix *ImageIndex) Dir() string {
	if ix == nil {
		return ""
	}
	return ix.dir
}

func (ix *ImageIndex) addLocked(name string) {
	name = strings.TrimSpace(name)
	if name == "" {
		return
	}
	ix.files[name] = true
	base := stripImageExt(name)
	if base == "" {
		return
	}
	for _, existing := range ix.byBase[base] {
		if existing == name {
			return
		}
	}
	ix.byBase[base] = append(ix.byBase[base], name)

	// 再按「去掉 . - _ 并转小写」登记一份：历史版本或用户手动改名时，
	// 同一张图可能存成 1155618816AVRj-x7bQ.webp 也可能存成 1155618816AVRjx7bQ.webp。
	if flat := flattenName(base); flat != "" {
		ix.byFlat[flat] = append(ix.byFlat[flat], name)
	}
}

// flattenName 把文件名压成只含字母数字的小写串，用来跨扩展名、跨分隔符比对。
func flattenName(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func (ix *ImageIndex) sortLocked() {
	for base := range ix.byBase {
		sort.Strings(ix.byBase[base])
	}
	for base := range ix.byFlat {
		sort.Strings(ix.byFlat[base])
	}
}

// Add 登记一张刚下载好的图片，同一轮里后面的笔记复用它时不用再看磁盘。
func (ix *ImageIndex) Add(name string) {
	if ix == nil {
		return
	}
	ix.mu.Lock()
	defer ix.mu.Unlock()
	ix.addLocked(name)
	base := stripImageExt(name)
	if base != "" {
		sort.Strings(ix.byBase[base])
		if flat := flattenName(base); flat != "" {
			sort.Strings(ix.byFlat[flat])
		}
	}
}

// Has 判断某个文件名是否真的在目录里。
func (ix *ImageIndex) Has(name string) bool {
	if ix == nil || name == "" {
		return false
	}
	ix.mu.RLock()
	defer ix.mu.RUnlock()
	return ix.files[name]
}

// Resolve 找出这个 fileId 对应的本地文件名。
// 三级兜底：精确文件名 → 去扩展名同名前缀 → 去掉 . - _ 的归一化比对。
func (ix *ImageIndex) Resolve(ref string) (string, bool) {
	if ix == nil {
		return "", false
	}
	candidates := refCandidates(ref)
	ix.mu.RLock()
	defer ix.mu.RUnlock()
	for _, c := range candidates {
		if c == "" {
			continue
		}
		if ix.files[c] {
			return c, true
		}
		if names := ix.byBase[c]; len(names) > 0 {
			return names[0], true
		}
	}
	// 最后一道：只比字母数字。扩展名不一致、连字符被抹掉、大小写不同，都能对上。
	for _, c := range candidates {
		if flat := flattenName(stripImageExt(c)); flat != "" {
			if names := ix.byFlat[flat]; len(names) > 0 {
				return names[0], true
			}
		}
	}
	return "", false
}

// refCandidates 列出这个引用可能的文件名形态。
// 「1155618816.AVRj-x7bQ」→ 原名、safeName 版、去掉图片后缀的 safeName 版。
func refCandidates(ref string) []string {
	ref = cleanRef(ref)
	if ref == "" {
		return nil
	}
	var out []string
	seen := map[string]bool{}
	add := func(s string) {
		s = strings.TrimSpace(s)
		if s == "" || s == "." || s == ".." || seen[s] || strings.ContainsAny(s, `/\:`) {
			return
		}
		seen[s] = true
		out = append(out, s)
	}
	add(ref)
	if i := strings.LastIndex(ref, "/"); i >= 0 {
		add(ref[i+1:])
	}
	add(safeName(ref))
	add(safeName(stripImageExt(ref)))
	return out
}

// stripImageExt 去掉末尾的图片扩展名（.jpg / .jpeg / .png / .webp / .gif / .bmp / .heic）。
func stripImageExt(name string) string {
	lower := strings.ToLower(name)
	for _, ext := range []string{".jpeg", ".jpg", ".png", ".webp", ".gif", ".bmp", ".heic", ".avif"} {
		if strings.HasSuffix(lower, ext) {
			return name[:len(name)-len(ext)]
		}
	}
	if i := strings.LastIndex(name, "."); i > 0 && i == len(name)-4 {
		return name[:i] // .xxx 这种不认识的短扩展名也去掉，前缀匹配还能命中
	}
	return name
}

// ResolveImageOnDisk 给 HTTP 路由用：请求的文件名在磁盘上找不到时，
// 按 <urlSafeFileID>.* 再找一次，避免因为扩展名不一致直接 404。
func ResolveImageOnDisk(dir, name string) (string, bool) {
	name = strings.TrimSpace(name)
	if name == "" || strings.Contains(name, "..") || strings.ContainsAny(name, `/\:`) {
		return "", false
	}
	if _, err := os.Stat(filepath.Join(dir, name)); err == nil {
		return name, true
	}
	base := stripImageExt(name)
	if base == "" || base == name {
		// 没扩展名也要试：<fileId> 的 safeName 就是文件名主干
		base = name
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", false
	}
	prefix := base + "."
	for _, en := range entries {
		if en.IsDir() {
			continue
		}
		if strings.HasPrefix(en.Name(), prefix) {
			return en.Name(), true
		}
	}
	// 再松一档：只比字母数字。fileId 里的点、连字符、下划线在文件名里可能被抹掉或保留，
	// 严格前缀匹配会漏，这一层把它们统一。
	want := flattenName(base)
	if want == "" {
		return "", false
	}
	for _, en := range entries {
		if en.IsDir() {
			continue
		}
		if flattenName(stripImageExt(en.Name())) == want {
			return en.Name(), true
		}
	}
	return "", false
}
