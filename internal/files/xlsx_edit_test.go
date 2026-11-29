package files

import (
	"archive/zip"
	"bytes"
	"strings"
	"testing"
)

// 造一个最小 xlsx：一个 sheet，A1 是共享字符串"名称"，B2 是数字 42。
func minimalXLSX(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	entries := map[string]string{
		"xl/workbook.xml":            `<?xml version="1.0"?><workbook xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships"><sheets><sheet name="表1" sheetId="1" r:id="rId1"/></sheets></workbook>`,
		"xl/_rels/workbook.xml.rels": `<?xml version="1.0"?><Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships"><Relationship Id="rId1" Type="worksheet" Target="worksheets/sheet1.xml"/></Relationships>`,
		"xl/sharedStrings.xml":       `<?xml version="1.0"?><sst xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><si><t>名称</t></si></sst>`,
		"xl/worksheets/sheet1.xml": `<?xml version="1.0"?><worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><sheetData>` +
			`<row r="1"><c r="A1" t="s"><v>0</v></c></row>` +
			`<row r="2"><c r="B2"><v>42</v></c></row>` +
			`</sheetData></worksheet>`,
	}
	for name, body := range entries {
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

func sheetXMLOf(t *testing.T, raw []byte) string {
	t.Helper()
	zr, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range zr.File {
		if f.Name == "xl/worksheets/sheet1.xml" {
			rc, _ := f.Open()
			defer rc.Close()
			var b bytes.Buffer
			_, _ = b.ReadFrom(rc)
			return b.String()
		}
	}
	t.Fatal("没有 sheet1.xml")
	return ""
}

func TestPatchXLSXUpdatesExistingCell(t *testing.T) {
	src := minimalXLSX(t)
	out, err := PatchXLSX(src, []CellEdit{{Sheet: "xl/worksheets/sheet1.xml", Ref: "B2", Value: "99"}})
	if err != nil {
		t.Fatal(err)
	}
	xmlStr := sheetXMLOf(t, out)
	if !strings.Contains(xmlStr, `<c r="B2"><v>99</v></c>`) {
		t.Fatalf("B2 应更新为 99，实际：%s", xmlStr)
	}
}

func TestPatchXLSXWritesTextAsInlineString(t *testing.T) {
	src := minimalXLSX(t)
	out, err := PatchXLSX(src, []CellEdit{{Sheet: "xl/worksheets/sheet1.xml", Ref: "A1", Value: "改名 <x>"}})
	if err != nil {
		t.Fatal(err)
	}
	xmlStr := sheetXMLOf(t, out)
	if !strings.Contains(xmlStr, `t="inlineStr"`) || !strings.Contains(xmlStr, "改名 &lt;x&gt;") {
		t.Fatalf("应写成转义后的 inlineStr，实际：%s", xmlStr)
	}
}

func TestPatchXLSXInsertsNewCellInOrder(t *testing.T) {
	src := minimalXLSX(t)
	// A2 应插到 B2 前面，保持列序。
	out, err := PatchXLSX(src, []CellEdit{{Sheet: "xl/worksheets/sheet1.xml", Ref: "A2", Value: "5"}})
	if err != nil {
		t.Fatal(err)
	}
	xmlStr := sheetXMLOf(t, out)
	ai := strings.Index(xmlStr, `r="A2"`)
	bi := strings.Index(xmlStr, `r="B2"`)
	if ai < 0 || bi < 0 || ai > bi {
		t.Fatalf("A2 应插在 B2 之前，实际：%s", xmlStr)
	}
}

func TestPatchXLSXCreatesMissingRow(t *testing.T) {
	src := minimalXLSX(t)
	out, err := PatchXLSX(src, []CellEdit{{Sheet: "xl/worksheets/sheet1.xml", Ref: "C9", Value: "新行"}})
	if err != nil {
		t.Fatal(err)
	}
	xmlStr := sheetXMLOf(t, out)
	if !strings.Contains(xmlStr, `<row r="9"><c r="C9"`) {
		t.Fatalf("应创建第 9 行并放入 C9，实际：%s", xmlStr)
	}
}

func TestPatchXLSXPreservesOtherCells(t *testing.T) {
	src := minimalXLSX(t)
	out, err := PatchXLSX(src, []CellEdit{{Sheet: "xl/worksheets/sheet1.xml", Ref: "B2", Value: "1"}})
	if err != nil {
		t.Fatal(err)
	}
	xmlStr := sheetXMLOf(t, out)
	if !strings.Contains(xmlStr, `r="A1" t="s"`) {
		t.Fatalf("未编辑的 A1 必须原样保留，实际：%s", xmlStr)
	}
}
