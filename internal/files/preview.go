package files

import (
	"archive/zip"
	"bytes"
	"encoding/base64"
	"encoding/xml"
	"errors"
	"fmt"
	"html"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// MaxPreviewSize 是二进制预览（PDF / 图片 / Office 文档）的上限。
//
// 这些内容要经 base64 走一次 JSON，体积会涨三成；再大就该用系统应用打开了。
const MaxPreviewSize = 48 << 20

// 渲染 Office 文档时的保护阈值：一个几万行的表格塞进 DOM 会让界面直接卡死，
// 预览只需要"看得见大致内容"，不需要把整本账搬进来。
const (
	maxSheetRows  = 600
	maxSheetCols  = 40
	maxCellBudget = 12000
	maxSheets     = 8
	maxTableRows  = 500
)

// Preview 是一份只读的可视化内容。
//
// Kind 决定前端怎么渲染：
//
//	pdf / image  用 Data（base64）拼 Blob URL
//	docx / xlsx  HTML 已经由后端生成并转义好，直接插入
//	doc / xls    旧版二进制格式，只给说明与"系统打开"
//	none         解析失败，看 Note
type Preview struct {
	Path string `json:"path"`
	Name string `json:"name"`
	Dir  string `json:"dir"`
	Kind string `json:"kind"`
	MIME string `json:"mime,omitempty"`
	Data string `json:"data,omitempty"`
	HTML string `json:"html,omitempty"`
	Note string `json:"note,omitempty"`
	Size int64  `json:"size"`
	// ModTime 是读取时的修改时间（毫秒），Excel/PDF 写回时用来发现外部修改。
	ModTime int64 `json:"modTime"`
	// Pages 是 PDF 的页数（其它类型为 0）。
	Pages int `json:"pages,omitempty"`
}

// KindOf 判断一个文件该用哪种方式打开。text 表示走内置编辑器。
func KindOf(path string) string {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".pdf":
		return "pdf"

	// OOXML：docx 家族、xlsx 家族、pptx 家族（含 ppsx 放映稿、dotx 模板）
	case ".docx", ".docm", ".dotx", ".dotm":
		return "docx"
	case ".xlsx", ".xlsm", ".xltx", ".xltm":
		return "xlsx"
	case ".pptx", ".pptm", ".ppsx", ".ppsm", ".potx", ".potm":
		return "pptx"

	// Office 97-2003 及 WPS 的对应格式：同一个二进制家族
	case ".doc", ".dot", ".wps", ".wpt":
		return "doc"
	case ".xls", ".xlt", ".et", ".ett":
		return "xls"
	case ".ppt", ".pps", ".pot", ".dps", ".dpt":
		return "ppt"

	case ".odt", ".ott", ".ods", ".ots", ".odp", ".otp":
		return "odf"
	case ".ofd":
		return "ofd"
	case ".rtf":
		return "rtf"
	case ".csv":
		return "csv"
	case ".tsv", ".tab":
		return "tsv"
	case ".zip":
		return "zip"

	case ".png", ".jpg", ".jpeg", ".gif", ".webp", ".bmp", ".ico":
		return "image"
	default:
		return "text"
	}
}

