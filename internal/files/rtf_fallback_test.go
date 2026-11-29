package files

import (
	"strings"
	"testing"
)

// TestRtfUnicodeFallbackAsHexEscape 锁定一个丢字缺陷：
// \uN 的 fallback 常被 Word 写成 \'hh 形式（按声明代码页编码）。
// 之前 lastUnicode 只在纯文本分支被消费，遇到 \'hh fallback 就留了下来，
// 于是**下一段真实正文的开头**被当作替身丢掉 ucSkip 个字符——丢的是内容。
func TestRtfUnicodeFallbackAsHexEscape(t *testing.T) {
	// 结构：\uN（"✓"，ucSkip=1）后跟 fallback \'3F（"?"），
	// 紧接着一段必须完整保留的正文 CFINAL。
	src := "{\\rtf1\\ansi\\ansicpg1252\\deff0\n" +
		"{\\fonttbl{\\f0 Helvetica;}}\n" +
		"\\f0\\fs24 A\\u10003 \\'3F CFINAL}"
	got, err := rtfToHTML([]byte(src))
	if err != nil {
		t.Fatalf("解析失败：%v", err)
	}
	if !strings.Contains(got, "CFINAL") {
		t.Fatalf("fallback 后的正文被吞了：%s", got)
	}
}

// 对照：常规的纯文本 fallback 路径不能回归。
func TestRtfUnicodeFallbackPlainTextStillDropped(t *testing.T) {
	src := "{\\rtf1\\ansi\\ansicpg1252\\deff0\n" +
		"\\f0\\fs24 X\\u10003 ?YKEEP}"
	got, err := rtfToHTML([]byte(src))
	if err != nil {
		t.Fatalf("解析失败：%v", err)
	}
	if !strings.Contains(got, "YKEEP") {
		t.Fatalf("正文应保留：%s", got)
	}
}
