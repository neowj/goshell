package files

import (
	"strings"
	"testing"
)

// 一份手工 RTF：居中大字号标题 + 两张表（一张走 \trowd，一张用 0x07 内联）。
// 第二种是 textutil 转 .doc 时的常见形态，漏了它整张表会变成一行文字。
const rtfFixture = `{\rtf1\ansi\ansicpg936
\pard\qc\b\fs30 \uc0\u21592 \u24037 \u34920 \
\pard\b0\fs21 \uc0\u20837 \u32844 \u37096 \u38376 \
\trowd \cellx1000 \cellx2000
\pard\intbl \uc0\u22995 \u21517 \cell \uc0\u27754 \u25463 \cell \row
\pard\intbl A\cell B\cell \row
\pard \uc0\u20837 \u32844 \u26085 \u26399 <BEL> 2026-11-27<BEL><BEL>
\pard \uc0\u31614 \u23383 \
}`

func TestRtfToHTML(t *testing.T) {
	// <BEL> 是占位符：0x07 必须是真的控制字符，写在反引号里只会是字面量。
	src := strings.ReplaceAll(rtfFixture, "<BEL>", "\x07")
	html, err := rtfToHTML([]byte(src))
	if err != nil {
		t.Fatalf("解析失败：%v", err)
	}

	// 标题：居中、加粗、按字号放大
	if !strings.Contains(html, `text-align:center`) || !strings.Contains(html, "<strong>员工表</strong>") {
		t.Errorf("标题没有保留居中/加粗：%s", html)
	}
	// \trowd 与 0x07 两种写法属于同一张表，必须合成一张、按行列分开
	if strings.Count(html, `<table class="pv-table">`) != 1 {
		t.Errorf("表格数量不对：%s", html)
	}
	if strings.Count(html, "<tr>") != 3 {
		t.Errorf("行数不对（应为 3 行）：%s", html)
	}
	for _, want := range []string{"<td", "姓名", "汪捷", "入职日期", "2026-11-27"} {
		if !strings.Contains(html, want) {
			t.Errorf("缺少内容 %q：%s", want, html)
		}
	}
	// 表后的签字行不能被并进最后一个单元格
	if !strings.Contains(html, "<p>签字</p>") && !strings.Contains(html, "签字</p>") {
		t.Errorf("表外段落被吞：%s", html)
	}
	// 0x07 是控制字符，绝不能漏进正文
	if strings.ContainsRune(html, 0x07) {
		t.Errorf("控制字符泄漏：%q", html)
	}
}

// GBK：中文 Word / textutil 的常见形态——\ansicpg936 + \'hh 双字节。
// 之前按单字节拆开全是乱码（实测：探针文档标题 → 一串 æ¢ é）。
func TestRtfGBKCodePage(t *testing.T) {
	// "中文" 的 GBK 编码是 D6 D0 CE C4。
	src := "{\\rtf1\\ansi\\ansicpg936\\pard\\fs21 \\'d6\\'d0\\'ce\\'c4\\par}"
	html, err := rtfToHTML([]byte(src))
	if err != nil {
		t.Fatalf("解析失败：%v", err)
	}
	if !strings.Contains(html, "中文") {
		t.Errorf("GBK 没有解码，输出：%s", html)
	}
}

// 没声明可解码代码页时维持原行为：单字节按 Latin-1 观感解释，ASCII 不受影响。
func TestRtfUnknownCodePageStaysLatin1(t *testing.T) {
	src := "{\\rtf1\\ansi\\ansicpg1252\\pard \\'e9\\par}"
	html, err := rtfToHTML([]byte(src))
	if err != nil {
		t.Fatalf("解析失败：%v", err)
	}
	if !strings.Contains(html, "é") {
		t.Errorf("Latin-1 单字节解释被破坏，输出：%s", html)
	}
}

func TestRtfRejectsGarbage(t *testing.T) {
	if _, err := rtfToHTML([]byte("not an rtf")); err == nil {
		t.Error("非 RTF 应当报错")
	}
}
