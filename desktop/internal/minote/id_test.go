package minote

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestIDStr 是「folderId 类型不一致导致文件夹计数为 0」的回归。
// 同一个 id 不管来自字符串、整数还是 101.0 这种浮点，都必须归一成 "101"。
func TestIDStr(t *testing.T) {
	cases := []struct {
		in   any
		want string
	}{
		{nil, ""},
		{"101", "101"},
		{" 101 ", "101"},
		{json.Number("101"), "101"},
		{json.Number("1234567890123456789"), "1234567890123456789"},
		{json.Number("1.23e+09"), "1230000000"},
		{float64(101), "101"},
		{float64(101.0), "101"},
		{float64(-4), "-4"},
		{int64(-4), "-4"},
		{true, "true"},
	}
	for _, c := range cases {
		if got := IDStr(c.in); got != c.want {
			t.Errorf("IDStr(%#v) = %q，期望 %q", c.in, got, c.want)
		}
	}
	// 判定「同一文件夹」不能因为写法不同而分裂
	if IDStr(json.Number("101")) != IDStr(float64(101)) {
		t.Fatal("数字与浮点写法没归一")
	}
}

func TestExtractEntriesVariants(t *testing.T) {
	cases := []struct {
		name  string
		body  string
		want  int
		found bool
	}{
		{"entries", `{"entries":[{"id":1}]}`, 1, true},
		{"list", `{"list":[{"id":1},{"id":2}]}`, 2, true},
		{"notes", `{"notes":[{"id":1}]}`, 1, true},
		{"nested", `{"entries":{"list":[{"id":1},{"id":2},{"id":3}]}}`, 3, true},
		{"empty", `{"entries":[],"lastPage":true}`, 0, true},
		{"missing", `{"folders":[]}`, 0, false},
	}
	for _, c := range cases {
		obj, err := DecodeJSON([]byte(c.body))
		if err != nil {
			t.Fatalf("%s 解析失败: %v", c.name, err)
		}
		arr, key, found := extractEntries(obj)
		if found != c.found {
			t.Errorf("%s: found=%v，期望 %v", c.name, found, c.found)
		}
		if len(arr) != c.want {
			t.Errorf("%s: 条数 %d，期望 %d（key=%s）", c.name, len(arr), c.want, key)
		}
	}
}

// TestNoteObjectWrappers 正文外壳换一种写法也要认。
func TestNoteObjectWrappers(t *testing.T) {
	bodies := []string{
		`{"note":{"id":1,"content":"a"}}`,
		`{"entry":{"id":1,"content":"a"}}`,
		`{"notes":[{"id":1,"content":"a"}]}`,
		`{"id":1,"content":"a"}`,
	}
	for _, b := range bodies {
		obj, err := DecodeJSON([]byte(b))
		if err != nil {
			t.Fatal(err)
		}
		d := noteObject(payload(obj))
		if pickContent(d) != "a" {
			t.Errorf("外壳没识别：%s → %#v", b, d)
		}
	}
}

func TestDecodeJSONKeepsBigNumber(t *testing.T) {
	obj, err := DecodeJSON([]byte(`&&&START&&&{"id":1234567890123456789,"folderId":101}`))
	if err != nil {
		t.Fatal(err)
	}
	if got := IDStr(obj["id"]); got != "1234567890123456789" {
		t.Fatalf("大整数 id 丢了精度: %s", got)
	}
	if strings.Contains(IDStr(obj["folderId"]), ".") {
		t.Fatal("folderId 不该带小数")
	}
}