// Preview 生成一个文件的只读视图。
//
// 与 Read 同一道授权边界：只允许"通过面板打开过的文件 / 已授权目录内"的路径。
// 预览分支读的是二进制并整份返回，不设防的话 file.open 就是任意文件
// 读取接口——比文本分支更值得防。
func (s *Service) Preview(path string) (*Preview, error) {
	path = filepath.Clean(path)
	if !s.authorized(path) {
		return nil, errors.New("该文件不在已授权的目录内，请先打开它所在的目录")
	}
	st, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("无法打开 %s：%w", filepath.Base(path), err)
	}
	if st.IsDir() {
		return nil, fmt.Errorf("%s 是目录，不是文件", filepath.Base(path))
	}
	if st.Size() > MaxPreviewSize {
		return nil, fmt.Errorf("文件 %.1f MB，超过预览上限 %d MB，请在系统应用里打开",
			float64(st.Size())/(1<<20), MaxPreviewSize>>20)
	}

	pv := &Preview{
		Path:    path,
		Name:    filepath.Base(path),
		Dir:     filepath.Dir(path),
		Kind:    KindOf(path),
		Size:    st.Size(),
		ModTime: st.ModTime().UnixMilli(),
	}

	switch pv.Kind {
	case "pdf", "image":
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("读取失败：%w", err)
		}
		pv.MIME = mimeOf(path)
		pv.Data = base64.StdEncoding.EncodeToString(raw)
		if pv.Kind == "pdf" {
			pv.Pages = PDFPageCount(path)
			// 可编辑的二进制也建会话基线：整份存储贵，6 小时粒度。
			if s.hist != nil {
				_ = s.hist.Begin(path, raw, true)
			}
		}

	case "docx", "xlsx", "pptx", "odf", "ofd", "rtf", "csv", "tsv", "zip":
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("读取失败：%w", err)
		}
		if pv.Kind == "xlsx" && s.hist != nil {
			_ = s.hist.Begin(path, raw, true)
		}
		body, err := renderByKind(pv.Kind, raw, filepath.Base(path))
		if err != nil {
			// 解析失败不算致命：把原因写在面板里，用户还能"系统打开"。
			pv.Kind = "none"
			pv.Note = "解析失败：" + err.Error() + "。可以用系统应用打开。"
			return pv, nil
		}
		pv.MIME = "text/html"
		pv.HTML = body

	case "doc":
		// Office 97-2003 的 Word：借系统转换器读出来，表格要保住。
		html, err := docToHTML(path)
		if err != nil {
			pv.Kind = "none"
			pv.Note = "这份 .doc 读不出来：" + err.Error() + "。可以用系统应用打开。"
			return pv, nil
		}
		pv.MIME = "text/html"
		pv.HTML = html

	case "xls":
		pv.Note = "Excel 97-2003 / WPS 表格（.xls/.et）是二进制格式，暂不支持内置预览。" +
			"请用系统应用打开，或另存为 .xlsx 后再看。"

	case "ppt":
		pv.Note = "PowerPoint 97-2003 / WPS 演示（.ppt/.dps）是二进制格式，暂不支持内置预览。" +
			"请用系统应用打开，或另存为 .pptx 后再看。"

	default:
		return nil, fmt.Errorf("不支持预览 %s", filepath.Base(path))
	}

	return pv, nil
}

// renderByKind 把各格式的解析器收在一处。
// 新增格式只需要改这里和 KindOf 两行，不用在 Preview 的主流程里加分支。
func renderByKind(kind string, raw []byte, name string) (string, error) {
	switch kind {
	case "docx":
		return docxHTML(raw)
	case "xlsx":
		return xlsxHTML(raw)
	case "pptx":
		return pptxHTML(raw)
	case "odf":
		return odfHTML(raw)
	case "ofd":
		return ofdHTML(raw)
	case "rtf":
		return rtfToHTML(raw)
	case "csv":
		return csvToHTML(raw, ',')
	case "tsv":
		return csvToHTML(raw, '\t')
	case "zip":
		return zipListing(raw, name)
	}
	return "", fmt.Errorf("不支持的类型 %s", kind)
}

func mimeOf(path string) string {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".pdf":
		return "application/pdf"
	case ".png":
		return "image/png"
	case ".gif":
		return "image/gif"
	case ".webp":
		return "image/webp"
	case ".bmp":
		return "image/bmp"
	case ".ico":
		return "image/x-icon"
	default:
		return "image/jpeg"
	}
}

// ------------------------------------------------------------------ docx

// docxMedia 把 word/media/* 转成 data URI，并按总字节数设上限。
//
// 一份带三十张截图的说明书，base64 之后能有 4 MB 以上；全塞进一次 RPC
// 会让预览明显变慢，所以超过预算的图片直接跳过——文字仍然完整。
type docxMedia struct {
	files  map[string]*zip.File
	rels   map[string]string
	urls   map[string]string
	budget int
}

