package files

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"golang.org/x/text/encoding"
	"golang.org/x/text/encoding/simplifiedchinese"
	"golang.org/x/text/encoding/traditionalchinese"
)

// codePageDecoder 把 RTF 头里的 \ansicpgN 映射到解码器。
//
// 中文 Word（以及 textutil 转出来的中间 RTF）常用 \ansicpg936：正文里的
// 非字节字符全走 \'hh 且按 GBK 编码，不处理就是一串乱码。936/950 之外的
// 代码页维持原来的单字节解释（Latin-1 观感，足够读 ASCII 内容）。
var codePageDecoder = map[int]*encoding.Decoder{
	936: simplifiedchinese.GBK.NewDecoder(),
	950: traditionalchinese.Big5.NewDecoder(),
}

// docToHTML 把 Office 97-2003 的 .doc 转成 HTML。
//
// 为什么绕 RTF 而不是直接读二进制：.doc 是 OLE2 复合文档 + 私有二进制格式，
// 表格的行列边界只存在于段落属性里，自己解析等于重写半个 Word。而 macOS 自带的
// textutil 能把 .doc 读出来——关键是**只有 RTF 保留了表格结构**：
// textutil 转 html 和 docx 都会把表格拍平成一行行文字，入职登记表这种
// 整张表就是正文的文档，拍平之后基本没法看。
func docToHTML(path string) (string, error) {
	switch runtime.GOOS {
	case "darwin":
		if _, err := exec.LookPath("textutil"); err == nil {
			raw, err := runWithTimeout(20*time.Second, "textutil", "-convert", "rtf", "-stdout", path)
			if err != nil {
				return "", err
			}
			return rtfToHTML(raw)
		}
	}

	// 其它平台（以及装了 LibreOffice 的 mac）：借 soffice 转 html。
	if bin, err := exec.LookPath("soffice"); err == nil {
		dir, err := os.MkdirTemp("", "goshell-doc-")
		if err != nil {
			return "", err
		}
		defer os.RemoveAll(dir)
		if _, err := runWithTimeout(60*time.Second, bin, "--headless", "--convert-to", "html", "--outdir", dir, path); err != nil {
			return "", err
		}
		raw, err := os.ReadFile(filepath.Join(dir, strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))+".html"))
		if err != nil {
			return "", err
		}
		return bodyOfHTML(raw), nil
	}

	return "", errors.New("这台机器没有能读 .doc 的转换器（macOS 自带 textutil，其它平台需装 LibreOffice）")
}

func runWithTimeout(d time.Duration, name string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	// 超时 Kill 只杀直接子进程：soffice 这类会派生 helper 的转换器能把
	// stdout 管道攥在孙进程手里，cmd.Output 就永远读不完——之前超时路径
	// 返回了，但那个 goroutine 和它攒的输出会一直挂着。WaitDelay 到点
	// 强制关闭管道，Wait 立即返回，不再泄漏。
	cmd.WaitDelay = 2 * time.Second
	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	out, err := cmd.Output()
	if ctx.Err() == context.DeadlineExceeded {
		return nil, fmt.Errorf("%s 转换超时（%s）", filepath.Base(name), d)
	}
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return nil, fmt.Errorf("%s 转换失败：%s", filepath.Base(name), msg)
	}
	return out, nil
}

// bodyOfHTML 只取 <body> 里的内容：LibreOffice 的 html 带自己的 <style>，
// 直接塞进面板会污染整页样式。
func bodyOfHTML(raw []byte) string {
	s := string(raw)
	lower := strings.ToLower(s)
	if i := strings.Index(lower, "<body"); i >= 0 {
		if j := strings.Index(s[i:], ">"); j >= 0 {
			s = s[i+j+1:]
		}
	}
	if i := strings.LastIndex(strings.ToLower(s), "</body>"); i >= 0 {
		s = s[:i]
	}
	return s
}

// ------------------------------------------------------------------ RTF

type rtfProps struct {
	bold   bool
	italic bool
	size   int // 半磅，0 表示继承
	align  string
}

type rtfRun struct {
	text   string
	bold   bool
	italic bool
	size   int
}

