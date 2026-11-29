package files

import (
	"archive/zip"
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// makeZip 用给定的文件表打一个内存 zip，用来造 Office 样本。
func makeZip(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, body := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

const docxDocument = `<?xml version="1.0" encoding="UTF-8"?>
<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main">
  <w:body>
    <w:p><w:pPr><w:pStyle w:val="Heading1"/></w:pPr><w:r><w:t>项目说明</w:t></w:r></w:p>
    <w:p><w:r><w:t>普通段落</w:t></w:r><w:r><w:rPr><w:b/></w:rPr><w:t>加粗部分</w:t></w:r></w:p>
    <w:tbl>
      <w:tr><w:tc><w:p><w:r><w:t>名称</w:t></w:r></w:p></w:tc><w:tc><w:p><w:r><w:t>数量</w:t></w:r></w:p></w:tc></w:tr>
      <w:tr><w:tc><w:p><w:r><w:t>磁盘</w:t></w:r></w:p></w:tc><w:tc><w:p><w:r><w:t>3</w:t></w:r></w:p></w:tc></w:tr>
    </w:tbl>
    <w:p><w:r><w:t>结尾 &amp; 转义</w:t></w:r></w:p>
  </w:body>
</w:document>`

func TestDocxPreview(t *testing.T) {
	raw := makeZip(t, map[string]string{"word/document.xml": docxDocument})

	html, err := docxHTML(raw)
	if err != nil {
		t.Fatalf("解析失败：%v", err)
	}
	for _, want := range []string{
		"<h1>项目说明</h1>",
		"<strong>加粗部分</strong>",
		`<table class="pv-table">`,
		`<td class="pv-c">磁盘</td>`,
		"结尾 &amp; 转义",
	} {
		if !strings.Contains(html, want) {
			t.Errorf("缺少片段 %q\n得到：%s", want, html)
		}
	}
	// 标题样式不该把 # 之类的标记带出来。
	if strings.Contains(html, "Heading1") {
		t.Errorf("样式名泄漏到正文：%s", html)
	}
}

const xlsxWorkbookDoc = `<?xml version="1.0" encoding="UTF-8"?>
<workbook xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"
          xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships">
  <sheets><sheet name="库存" sheetId="1" r:id="rId1"/></sheets>
</workbook>`

const xlsxRelsDoc = `<?xml version="1.0" encoding="UTF-8"?>
<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">
  <Relationship Id="rId1" Type="worksheet" Target="worksheets/sheet1.xml"/>
</Relationships>`

const xlsxSSTDoc = `<?xml version="1.0" encoding="UTF-8"?>
<sst xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main" count="3" uniqueCount="3">
  <si><t>名称</t></si>
  <si><t>数量</t></si>
  <si><t>磁盘</t></si>
</sst>`

// 注意 A2 有值、B2 空缺、C2 有值：用 r 属性还原列位置。
const xlsxSheetDoc = `<?xml version="1.0" encoding="UTF-8"?>
<worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main">
  <sheetData>
    <row r="1"><c r="A1" t="s"><v>0</v></c><c r="B1" t="s"><v>1</v></c></row>
    <row r="2"><c r="A2" t="s"><v>2</v></c><c r="C2"><v>3</v></c></row>
  </sheetData>
</worksheet>`

func TestXlsxPreview(t *testing.T) {
	raw := makeZip(t, map[string]string{
		"xl/workbook.xml":            xlsxWorkbookDoc,
		"xl/_rels/workbook.xml.rels": xlsxRelsDoc,
		"xl/sharedStrings.xml":       xlsxSSTDoc,
		"xl/worksheets/sheet1.xml":   xlsxSheetDoc,
	})

	html, err := xlsxHTML(raw)
	if err != nil {
		t.Fatalf("解析失败：%v", err)
	}
	for _, want := range []string{
		`<section class="pv-sheet" data-sheet="xl/worksheets/sheet1.xml"><h3>库存</h3>`,
		`<th data-ref="A1">名称</th>`,
		`<td data-ref="A2">磁盘</td>`,
		`<td data-ref="C2" class="pv-num">3</td>`,
	} {
		if !strings.Contains(html, want) {
			t.Errorf("缺少片段 %q\n得到：%s", want, html)
		}
	}
	// 空列必须保留，否则数据会整体左移，看错列比看不清更糟。
	if !strings.Contains(html, `<td data-ref="B2"></td><td data-ref="C2" class="pv-num">3</td>`) {
		t.Errorf("空单元格没有占位：%s", html)
	}
}

func TestPreviewDispatch(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "报告.docx")
	if err := os.WriteFile(path, makeZip(t, map[string]string{"word/document.xml": docxDocument}), 0o644); err != nil {
		t.Fatal(err)
	}

	svc := NewService()
	svc.AddRoot(dir) // 预览与 Read 同一道授权边界，先授权再预览
	pv, err := svc.Preview(path)
	if err != nil {
		t.Fatalf("预览失败：%v", err)
	}
	if pv.Kind != "docx" || pv.Name != "报告.docx" || pv.Dir != dir {
		t.Errorf("预览元信息不对：kind=%s name=%s dir=%s", pv.Kind, pv.Name, pv.Dir)
	}
	if !strings.Contains(pv.HTML, "项目说明") {
		t.Errorf("正文没解析出来")
	}

	// 旧版二进制格式只给说明，不能报错——用户还得能从这里"系统打开"。
	legacy := filepath.Join(dir, "老格式.doc")
	if err := os.WriteFile(legacy, []byte{0xd0, 0xcf, 0x11, 0xe0}, 0o644); err != nil {
		t.Fatal(err)
	}
	// 假 .doc 读不出来时必须给出说明与出路，而不是抛错——用户还得能从
	// 这个面板点「系统打开」。
	pv2, err := svc.Preview(legacy)
	if err != nil {
		t.Fatalf("旧格式不该报错：%v", err)
	}
	if pv2.Kind != "none" || !strings.Contains(pv2.Note, "系统应用打开") {
		t.Errorf("旧格式提示不对：kind=%s note=%s", pv2.Kind, pv2.Note)
	}
}

func TestKindOf(t *testing.T) {
	cases := map[string]string{
		"a.md": "text", "b.PDF": "pdf", "c.docx": "docx", "d.xlsx": "xlsx",
		"e.doc": "doc", "f.xls": "xls", "g.png": "image",
	}
	for name, want := range cases {
		if got := KindOf(name); got != want {
			t.Errorf("%s → %s，期望 %s", name, got, want)
		}
	}
}