func newDocxMedia(files map[string]*zip.File) *docxMedia {
	m := &docxMedia{
		files:  files,
		rels:   map[string]string{},
		urls:   map[string]string{},
		budget: 16 << 20,
	}
	raw, ok := readZip(files, "word/_rels/document.xml.rels")
	if !ok {
		return m
	}
	var rels xlsxRels // 与 xlsx 的 rels 同构：只有 Id 与 Target 两列
	if err := xml.Unmarshal(raw, &rels); err != nil {
		return m
	}
	for _, r := range rels.Rels {
		m.rels[r.ID] = docxRelPath(r.Target)
	}
	return m
}

func docxRelPath(target string) string {
	target = strings.ReplaceAll(target, "\\", "/")
	switch {
	case strings.HasPrefix(target, "/"):
		return strings.TrimPrefix(target, "/")
	case strings.HasPrefix(target, "word/"):
		return target
	case strings.HasPrefix(target, "../"):
		return strings.TrimPrefix(target, "../")
	default:
		return "word/" + target
	}
}

// uri 返回图片的 data URI；取不到（缺失、超预算、格式不支持）时返回空串。
func (m *docxMedia) uri(id string) string {
	if u, ok := m.urls[id]; ok {
		return u
	}
	m.urls[id] = "" // 占位，同一个 rId 不重复尝试

	path, ok := m.rels[id]
	if !ok || !isWebImage(path) {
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
	m.urls[id] = uri
	return uri
}

// isWebImage 判断 WebView 能不能直接画。emf/wmf 是 Office 的矢量格式，
// WebKit 不认识，硬塞进去只会留一个破图标。
func isWebImage(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".png", ".jpg", ".jpeg", ".gif", ".webp", ".bmp":
		return true
	}
	return false
}

// docxHTML 从 .docx 里取出正文，转成结构化 HTML。
//
// .docx 本质是个 zip，正文在 word/document.xml，图片在 word/media/。
// 这里处理"看得出版式"的部分：段落与对齐、标题、字号、加粗斜体、行距、
// 表格、内嵌图片。字体族、颜色、页边距、分栏一律忽略——预览要的是
// "像不像那份文档"，不是像素级还原。
func docxHTML(raw []byte) (string, error) {
	zr, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		return "", fmt.Errorf("不是有效的 Office 压缩包")
	}

	files := map[string]*zip.File{}
	for _, f := range zr.File {
		files[f.Name] = f
	}
	doc, ok := readZip(files, "word/document.xml")
	if !ok {
		return "", fmt.Errorf("缺少 word/document.xml")
	}
	return renderWordXML(doc, newDocxMedia(files))
}

func readZip(files map[string]*zip.File, name string) ([]byte, bool) {
	f, ok := files[name]
	if !ok {
		return nil, false
	}
	rc, err := f.Open()
	if err != nil {
		return nil, false
	}
	defer func() { _ = rc.Close() }()
	b, err := io.ReadAll(rc)
	if err != nil {
		return nil, false
	}
	return b, true
}

// wordRun 是一个样式一致的文字片段（或一张图）。
type wordRun struct {
	html  string
	plain string // 去掉标签的纯文本，用来判断空白段落
	size  int    // 半磅，0 表示未指定
	bold  bool
	img   bool
}

