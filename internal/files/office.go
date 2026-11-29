package files

import (
	"archive/zip"
	"bytes"
	"encoding/base64"
	"encoding/csv"
	"encoding/xml"
	"fmt"
	"html"
	"io"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// 本文件负责"能直接渲染成 HTML"的各类格式：
// CSV、PPTX、ODF（odt/ods/odp）、OFD、ZIP。
// 共用 writeTable / docxMedia 那套工具，输出形态保持一致。

// ------------------------------------------------------------------ CSV

// csvToHTML 把 CSV/TSV 渲染成表格。
//
// 用 encoding/csv 而不是 strings.Split：报价单里一个 "含运费,不含税" 就能
// 把按逗号切分的实现撕成错位的列。
func csvToHTML(raw []byte, comma rune) (string, error) {
	// 去掉 UTF-8 BOM，否则第一列表头会带一个不可见字符。
	raw = bytes.TrimPrefix(raw, []byte("\xef\xbb\xbf"))

	r := csv.NewReader(bytes.NewReader(raw))
	r.Comma = comma
	r.FieldsPerRecord = -1 // 允许行宽不一致：现实里的表格就长这样
	r.LazyQuotes = true

	rows, err := r.ReadAll()
	if err != nil {
		return "", err
	}
	if len(rows) == 0 {
		return `<p class="pv-empty">这个文件是空的。</p>`, nil
	}

	var out strings.Builder
	out.WriteString(`<div class="pv-grid">`)
	writeTable(&out, toCells(escapeRows(rows)))
	out.WriteString(`</div>`)
	return out.String(), nil
}

func escapeRows(rows [][]string) [][]string {
	out := make([][]string, 0, len(rows))
	for i, r := range rows {
		if i >= maxSheetRows {
			break
		}
		cells := make([]string, 0, len(r))
		for j, c := range r {
			if j >= maxSheetCols {
				break
			}
			cells = append(cells, html.EscapeString(strings.TrimSpace(c)))
		}
		out = append(out, cells)
	}
	return out
}

// ------------------------------------------------------------------ PPTX

// pptxHTML 把演示文稿按页渲染成"文字 + 图片"的纵列。
//
// 动画和切换没法也不需要在预览里复现：用户打开演示文稿是为了看内容，
// 不是放片子。每页用一条分隔线隔开，标题字号按 rPr@sz 保留。
func pptxHTML(raw []byte) (string, error) {
	zr, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		return "", fmt.Errorf("不是有效的 Office 压缩包")
	}
	files := map[string]*zip.File{}
	for _, f := range zr.File {
		files[f.Name] = f
	}

	slides := make([]string, 0, 16)
	for name := range files {
		if strings.HasPrefix(name, "ppt/slides/slide") && strings.HasSuffix(name, ".xml") {
			slides = append(slides, name)
		}
	}
	if len(slides) == 0 {
		return "", fmt.Errorf("找不到幻灯片内容")
	}
	sort.Slice(slides, func(i, j int) bool { return slideNo(slides[i]) < slideNo(slides[j]) })

	media := newSlideMedia(files)
	var out strings.Builder
	for i, name := range slides {
		if i >= 200 {
			out.WriteString(`<p class="pv-empty">（页数过多，只显示前 200 页）</p>`)
			break
		}
		data, ok := readZip(files, name)
		if !ok {
			continue
		}
		rels := map[string]string{}
		if raw, ok := readZip(files, strings.Replace(name, "slides/", "slides/_rels/", 1)+".rels"); ok {
			rels = relTargets(raw)
		}
		body := renderSlide(data, rels, media)
		if strings.TrimSpace(body) == "" {
			continue
		}
		out.WriteString(`<section class="pv-slide"><div class="pv-slide-no">第 ` + strconv.Itoa(i+1) + ` 页</div>`)
		out.WriteString(body)
		out.WriteString(`</section>`)
	}

	if out.Len() == 0 {
		return `<p class="pv-empty">这个演示文稿里没有可显示的内容。</p>`, nil
	}
	return out.String(), nil
}