type rtfBuilder struct {
	out   strings.Builder
	runs  []rtfRun
	align string

	inTable bool
	// awaitOutside 表示刚结束一行，后续的块如果落在表外就先把表吐出来。
	// 不能靠 \pard 判断，因为 textutil 在**每个单元格**里都会写 \pard。
	awaitOutside bool
	rows         [][]string
	row          []string
	cell         strings.Builder

	// 连续的 \'hh 字节先攒着：可能是 UTF-8，也可能是 GBK，等下一次
	// 明确的文本事件再一次性解码，避免把一个汉字拆成两个乱码。
	raw      bytes.Buffer
	rawProps rtfProps

	// codePage 来自 \ansicpgN：936=GBK、950=Big5，0 表示未声明。
	// 影响的是 flushRaw 里攒下的 \'hh 字节串怎么解码。
	codePage int

	// lastUnicode 为真表示刚输出过 \uN，接下来的 ucSkip 个字符是 fallback。
	lastUnicode bool
}

// skipDestinations 是纯排版信息、不该出现在正文里的目标组。
var skipDestinations = map[string]bool{
	"fonttbl": true, "colortbl": true, "stylesheet": true, "info": true,
	"generator": true, "expandedcolortbl": true, "listtable": true,
	"listoverridetable": true, "rsidtbl": true, "latentstyles": true,
	"themedata": true, "datastore": true, "xmlnstbl": true, "mmathpr": true,
	"pgptbl": true, "pict": true, "object": true, "shpinst": true,
	"header": true, "footer": true, "footnote": true, "filetbl": true,
	"revtbl": true, "listtext": true, "pn": true, "field": true,
}

func rtfToHTML(src []byte) (string, error) {
	if !bytes.HasPrefix(bytes.TrimSpace(src), []byte("{\\rtf")) {
		return "", errors.New("转换结果不是 RTF")
	}

	b := &rtfBuilder{}
	var stack []rtfProps
	cur := rtfProps{}
	ucSkip := 1 // \ucN：\uN 之后要跳过的 fallback 字符数
	skipDepth := 0
	depth := 0

	flushRaw := func() {
		if b.raw.Len() == 0 {
			return
		}
		buf := b.raw.Bytes()
		b.raw.Reset()
		if utf8Valid(buf) {
			b.text(string(buf), b.rawProps)
			return
		}
		// 不是 UTF-8：若头里声明了 \ansicpg936/950，按对应编码整段解码——
		// 这是中文 Word 的常见形态，不处理整段就是乱码。
		if dec, ok := codePageDecoder[b.codePage]; ok {
			if decoded, err := dec.Bytes(buf); err == nil {
				b.text(string(decoded), b.rawProps)
				return
			}
		}
		// 代码页没声明或解码失败：按单字节解释（Latin-1 观感，ASCII 内容不受影响）
		runes := make([]rune, 0, len(buf))
		for _, c := range buf {
			runes = append(runes, rune(c))
		}
		b.text(string(runes), b.rawProps)
	}

	i := 0
	for i < len(src) {
		c := src[i]

		switch {
		case c == '{':
			flushRaw()
			depth++
			if skipDepth == 0 {
				stack = append(stack, cur)
			}
			i++

		case c == '}':
			flushRaw()
			depth--
			if skipDepth > 0 {
				if depth < skipDepth {
					skipDepth = 0
				}
				i++
				continue
			}
			if n := len(stack); n > 0 {
				cur = stack[n-1]
				stack = stack[:n-1]
				b.align = cur.align
			}
			i++

		case c == '\\':
			// 连续的 \'hh 是一个多字节字符被拆开的写法（GBK/Big5），必须攒在
			// raw 里整段解码；只有"这次转义不是 \'hh"时才先把攒的字节冲掉。
			// 之前每个反斜杠都先 flushRaw，汉字被逐字节拆成乱码。
			if !isHexEscape(src, i) {
				flushRaw()
			}
			if i+1 >= len(src) {
				i++
				continue
			}
			switch next := src[i+1]; next {
			case '\\', '{', '}':
				if skipDepth == 0 {
					b.text(string(next), cur)
				}
				i += 2
			case '\'':
				if i+3 < len(src) && skipDepth == 0 {
					if v, err := strconv.ParseUint(string(src[i+2:i+4]), 16, 8); err == nil {
						// \uN 的 fallback 若写成 \'hh 形式，这第一个字节就是替身字符：
						// 必须在这里把 lastUnicode 消费掉。否则它一路留到下一段
						// 真正的正文，那段开头的 ucSkip 个字符会被当作替身丢掉——
						// 丢的是用户内容。
						if b.lastUnicode && b.raw.Len() == 0 {
							b.lastUnicode = false
						}
						if b.raw.Len() == 0 {
							b.rawProps = cur
						}
						b.raw.WriteByte(byte(v))
					}
				}
				i += 4
			case '*':
				skipDepth = depth
				i += 2
			case '\n', '\r':
				// RTF 里"反斜杠 + 换行"就是 \par 的简写。textutil 大量用它，
				// 漏掉这一条，表格前的正文会全被塞进第一个单元格。
				b.flushBlock()
				i += 2
			default:
				j := i + 1
				for j < len(src) && isAlphaByte(src[j]) {
					j++
				}
				word := string(src[i+1 : j])
				numFrom := j
				if j < len(src) && (src[j] == '-' || isDigitByte(src[j])) {
					j++
					for j < len(src) && isDigitByte(src[j]) {
						j++
					}
				}
				param := ""
				if j > numFrom {
					param = string(src[numFrom:j])
				}
				if j < len(src) && src[j] == ' ' {
					j++
				}

				if skipDepth > 0 {
					i = j
					continue
				}
				if skipDestinations[strings.ToLower(word)] {
					skipDepth = depth
					i = j
					continue
				}

				switch word {
				case "ansicpg":
					if n, err := strconv.Atoi(param); err == nil {
						b.codePage = n
					}
				case "b":
					cur.bold = param != "0"
				case "i":
					cur.italic = param != "0"
				case "fs":
					if n, err := strconv.Atoi(param); err == nil && n > 0 {
						cur.size = n
					}
				case "qc":
					cur.align = "center"
					b.align = cur.align
				case "ql":
					cur.align = "left"
					b.align = cur.align
				case "qr":
					cur.align = "right"
					b.align = cur.align
				case "qj":
					cur.align = "justify"
					b.align = cur.align
				case "pard":
					cur = rtfProps{bold: cur.bold, italic: cur.italic, size: cur.size}
					b.align = ""
				case "intbl":
					b.inTable = true
				case "par":
					b.flushBlock()
				case "line":
					b.text("<br>", cur)
				case "tab":
					b.text("&nbsp;&nbsp;&nbsp;&nbsp;", cur)
				case "cell":
					b.endCell()
				case "row":
					b.endRow()
				case "trowd":
					b.inTable = true
					b.awaitOutside = false
					b.startRow()
				case "u":
					if n, err := strconv.Atoi(param); err == nil {
						if n < 0 {
							n += 65536
						}
						b.text(string(rune(n)), cur)
						b.lastUnicode = ucSkip > 0
					}
				case "uc":
					if n, err := strconv.Atoi(param); err == nil {
						ucSkip = n
					}
				}
				i = j
			}

		case c == '\r' || c == '\n':
			flushRaw()
			i++

		default:
			j := i
			for j < len(src) && src[j] != '\\' && src[j] != '{' && src[j] != '}' {
				j++
			}
			text := string(src[i:j])
			if skipDepth == 0 {
				if ucSkip > 0 && b.lastUnicode {
					// \uN 后面的 fallback 字符（通常是 '?'），丢掉
					drop := ucSkip
					if drop > len(text) {
						drop = len(text)
					}
					text = text[drop:]
					b.lastUnicode = false
				}
				if text != "" {
					b.pushText(text, cur)
				}
			}
			i = j
		}
	}
	b.flushBlock()
	b.flushTable()

	html := strings.TrimSpace(b.out.String())
	if html == "" {
		return "", errors.New("文档里没有可显示的文本")
	}
	return html, nil
}