func renderWordXML(data []byte, media *docxMedia) (string, error) {
	dec := xml.NewDecoder(bytes.NewReader(data))
	// Office 生成的 XML 常有未声明的实体或非标准编码前缀，宽松模式更耐操。
	dec.Strict = false
	dec.CharsetReader = func(_ string, r io.Reader) (io.Reader, error) { return r, nil }

	var out strings.Builder
	var runs []wordRun
	var run strings.Builder
	var cell strings.Builder

	style, align := "", ""
	line := 0
	size := 0
	bold, italic := false, false
	inRun, inText := false, false
	inTable, inCell := false, false
	var rows [][]tableCell
	var row []tableCell
	cellSpan := 1
	blank := 0

	flushRun := func() {
		if run.Len() == 0 {
			return
		}
		text := run.String()
		run.Reset()
		html := text
		if bold {
			html = "<strong>" + html + "</strong>"
		}
		if italic {
			html = "<em>" + html + "</em>"
		}
		runs = append(runs, wordRun{html: html, plain: text, size: size, bold: bold})
	}

	// paraHTML 返回两个值：单元格里用的内联片段，以及正文用的块级 HTML。
	// 表格单元格里再套 <p> 会带进段间距，把表格撑得稀稀拉拉。
	paraHTML := func() (string, string) {
		flushRun()
		var sb strings.Builder
		maxSize := 0
		allBold := true
		hasText := false
		hasImg := false
		for _, r := range runs {
			sb.WriteString(r.html)
			if r.size > maxSize {
				maxSize = r.size
			}
			if r.img {
				hasImg = true
				allBold = false
			} else if strings.TrimSpace(r.plain) != "" {
				hasText = true
				if !r.bold {
					allBold = false
				}
			}
		}
		body := sb.String()
		runs = runs[:0]

		curStyle, curAlign, curLine := style, align, line
		style, align, line = "", "", 0
		size = 0

		if !hasText && !hasImg {
			return "", ""
		}
		_ = hasImg

		tag := "p"
		switch {
		case strings.HasPrefix(curStyle, "Heading"):
			lv := 1
			_, _ = fmt.Sscanf(curStyle, "Heading%d", &lv)
			if lv < 1 {
				lv = 1
			}
			if lv > 4 {
				lv = 4
			}
			tag = fmt.Sprintf("h%d", lv)
		case curStyle == "Title":
			tag = "h1"
		case maxSize >= 56:
			tag = "h1"
		case maxSize >= 40:
			tag = "h2"
		case maxSize >= 28 && allBold:
			tag = "h3"
		case curStyle == "Quote" || strings.HasPrefix(curStyle, "Quote"):
			tag = "blockquote"
		}

		var css []string
		if a := alignCSS(curAlign); a != "" {
			css = append(css, "text-align:"+a)
		}
		if maxSize > 0 {
			px := int(float64(maxSize) * 0.67)
			if px > 44 {
				px = 44
			}
			if px >= 15 {
				css = append(css, fmt.Sprintf("font-size:%dpx", px))
			}
		}
		if curLine > 240 {
			css = append(css, fmt.Sprintf("line-height:%.2f", float64(curLine)/240))
		}

		attr := ""
		if len(css) > 0 {
			attr = ` style="` + strings.Join(css, ";") + `"`
		}
		return body, "<" + tag + attr + ">" + body + "</" + tag + ">"
	}

	flushPara := func() {
		body, html := paraHTML()
		if inCell {
			if strings.TrimSpace(body) != "" {
				cell.WriteString(body)
				cell.WriteString("<br>")
			}
			return
		}
		if html == "" {
			// 连续空段落只留一个间距，否则一份文档开头能空出半屏。
			blank++
			if blank <= 1 {
				out.WriteString(`<p class="pv-gap"></p>`)
			}
			return
		}
		blank = 0
		out.WriteString(html)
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
			case "p":
				runs = runs[:0]
				style, align, line, size = "", "", 0, 0
			case "pStyle":
				style = attrVal(t.Attr, "val")
			case "jc":
				align = attrVal(t.Attr, "val")
			case "spacing":
				if attrVal(t.Attr, "lineRule") == "auto" {
					line = atoi(attrVal(t.Attr, "line"))
				}
			case "r":
				inRun = true
				run.Reset()
				bold, italic = false, false
				size = 0
			case "rPr":
				// 具体属性在子元素里，见下面的 b / i / sz
			case "b":
				if inRun && !attrFalse(t.Attr) {
					bold = true
				}
			case "i":
				if inRun && !attrFalse(t.Attr) {
					italic = true
				}
			case "sz":
				if v := atoi(attrVal(t.Attr, "val")); v > 0 {
					size = v
				}
			case "t":
				inText = true
			case "tab":
				if inRun {
					run.WriteString("&nbsp;&nbsp;&nbsp;&nbsp;")
				}
			case "br", "cr":
				if inRun {
					run.WriteString("<br>")
				}
			case "blip", "imagedata":
				if id := attrValAny(t.Attr, "embed", "id"); id != "" && media != nil {
					if uri := media.uri(id); uri != "" {
						flushRun()
						runs = append(runs, wordRun{
							html: `<img class="pv-img" src="` + uri + `" alt="">`,
							img:  true,
						})
					}
				}
			case "tbl":
				inTable = true
				rows = nil
			case "tr":
				row = nil
			case "gridSpan":
				if v := atoi(attrVal(t.Attr, "val")); v > 1 && v < 60 {
					cellSpan = v
				}
			case "tc":
				if inTable {
					inCell = true
					cell.Reset()
					cellSpan = 1
				}
			}

		case xml.CharData:
			if inText && inRun {
				run.WriteString(html.EscapeString(string(t)))
			}

		case xml.EndElement:
			switch t.Name.Local {
			case "t":
				inText = false
			case "r":
				inRun = false
				flushRun()
			case "p":
				flushPara()
			case "tc":
				if inTable {
					inCell = false
					row = append(row, tableCell{
						html: strings.TrimRight(cell.String(), "<br>"),
						span: cellSpan,
					})
					cell.Reset()
					cellSpan = 1
				}
			case "tr":
				if inTable && len(row) > 0 {
					rows = append(rows, row)
				}
				row = nil
			case "tbl":
				inTable = false
				writeTable(&out, rows)
				rows = nil
			}
		}
	}

	if len(runs) > 0 {
		flushPara()
	}
	if strings.TrimSpace(out.String()) == "" {
		return `<p class="pv-empty">这份文档没有可显示的文本内容。</p>`, nil
	}
	return out.String(), nil
}

