package main

import "testing"

// 合法链接要原样放行，查询串里的 & 和 = 不能被吃掉。
func TestNormalizeExternalURLAcceptsHTTPS(t *testing.T) {
	in := "https://www.zhihu.com/question/123?a=1&b=2"
	got, err := normalizeExternalURL(in)
	if err != nil {
		t.Fatalf("合法链接不该被拒：%v", err)
	}
	if got != in {
		t.Fatalf("应当原样返回，得到 %q", got)
	}
}

func TestNormalizeExternalURLAcceptsHTTPAndTrims(t *testing.T) {
	got, err := normalizeExternalURL("  http://example.com/a  ")
	if err != nil {
		t.Fatalf("http 链接不该被拒：%v", err)
	}
	if got != "http://example.com/a" {
		t.Fatalf("首尾空白应被去掉，得到 %q", got)
	}
}

// 空串、脚本协议、本地文件、自定义协议一律拒绝。
// 注意：这些用例只跑校验层，不会真的拉起浏览器。
func TestNormalizeExternalURLRejectsUnsafe(t *testing.T) {
	cases := []string{
		"",
		"   ",
		"javascript:alert(1)",
		"file:///C:/Windows",
		"cmd://calc",
	}
	for _, in := range cases {
		if got, err := normalizeExternalURL(in); err == nil {
			t.Fatalf("%q 应当被拒绝，却返回了 %q", in, got)
		}
	}
}

// 带 host 但没有协议、或协议对但没 host 的，同样不能放行。
func TestNormalizeExternalURLRejectsNoHost(t *testing.T) {
	cases := []string{
		"http:///path-only",
		"https://",
		"//example.com/x",
		"www.example.com",
	}
	for _, in := range cases {
		if got, err := normalizeExternalURL(in); err == nil {
			t.Fatalf("%q 没有主机名，应当被拒绝，却返回了 %q", in, got)
		}
	}
}