func isAlphaByte(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

func isDigitByte(c byte) bool { return c >= '0' && c <= '9' }

// isHexEscape 判断 src[i:] 是否以 \'hh 开头（h 为十六进制位）。
func isHexEscape(src []byte, i int) bool {
	if i+3 >= len(src) {
		return false
	}
	return src[i+1] == '\'' && isHexByte(src[i+2]) && isHexByte(src[i+3])
}

func isHexByte(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

func utf8Valid(b []byte) bool {
	// 简单校验：不引第三方包，够用即可。
	for len(b) > 0 {
		c := b[0]
		switch {
		case c < 0x80:
			b = b[1:]
		case c&0xE0 == 0xC0:
			if len(b) < 2 || b[1]&0xC0 != 0x80 {
				return false
			}
			b = b[2:]
		case c&0xF0 == 0xE0:
			if len(b) < 3 || b[1]&0xC0 != 0x80 || b[2]&0xC0 != 0x80 {
				return false
			}
			b = b[3:]
		case c&0xF8 == 0xF0:
			if len(b) < 4 || b[1]&0xC0 != 0x80 || b[2]&0xC0 != 0x80 || b[3]&0xC0 != 0x80 {
				return false
			}
			b = b[4:]
		default:
			return false
		}
	}
	return true
}

// pushText 处理一段普通文本。
//
// 关键细节：Word 的单元格结束符和行结束符是 0x07（BEL），而 textutil 会把
// 它们原样留在文本流里——文档开头那几行就是这么来的。不按 0x07 切分，
// 整块表格会被当成一行文字。
func (b *rtfBuilder) pushText(s string, p rtfProps) {
	for {
		i := strings.IndexByte(s, 0x07)
		if i < 0 {
			b.text(s, p)
			return
		}
		b.text(s[:i], p)
		b.cellEnd()
		s = s[i+1:]
	}
}

// cellEnd 结束一个单元格；单元格为空说明这是行结束符，收行。
func (b *rtfBuilder) cellEnd() {
	b.inTable = true
	b.awaitOutside = false
	html, _ := b.runsHTML()
	if html != "" {
		if b.cell.Len() > 0 {
			b.cell.WriteString("<br>")
		}
		b.cell.WriteString(html)
	}
	content := strings.TrimSpace(b.cell.String())
	b.cell.Reset()

	if content == "" && len(b.row) > 0 {
		// 连续两个结束符：前一个收单元格，后一个收行。
		b.endRow()
		return
	}
	b.row = append(b.row, content)
}

func (b *rtfBuilder) text(s string, p rtfProps) {
	if s == "" {
		return
	}
	if n := len(b.runs); n > 0 {
		last := &b.runs[n-1]
		if last.bold == p.bold && last.italic == p.italic && last.size == p.size {
			last.text += s
			return
		}
	}
	b.runs = append(b.runs, rtfRun{text: s, bold: p.bold, italic: p.italic, size: p.size})
}

// runsHTML 把当前片段序列拼成 HTML，同时返回其中最大的字号。
func (b *rtfBuilder) runsHTML() (string, int) {
	maxSize := 0
	var sb strings.Builder
	for _, r := range b.runs {
		h := r.text
		if r.bold {
			h = "<strong>" + h + "</strong>"
		}
		if r.italic {
			h = "<em>" + h + "</em>"
		}
		sb.WriteString(h)
		if r.size > maxSize {
			maxSize = r.size
		}
	}
	b.runs = b.runs[:0]
	return sb.String(), maxSize
}

func (b *rtfBuilder) flushBlock() {
	html, maxSize := b.runsHTML()
	html = strings.TrimSpace(html)
	if html == "" {
		return
	}

	// 上一行之后再出现块，说明这张表结束了：先把它吐出来，别把
	// 表格后面的签字栏也塞进最后一个单元格。
	if b.awaitOutside {
		b.flushTable()
		b.inTable = false
		b.awaitOutside = false
	}

	if b.inTable {
		if b.cell.Len() > 0 {
			b.cell.WriteString("<br>")
		}
		b.cell.WriteString(html)
		return
	}

	var css []string
	if a := alignCSS(b.align); a != "" {
		css = append(css, "text-align:"+a)
	}
	if maxSize >= 28 { // ≥14pt 当标题处理，和 docx 的判定保持一致
		px := int(float64(maxSize) * 0.67)
		if px > 44 {
			px = 44
		}
		css = append(css, fmt.Sprintf("font-size:%dpx", px))
	}
	attr := ""
	if len(css) > 0 {
		attr = ` style="` + strings.Join(css, ";") + `"`
	}
	b.out.WriteString("<p" + attr + ">" + html + "</p>")
}

func (b *rtfBuilder) startRow() {
	b.row = nil
}

func (b *rtfBuilder) endCell() {
	html, _ := b.runsHTML()
	if html != "" {
		if b.cell.Len() > 0 {
			b.cell.WriteString("<br>")
		}
		b.cell.WriteString(html)
	}
	b.row = append(b.row, strings.TrimSpace(b.cell.String()))
	b.cell.Reset()
}

func (b *rtfBuilder) endRow() {
	b.awaitOutside = true
	// \row 之前通常还有一个 \cell，重复空单元格要丢掉。
	if n := len(b.row); n > 0 && strings.TrimSpace(b.row[n-1]) == "" {
		b.row = b.row[:n-1]
	}
	if len(b.row) > 0 {
		b.rows = append(b.rows, b.row)
	}
	b.row = nil
}

func (b *rtfBuilder) flushTable() {
	if len(b.rows) == 0 {
		return
	}
	rows := b.rows
	b.rows = nil
	b.row = nil
	b.cell.Reset()
	writeTable(&b.out, toCells(rows))
	b.out.WriteString("\n")
}