func attrVal(attrs []xml.Attr, name string) string {
	for _, a := range attrs {
		if a.Name.Local == name {
			return a.Value
		}
	}
	return ""
}

// attrValAny 依次尝试多个本地名：word 用 r:embed，VML 用 r:id。
func attrValAny(attrs []xml.Attr, names ...string) string {
	for _, n := range names {
		if v := attrVal(attrs, n); v != "" {
			return v
		}
	}
	return ""
}

func atoi(s string) int {
	n, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil {
		return 0
	}
	return n
}

// alignCSS 把 Word 的对齐值翻成 CSS。两端的 justify 在白人眼里没差别，
// 中文排版里却很明显，所以这里保留。
func alignCSS(v string) string {
	switch v {
	case "center":
		return "center"
	case "right", "end":
		return "right"
	case "both", "distribute", "thaiDistribute":
		return "justify"
	case "left", "start":
		return "left"
	}
	return ""
}

func attrFalse(attrs []xml.Attr) bool {
	for _, a := range attrs {
		if a.Name.Local == "val" {
			return a.Value == "0" || a.Value == "false"
		}
	}
	return false
}

// plainWidth 估算单元格的显示宽度（去掉标签后按字符数）。
// 中文表格里的标签与短值几乎都是居中的，长文本左对齐更好读，所以按长度分流。
func plainWidth(cell string) int {
	n := 0
	in := false
	for _, r := range cell {
		switch {
		case r == '<':
			in = true
		case r == '>':
			in = false
		case !in:
			n++
		}
	}
	return n
}

// tableCell 是表格里的一格；span>1 表示横向合并（Word 的 gridSpan）。
type tableCell struct {
	html string
	span int
}

// toCells 把纯文本行转成单元格行，供 CSV / ODF / RTF 这些没有合并信息的格式复用。
func toCells(rows [][]string) [][]tableCell {
	out := make([][]tableCell, 0, len(rows))
	for _, r := range rows {
		line := make([]tableCell, 0, len(r))
		for _, c := range r {
			line = append(line, tableCell{html: c, span: 1})
		}
		out = append(out, line)
	}
	return out
}

