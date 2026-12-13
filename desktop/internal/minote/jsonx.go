package minote

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

// Ordered / 数字精度：小米接口里的 id、modifyDate、userId 都是 10 位以上的整数，
// 用 float64 解析会变成 1.155618816e+09 这种科学计数法，写进 Cookie 后直接账号错 → 70016。
// 所有响应统一走 json.Decoder.UseNumber()，取值时再显式转字符串。

// DecodeJSON 用 UseNumber 解析，并剥掉小米历史遗留的 &&&START&&& 前缀。
func DecodeJSON(raw []byte) (map[string]any, error) {
	s := strings.TrimSpace(string(raw))
	s = strings.TrimPrefix(s, "&&&START&&&")
	s = strings.TrimPrefix(s, "&&&END&&&")
	dec := json.NewDecoder(bytes.NewReader([]byte(s)))
	dec.UseNumber()
	var v map[string]any
	if err := dec.Decode(&v); err != nil {
		snippet := s
		if len(snippet) > 180 {
			snippet = snippet[:180] + "…"
		}
		return nil, fmt.Errorf("响应不是 JSON 对象: %v（开头：%s）", err, snippet)
	}
	return v, nil
}

// DecodeJSONAny 解析任意 JSON（对象或数组），同样用 UseNumber 保精度。
// 笔记详情里的 setting 有时是一段被转义的 JSON 字符串，里面既可能是对象也可能是数组。
func DecodeJSONAny(raw []byte) (any, error) {
	s := strings.TrimSpace(string(raw))
	s = strings.TrimPrefix(s, "&&&START&&&")
	s = strings.TrimPrefix(s, "&&&END&&&")
	var v any
	dec := json.NewDecoder(strings.NewReader(s))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	return v, nil
}

// Get 按路径取子对象，路径每段可以是对象键或数组下标。
func Get(v any, path ...string) any {
	cur := v
	for _, p := range path {
		switch node := cur.(type) {
		case map[string]any:
			cur = node[p]
		case []any:
			i, err := strconv.Atoi(p)
			if err != nil || i < 0 || i >= len(node) {
				return nil
			}
			cur = node[i]
		default:
			return nil
		}
	}
	return cur
}

// Str 把任意 JSON 值转成字符串，json.Number 原样输出，绝不用科学计数法。
func Str(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case json.Number:
		return x.String()
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	case bool:
		if x {
			return "true"
		}
		return "false"
	case map[string]any, []any:
		b, err := json.Marshal(x)
		if err != nil {
			return ""
		}
		return string(b)
	default:
		return fmt.Sprint(x)
	}
}

// IDStr 专门用于 id / folderId 这类标识字段。
// 小米同一份清单里 id 有时是数字、有时是字符串，folderId 偶尔还会是 101.0，
// 统一成不带小数点的十进制字符串，避免 "101.0" 与 "101" 被当成两个文件夹。
func IDStr(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return strings.TrimSpace(x)
	case json.Number:
		s := x.String()
		if strings.ContainsAny(s, "eE") {
			// 科学计数法必须还原，否则 id 会变成 1.23e+09
			if f, err := x.Float64(); err == nil {
				return strconv.FormatFloat(f, 'f', -1, 64)
			}
		}
		return s
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	case float32:
		return strconv.FormatFloat(float64(x), 'f', -1, 32)
	case int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64:
		return fmt.Sprint(x)
	case bool:
		if x {
			return "true"
		}
		return "false"
	default:
		return strings.TrimSpace(fmt.Sprint(x))
	}
}

// Int 转 int64，解析失败返回 0。
func Int(v any) int64 {
	switch x := v.(type) {
	case nil:
		return 0
	case json.Number:
		if n, err := x.Int64(); err == nil {
			return n
		}
		if f, err := x.Float64(); err == nil {
			return int64(f)
		}
	case float64:
		return int64(x)
	case string:
		if n, err := strconv.ParseInt(strings.TrimSpace(x), 10, 64); err == nil {
			return n
		}
		if f, err := strconv.ParseFloat(strings.TrimSpace(x), 64); err == nil {
			return int64(f)
		}
	case bool:
		if x {
			return 1
		}
	}
	return 0
}

// Obj 取子对象，不存在返回空 map（避免到处判 nil）。
func Obj(v any, path ...string) map[string]any {
	if m, ok := Get(v, path...).(map[string]any); ok {
		return m
	}
	return map[string]any{}
}

// Arr 取数组。
func Arr(v any, path ...string) []any {
	if a, ok := Get(v, path...).([]any); ok {
		return a
	}
	return nil
}
