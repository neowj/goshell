package files

import (
	"archive/zip"
	"bytes"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
)

// CellEdit 是一次单元格修改。
type CellEdit struct {
	Sheet string `json:"sheet"` // zip 内的工作表路径，如 xl/worksheets/sheet1.xml
	Ref   string `json:"ref"`   // A1 形式的单元格引用
	Value string `json:"value"` // 新值；空串表示清空
}

// PatchXLSX 把单元格修改写回 xlsx，返回新的压缩包字节。
//
// 只动被编辑的单元格：其余 XML 原样保留，样式、公式、合并、图片都不受影响。
// 被编辑的单元格统一写成 inlineStr / 数字，原有样式属性 s 会保留，
// 但如果它原本是公式，公式会被值替换——这是"我改了这格"的应有语义。
func PatchXLSX(raw []byte, edits []CellEdit) ([]byte, error) {
	if len(edits) == 0 {
		return raw, nil
	}
	zr, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		return nil, fmt.Errorf("不是有效的 xlsx 文件：%w", err)
	}

	bySheet := map[string][]CellEdit{}
	for _, e := range edits {
		if e.Sheet == "" || e.Ref == "" {
			continue
		}
		bySheet[e.Sheet] = append(bySheet[e.Sheet], e)
	}

	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, f := range zr.File {
		rc, err := f.Open()
		if err != nil {
			return nil, err
		}
		body, err := io.ReadAll(rc)
		_ = rc.Close()
		if err != nil {
			return nil, err
		}

		if list, ok := bySheet[f.Name]; ok {
			patched, err := patchSheetXML(string(body), list)
			if err != nil {
				return nil, fmt.Errorf("修改 %s 失败：%w", f.Name, err)
			}
			body = []byte(patched)
		}

		w, err := zw.CreateHeader(&zip.FileHeader{Name: f.Name, Method: f.Method, Modified: f.Modified})
		if err != nil {
			return nil, err
		}
		if _, err := w.Write(body); err != nil {
			return nil, err
		}
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

var (
	cellRefRe = regexp.MustCompile(`\br="([A-Z]+)(\d+)"`)
	styleRe   = regexp.MustCompile(`\bs="(\d+)"`)
)

// patchSheetXML 在一张工作表 XML 上应用若干单元格修改。
func patchSheetXML(xmlStr string, edits []CellEdit) (string, error) {
	for _, e := range edits {
		ref := strings.ToUpper(strings.TrimSpace(e.Ref))
		row, col := refRowCol(ref)
		if row < 0 || col < 0 {
			continue
		}

		// 找出已有单元格，连同样式一起保留。
		existing, style := findCell(xmlStr, ref)
		newCell, err := buildCellXML(ref, style, e.Value)
		if err != nil {
			return "", err
		}

		if existing != "" {
			xmlStr = strings.Replace(xmlStr, existing, newCell, 1)
			continue
		}
		if e.Value == "" {
			continue // 原本就没有这格，清空等于什么都不做
		}
		xmlStr = insertCell(xmlStr, row, col, newCell)
	}
	return xmlStr, nil
}

// findCell 返回该引用的完整 <c> 元素文本与它的样式索引。
func findCell(xmlStr, ref string) (string, string) {
	// 先尝试带内容的，再尝试自闭合的——顺序不能反：
	// 自闭合优先会漏掉 <c .../><c ...> 这种相邻情况。
	open := `<c\b[^>]*\br="` + regexp.QuoteMeta(ref) + `"[^>]*?(?:/>|>[\s\S]*?</c>)`
	re := regexp.MustCompile(open)
	m := re.FindString(xmlStr)
	if m == "" {
		return "", ""
	}
	style := ""
	if sm := styleRe.FindStringSubmatch(m); len(sm) == 2 {
		style = sm[1]
	}
	return m, style
}

// buildCellXML 生成一个单元格元素。
func buildCellXML(ref, style, value string) (string, error) {
	s := ""
	if style != "" {
		s = ` s="` + style + `"`
	}
	if value == "" {
		return `<c r="` + ref + `"` + s + `/>`, nil
	}
	if isNumeric(value) {
		return `<c r="` + ref + `"` + s + `><v>` + value + `</v></c>`, nil
	}
	return `<c r="` + ref + `"` + s + ` t="inlineStr"><is><t xml:space="preserve">` +
		xmlEscape(value) + `</t></is></c>`, nil
}

// insertCell 把新单元格插进对应行；行不存在就建一行。
// 单元格按列序插入，Excel 对乱序的 <c> 不保证容忍。
func insertCell(xmlStr string, row, col int, cellXML string) string {
	rowNum := strconv.Itoa(row + 1)
	rowRe := regexp.MustCompile(`<row\b[^>]*\br="` + rowNum + `"[^>]*>`)
	loc := rowRe.FindStringIndex(xmlStr)
	if loc == nil {
		newRow := `<row r="` + rowNum + `">` + cellXML + `</row>`
		if i := strings.Index(xmlStr, "</sheetData>"); i >= 0 {
			return xmlStr[:i] + newRow + xmlStr[i:]
		}
		return xmlStr
	}

	openTag := xmlStr[loc[0]:loc[1]]
	if strings.HasSuffix(openTag, "/>") {
		repl := strings.TrimSuffix(openTag, "/>") + ">" + cellXML + "</row>"
		return xmlStr[:loc[0]] + repl + xmlStr[loc[1]:]
	}

	end := strings.Index(xmlStr[loc[1]:], "</row>")
	if end < 0 {
		return xmlStr
	}
	innerStart := loc[1]
	innerEnd := loc[1] + end
	inner := insertSorted(xmlStr[innerStart:innerEnd], col, cellXML)
	return xmlStr[:innerStart] + inner + xmlStr[innerEnd:]
}

var cellInRowRe = regexp.MustCompile(`(?s)<c\b[^>]*\br="([A-Z]+)\d+"[^>]*?(?:/>|>.*?</c>)`)

// insertSorted 在行内按列号插入，保证单元格顺序。
func insertSorted(inner string, col int, cellXML string) string {
	for _, m := range cellInRowRe.FindAllStringSubmatchIndex(inner, -1) {
		existing := colIndex(inner[m[2]:m[3]], 0)
		if existing > col {
			return inner[:m[0]] + cellXML + inner[m[0]:]
		}
	}
	return inner + cellXML
}

func isNumeric(v string) bool {
	_, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
	return err == nil
}

func xmlEscape(s string) string {
	r := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")
	return r.Replace(s)
}