func writeTable(out *strings.Builder, rows [][]tableCell) {
	if len(rows) == 0 {
		return
	}
	out.WriteString(`<table class="pv-table">`)
	for i, r := range rows {
		if i >= maxTableRows {
			out.WriteString(`<tr><td class="pv-more">（表格过长，已截断）</td></tr>`)
			break
		}
		tag := "td"
		if i == 0 {
			tag = "th"
		}
		out.WriteString("<tr>")
		for _, c := range r {
			cls := ` class="pv-c"`
			if plainWidth(c.html) > 12 || c.span > 1 {
				cls = ""
			}
			span := ""
			if c.span > 1 {
				span = fmt.Sprintf(` colspan="%d"`, c.span)
			}
			out.WriteString("<" + tag + span + cls + ">" + c.html + "</" + tag + ">")
		}
		out.WriteString("</tr>")
	}
	out.WriteString(`</table>`)
}

// ------------------------------------------------------------------ xlsx

type xlsxWorkbook struct {
	Sheets []struct {
		Name string `xml:"name,attr"`
		RID  string `xml:"id,attr"`
	} `xml:"sheets>sheet"`
}

type xlsxRels struct {
	Rels []struct {
		ID     string `xml:"Id,attr"`
		Target string `xml:"Target,attr"`
	} `xml:"Relationship"`
}

type xlsxSST struct {
	SI []struct {
		T string `xml:"t"`
		R []struct {
			T string `xml:"t"`
		} `xml:"r"`
	} `xml:"si"`
}

type xlsxCell struct {
	Ref  string `xml:"r,attr"`
	Type string `xml:"t,attr"`
	V    string `xml:"v"`
	IS   struct {
		T string `xml:"t"`
		R []struct {
			T string `xml:"t"`
		} `xml:"r"`
	} `xml:"is"`
}

type xlsxRow struct {
	R     int        `xml:"r,attr"`
	Cells []xlsxCell `xml:"c"`
}

type xlsxSheet struct {
	Rows []xlsxRow `xml:"sheetData>row"`
	// 合并单元格：Excel 只在第一个格子放值，其余位置留空。
	// 不还原合并关系，一张申请表会散成几十个空格子。
	Merges []struct {
		Ref string `xml:"ref,attr"`
	} `xml:"mergeCells>mergeCell"`
}