// slideNo 从 ppt/slides/slide12.xml 里取出 12。
func slideNo(name string) int {
	base := filepath.Base(name)
	base = strings.TrimSuffix(strings.TrimPrefix(base, "slide"), ".xml")
	n, _ := strconv.Atoi(base)
	return n
}

// slideMedia 解析 ppt/media 下的图片，rId → data URI。
type slideMedia struct {
	files  map[string]*zip.File
	urls   map[string]string
	budget int
}

func newSlideMedia(files map[string]*zip.File) *slideMedia {
	return &slideMedia{files: files, urls: map[string]string{}, budget: 16 << 20}
}

func (m *slideMedia) uri(path string) string {
	if u, ok := m.urls[path]; ok {
		return u
	}
	m.urls[path] = ""
	if !isWebImage(path) {
		return ""
	}
	f, ok := m.files[path]
	if !ok {
		return ""
	}
	rc, err := f.Open()
	if err != nil {
		return ""
	}
	defer func() { _ = rc.Close() }()
	data, err := io.ReadAll(io.LimitReader(rc, int64(m.budget)+1))
	if err != nil || len(data) > m.budget {
		return ""
	}
	m.budget -= len(data)
	uri := "data:" + mimeOf(path) + ";base64," + base64.StdEncoding.EncodeToString(data)
	m.urls[path] = uri
	return uri
}

// relTargets 解析 rels 文件：rId → 包内绝对路径。
func relTargets(raw []byte) map[string]string {
	var rels xlsxRels
	if err := xml.Unmarshal(raw, &rels); err != nil {
		return nil
	}
	out := make(map[string]string, len(rels.Rels))
	for _, r := range rels.Rels {
		out[r.ID] = r.Target
	}
	return out
}

// renderSlide 解析一页幻灯片：段落成行，图片按出现顺序插在行间。
func renderSlide(data []byte, rels map[string]string, media *slideMedia) string {
	dec := xml.NewDecoder(bytes.NewReader(data))
	dec.Strict = false

	var out, para strings.Builder
	size := 0
	inText := false
	flushPara := func() {
		text := strings.TrimSpace(para.String())
		para.Reset()
		if text == "" {
			return
		}
		px := size / 100 * 4 / 3 // 百分之一磅 → px 的粗略换算
		if px > 48 {
			px = 48
		}
		if px >= 18 {
			out.WriteString(fmt.Sprintf(`<h3 style="font-size:%dpx">%s</h3>`, px, text))
		} else {
			out.WriteString("<p>" + text + "</p>")
		}
		size = 0
	}

	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			break
		}
		switch t := tok.(type) {
		case xml.StartElement:
			switch t.Name.Local {
			case "p":
				para.Reset()
				size = 0
			case "t":
				inText = true
			case "rPr":
				if v := atoi(attrVal(t.Attr, "sz")); v > 0 {
					size = v
				}
			case "blip":
				if id := attrValAny(t.Attr, "embed", "id"); id != "" {
					if target, ok := rels[id]; ok {
						if uri := media.uri(slidePath(target)); uri != "" {
							flushPara()
							out.WriteString(`<img class="pv-img" src="` + uri + `" alt="">`)
						}
					}
				}
			}
		case xml.CharData:
			if inText {
				para.WriteString(html.EscapeString(string(t)))
			}
		case xml.EndElement:
			switch t.Name.Local {
			case "t":
				inText = false
			case "p":
				flushPara()
			}
		}
	}
	flushPara()
	return out.String()
}

// slidePath 把 slide 的 rels 目标规整成包内路径（../media/x.png → ppt/media/x.png）。
func slidePath(target string) string {
	target = strings.ReplaceAll(target, "\\", "/")
	for strings.HasPrefix(target, "../") {
		target = strings.TrimPrefix(target, "../")
	}
	target = strings.TrimPrefix(target, "/")
	if strings.HasPrefix(target, "ppt/") {
		return target
	}
	return "ppt/" + target
}

// ------------------------------------------------------------------ ODF