// xlsxHTML 把工作簿的每个工作表渲染成一张表。
//
// 取值规则对齐 Excel 的存储方式：t="s" 是共享字符串索引，t="inlineStr" 内联文本，
// 其余是数字/公式结果。样式（日期格式、千分位、颜色）一律不做——那需要
// 解析 styles.xml 的 numFmt 映射，成本远大于收益。
func xlsxHTML(raw []byte) (string, error) {
	zr, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		return "", fmt.Errorf("不是有效的 Office 压缩包")
	}

	files := map[string]*zip.File{}
	for _, f := range zr.File {
		files[f.Name] = f
	}
	read := func(name string) ([]byte, bool) {
		f, ok := files[name]
		if !ok {
			return nil, false
		}
		rc, err := f.Open()
		if err != nil {
			return nil, false
		}
		defer func() { _ = rc.Close() }()
		b, err := io.ReadAll(rc)
		if err != nil {
			return nil, false
		}
		return b, true
	}

	// 1) 工作表清单
	wbRaw, ok := read("xl/workbook.xml")
	if !ok {
		return "", fmt.Errorf("缺少 xl/workbook.xml")
	}
	var wb xlsxWorkbook
	if err := xml.Unmarshal(wbRaw, &wb); err != nil {
		return "", err
	}

	// 2) rId → 工作表路径
	targets := map[string]string{}
	if relRaw, ok := read("xl/_rels/workbook.xml.rels"); ok {
		var rels xlsxRels
		if err := xml.Unmarshal(relRaw, &rels); err == nil {
			for _, r := range rels.Rels {
				targets[r.ID] = sheetPath(r.Target)
			}
		}
	}

	// 3) 共享字符串
	var sst []string
	if sstRaw, ok := read("xl/sharedStrings.xml"); ok {
		var box xlsxSST
		if err := xml.Unmarshal(sstRaw, &box); err == nil {
			for _, si := range box.SI {
				if si.T != "" {
					sst = append(sst, si.T)
					continue
				}
				var b strings.Builder
				for _, r := range si.R {
					b.WriteString(r.T)
				}
				sst = append(sst, b.String())
			}
		}
	}

	var out strings.Builder
	budget := maxCellBudget
	shown := 0

	for i, sh := range wb.Sheets {
		if i >= maxSheets {
			out.WriteString(`<p class="pv-empty">（工作表过多，只显示前 8 个）</p>`)
			break
		}
		path := targets[sh.RID]
		if path == "" {
			path = fmt.Sprintf("xl/worksheets/sheet%d.xml", i+1)
		}
		sheetRaw, ok := read(path)
		if !ok {
			continue
		}
		var sheet xlsxSheet
		if err := xml.Unmarshal(sheetRaw, &sheet); err != nil {
			continue
		}

		out.WriteString(`<section class="pv-sheet" data-sheet="` + html.EscapeString(path) + `"><h3>` + html.EscapeString(sh.Name) + `</h3>`)
		out.WriteString(`<div class="pv-grid"><table class="pv-table">`)

		// 先把整页摊成网格：Excel 会省略空单元格，也会用 r 属性跳行跳列，
		// 只有落成 (行,列) → 内容 才能正确还原位置与合并关系。
		type gcell struct {
			text  string
			num   bool
			span  int
			rspan int
			skip  bool
		}
		grid := map[[2]int]*gcell{}
		maxRow, maxCol := -1, -1

		for ri, row := range sheet.Rows {
			r := ri
			if row.R > 0 {
				r = row.R - 1
			}
			if r >= maxSheetRows {
				continue
			}
			for _, c := range row.Cells {
				col := colIndex(c.Ref, 0)
				if col >= maxSheetCols {
					continue
				}
				text, isNum := cellText(c, sst)
				grid[[2]int{r, col}] = &gcell{text: text, num: isNum, span: 1, rspan: 1}
				if col > maxCol {
					maxCol = col
				}
			}
			if len(row.Cells) > 0 && r > maxRow {
				maxRow = r
			}
		}

		for _, m := range sheet.Merges {
			parts := strings.Split(m.Ref, ":")
			if len(parts) != 2 {
				continue
			}
			r1, c1 := refRowCol(parts[0])
			r2, c2 := refRowCol(parts[1])
			if r1 < 0 || c1 < 0 || r2 < r1 || c2 < c1 {
				continue
			}
			if r2 >= maxSheetRows || c2 >= maxSheetCols {
				continue
			}
			anchor := grid[[2]int{r1, c1}]
			if anchor == nil {
				anchor = &gcell{span: 1, rspan: 1}
				grid[[2]int{r1, c1}] = anchor
			}
			anchor.span = c2 - c1 + 1
			anchor.rspan = r2 - r1 + 1
			for rr := r1; rr <= r2; rr++ {
				for cc := c1; cc <= c2; cc++ {
					if rr == r1 && cc == c1 {
						continue
					}
					if other, ok := grid[[2]int{rr, cc}]; ok {
						other.skip = true
					} else {
						grid[[2]int{rr, cc}] = &gcell{skip: true}
					}
				}
			}
			if r2 > maxRow {
				maxRow = r2
			}
			if c2 > maxCol {
				maxCol = c2
			}
		}

		// 裁掉四周的空白：表单常从 C5 开始写，前面几行几列是版心留白，
		// 原样渲染会把内容挤到右下角，还要横向滚半天。
		minRow, minCol := maxRow, maxCol
		for key, g := range grid {
			if g.text == "" && g.span <= 1 && g.rspan <= 1 {
				continue
			}
			if key[0] < minRow {
				minRow = key[0]
			}
			if key[1] < minCol {
				minCol = key[1]
			}
		}
		if minRow > maxRow {
			minRow = 0
		}
		if minCol > maxCol {
			minCol = 0
		}

		for r := minRow; r <= maxRow; r++ {
			if budget <= 0 {
				out.WriteString(`<tr><td class="pv-more">（内容过大，已截断）</td></tr>`)
				break
			}
			out.WriteString("<tr>")
			for c := minCol; c <= maxCol; c++ {
				g := grid[[2]int{r, c}]
				ref := colName(c) + strconv.Itoa(r+1)
				if g == nil {
					out.WriteString(`<td data-ref="` + ref + `"></td>`)
					continue
				}
				if g.skip {
					continue
				}
				attrs := ` data-ref="` + ref + `"`
				if g.span > 1 {
					attrs += fmt.Sprintf(` colspan="%d"`, g.span)
				}
				if g.rspan > 1 {
					attrs += fmt.Sprintf(` rowspan="%d"`, g.rspan)
				}
				if g.num {
					attrs += ` class="pv-num"`
				}
				tag := "td"
				if r == minRow {
					tag = "th"
				}
				out.WriteString("<" + tag + attrs + ">" + html.EscapeString(g.text) + "</" + tag + ">")
			}
			out.WriteString("</tr>")
			budget -= maxCol + 1
			shown++
		}

		out.WriteString("</table></div></section>")
	}

	if shown == 0 {
		return `<p class="pv-empty">这个工作簿里没有可显示的数据。</p>`, nil
	}
	return out.String(), nil
}