// odfHTML 处理 odt / ods / odp。
//
// 三种文档共用 content.xml，区别只在顶层容器（office:text / office:spreadsheet /
// office:presentation）。这里按元素名判断，不额外分派，少一条分支少一处遗漏。
func odfHTML(raw []byte) (string, error) {
	zr, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		return "", fmt.Errorf("不是有效的 ODF 压缩包")
	}
	files := map[string]*zip.File{}
	for _, f := range zr.File {
		files[f.Name] = f
	}
	content, ok := readZip(files, "content.xml")
	if !ok {
		return "", fmt.Errorf("缺少 content.xml")
	}
	return renderODF(content)
}

func renderODF(data []byte) (string, error) {
	dec := xml.NewDecoder(bytes.NewReader(data))
	dec.Strict = false

	var out strings.Builder
	var para, cell strings.Builder
	inPara := false
	inCell := false
	inTable := false
	cellRepeat := 1
	heading := 0
	var rows [][]string
	var row []string

	flushPara := func() {
		text := strings.TrimSpace(para.String())
		para.Reset()
		if text == "" {
			return
		}
		if inCell {
			if cell.Len() > 0 {
				cell.WriteString("<br>")
			}
			cell.WriteString(text)
			return
		}
		if heading > 0 {
			lv := heading
			if lv > 4 {
				lv = 4
			}
			out.WriteString(fmt.Sprintf("<h%d>%s</h%d>", lv, text, lv))
			heading = 0
			return
		}
		out.WriteString("<p>" + text + "</p>")
	}

	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			switch t.Name.Local {
			case "h":
				heading = atoi(attrVal(t.Attr, "outline-level"))
				if heading == 0 {
					heading = 1
				}
				para.Reset()
				inPara = true
			case "p":
				para.Reset()
				inPara = true
			case "s": // 连续空格
				if c := atoi(attrVal(t.Attr, "c")); c > 0 {
					para.WriteString(strings.Repeat("&nbsp;", c))
				}
			case "line-break":
				para.WriteString("<br>")
			case "tab":
				para.WriteString("&nbsp;&nbsp;&nbsp;&nbsp;")
			case "a": // 超链接：文字本身照常读，链接地址忽略
				if !inPara {
					para.Reset()
				}
			case "table":
				inTable = true
				rows = nil
			case "table-row":
				row = nil
			case "table-cell":
				if inTable {
					inCell = true
					cell.Reset()
					cellRepeat = atoi(attrVal(t.Attr, "number-columns-repeated"))
					if cellRepeat < 1 {
						cellRepeat = 1
					}
				}
			}

		case xml.CharData:
			if inPara {
				para.WriteString(html.EscapeString(string(t)))
			}

		case xml.EndElement:
			switch t.Name.Local {
			case "h", "p":
				inPara = false
				flushPara()
			case "table-cell":
				if inTable {
					inCell = false
					row = append(row, strings.TrimSpace(cell.String()))
					cell.Reset()
					// ODF 用"重复 N 列"压缩连续空格子，展开时只补空位，
					// 否则一张宽表会把后面的内容挤到几十列之外。
					if cellRepeat > 1 && cellRepeat < 60 {
						for k := 1; k < cellRepeat; k++ {
							row = append(row, "")
						}
					}
					cellRepeat = 1
				}
			case "table-row":
				if inTable && len(row) > 0 {
					rows = append(rows, row)
				}
				row = nil
			case "table":
				inTable = false
				writeTable(&out, toCells(rows))
				rows = nil
			}
		}
	}
	flushPara()

	if strings.TrimSpace(out.String()) == "" {
		return `<p class="pv-empty">这个文档里没有可显示的文字。</p>`, nil
	}
	return out.String(), nil
}

// ------------------------------------------------------------------ OFD

// ofdHTML 处理国标版式文档 OFD。
//
// OFD 本质是"压缩包 + 每页一份绘图指令"，文字在 TextCode 里、位置靠
// Boundary 坐标。这里只抽文字与图片，不做绝对定位——版式还原需要完整实现
// 一个渲染器，收益远小于成本。
func ofdHTML(raw []byte) (string, error) {
	zr, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		return "", fmt.Errorf("不是有效的 OFD 压缩包")
	}
	files := map[string]*zip.File{}
	for _, f := range zr.File {
		files[f.Name] = f
	}

	var pages []string
	for name := range files {
		if strings.Contains(name, "/Pages/") && strings.HasSuffix(name, "Content.xml") {
			pages = append(pages, name)
		}
	}
	if len(pages) == 0 {
		return "", fmt.Errorf("除文档里找不到页面内容（可能是加密或签名过的 OFD）")
	}
	sort.Strings(pages)

	var out strings.Builder
	for i, name := range pages {
		if i >= 100 {
			break
		}
		data, ok := readZip(files, name)
		if !ok {
			continue
		}
		text := ofdText(data)
		if strings.TrimSpace(text) == "" {
			continue
		}
		out.WriteString(`<section class="pv-slide"><div class="pv-slide-no">第 ` + strconv.Itoa(i+1) + ` 页</div>`)
		out.WriteString(text)
		out.WriteString(`</section>`)
	}

	if out.Len() == 0 {
		return `<p class="pv-empty">这份 OFD 里没有可提取的文字（可能是扫描件）。</p>`, nil
	}
	return out.String(), nil
}

func ofdText(data []byte) string {
	dec := xml.NewDecoder(bytes.NewReader(data))
	dec.Strict = false
	var out strings.Builder
	inText := false
	lastY := int(0)
	first := true

	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			break
		}
		switch t := tok.(type) {
		case xml.StartElement:
			switch t.Name.Local {
			case "TextCode":
				inText = true
				// Boundary="x y w h"：y 变了就是新的一行。
				if b := attrVal(t.Attr, "Boundary"); b != "" {
					f := strings.Fields(b)
					if len(f) >= 2 {
						if y, err := strconv.Atoi(f[1]); err == nil {
							if !first && y != lastY {
								out.WriteString("<br>")
							}
							lastY, first = y, false
						}
					}
				}
			}
		case xml.CharData:
			if inText {
				out.WriteString(html.EscapeString(string(t)))
			}
		case xml.EndElement:
			if t.Name.Local == "TextCode" {
				inText = false
			}
		}
	}
	return "<p>" + out.String() + "</p>"
}

// ------------------------------------------------------------------ ZIP

// zipListing 把压缩包内容列成表格。
//
// 出差资料包里往往是"一个包好几个模板"，用户点开最想知道的是里面有什么，
// 而不是看到一句"不支持预览"。
func zipListing(raw []byte, name string) (string, error) {
	zr, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		return "", fmt.Errorf("不是有效的压缩包")
	}

	var out strings.Builder
	out.WriteString(fmt.Sprintf(`<p class="pv-empty">%s · %d 个条目</p>`, html.EscapeString(name), len(zr.File)))
	out.WriteString(`<div class="pv-grid"><table class="pv-table"><tr><th>名称</th><th>大小</th></tr>`)

	total := int64(0)
	shown := 0
	for _, f := range zr.File {
		total += int64(f.UncompressedSize64)
		if shown >= 300 {
			continue
		}
		label := html.EscapeString(f.Name)
		size := "—"
		if !f.FileInfo().IsDir() {
			size = humanSize(int64(f.UncompressedSize64))
		} else {
			label += "/"
		}
		out.WriteString("<tr><td>" + label + "</td><td class=\"pv-num\">" + size + "</td></tr>")
		shown++
	}
	if len(zr.File) > shown {
		out.WriteString(fmt.Sprintf(`<tr><td class="pv-more">（还有 %d 个条目未显示）</td><td></td></tr>`, len(zr.File)-shown))
	}
	out.WriteString(`</table></div>`)
	out.WriteString(fmt.Sprintf(`<p class="pv-empty">解压后共 %s</p>`, humanSize(total)))
	return out.String(), nil
}

func humanSize(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KB", float64(n)/(1<<10))
	default:
		return fmt.Sprintf("%d B", n)
	}
}