// sheetPath 把 rels 里的 Target 规整成 zip 内的绝对路径。
func sheetPath(target string) string {
	target = strings.ReplaceAll(target, "\\", "/")
	switch {
	case strings.HasPrefix(target, "/"):
		return strings.TrimPrefix(target, "/")
	case strings.HasPrefix(target, "xl/"):
		return target
	default:
		return "xl/" + target
	}
}

// refRowCol 把 A1 这样的引用拆成 0 起的行列号。
func refRowCol(ref string) (int, int) {
	col := 0
	i := 0
	for i < len(ref) && (ref[i] >= 'A' && ref[i] <= 'Z' || ref[i] >= 'a' && ref[i] <= 'z') {
		c := ref[i]
		if c >= 'a' {
			c -= 'a' - 'A'
		}
		col = col*26 + int(c-'A'+1)
		i++
	}
	if i == 0 {
		return -1, -1
	}
	row, err := strconv.Atoi(ref[i:])
	if err != nil {
		return -1, -1
	}
	return row - 1, col - 1
}

// colName 把 0 起的列号换成 A1 里的列名（0 → A，26 → AA）。
func colName(col int) string {
	name := ""
	for col >= 0 {
		name = string(rune('A'+col%26)) + name
		col = col/26 - 1
	}
	return name
}

// colIndex 把 A1 / BC12 里的列名换成 0 起的列号。
func colIndex(ref string, fallback int) int {
	col := 0
	seen := false
	for _, r := range ref {
		if r >= 'A' && r <= 'Z' {
			col = col*26 + int(r-'A'+1)
			seen = true
			continue
		}
		if r >= 'a' && r <= 'z' {
			col = col*26 + int(r-'a'+1)
			seen = true
			continue
		}
		break
	}
	if !seen {
		return fallback
	}
	return col - 1
}

func cellText(c xlsxCell, sst []string) (string, bool) {
	switch c.Type {
	case "s":
		idx, err := strconv.Atoi(strings.TrimSpace(c.V))
		if err == nil && idx >= 0 && idx < len(sst) {
			return sst[idx], false
		}
		return "", false
	case "inlineStr":
		if c.IS.T != "" {
			return c.IS.T, false
		}
		var b strings.Builder
		for _, r := range c.IS.R {
			b.WriteString(r.T)
		}
		return b.String(), false
	case "b":
		if c.V == "1" {
			return "TRUE", false
		}
		return "FALSE", false
	case "str", "e":
		return c.V, false
	}

	// 数字：去掉浮点尾巴（1.0 → 1），让表格看起来正常。
	if f, err := strconv.ParseFloat(c.V, 64); err == nil {
		if f == float64(int64(f)) && f < 1e15 && f > -1e15 {
			return strconv.FormatInt(int64(f), 10), true
		}
		return strconv.FormatFloat(f, 'f', -1, 64), true
	}
	return c.V, false
}
