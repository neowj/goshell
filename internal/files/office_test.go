package files

import (
	"encoding/base64"
	"strings"
	"testing"
)

// 1x1 透明 PNG，够验证"图片能被内联"这件事。
const tinyPNG = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg=="

func TestCsvPreview(t *testing.T) {
	raw := []byte("\xef\xbb\xbf项目,金额\n差旅,\"1,200\"\n住宿,300\n")
	html, err := csvToHTML(raw, ',')
	if err != nil {
		t.Fatalf("解析失败：%v", err)
	}
	// BOM 必须去掉，否则第一列表头会带一个看不见的字符
	if !strings.Contains(html, "<th class=\"pv-c\">项目</th>") {
		t.Errorf("表头不对：%s", html)
	}
	// 引号里的逗号不能被切开
	if !strings.Contains(html, "1,200") {
		t.Errorf("带引号的字段被切断：%s", html)
	}
	if strings.Count(html, "<tr>") != 3 {
		t.Errorf("行数不对：%s", html)
	}
}

const pptxSlide = `<?xml version="1.0" encoding="UTF-8"?>
<p:sld xmlns:p="http://schemas.openxmlformats.org/presentationml/2006/main"
       xmlns:a="http://schemas.openxmlformats.org/drawingml/2006/main"
       xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships">
  <p:cSld><p:spTree>
    <p:sp><p:txBody>
      <a:p><a:r><a:rPr sz="3200"/><a:t>出差申请</a:t></a:r></a:p>
      <a:p><a:r><a:t>先申请，后出行</a:t></a:r></a:p>
    </p:txBody></p:sp>
    <p:pic><p:blipFill><a:blip r:embed="rId2"/></p:blipFill></p:pic>
  </p:spTree></p:cSld>
</p:sld>`

const pptxRels = `<?xml version="1.0" encoding="UTF-8"?>
<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">
  <Relationship Id="rId2" Type="image" Target="../media/image1.png"/>
</Relationships>`

func TestPptxPreview(t *testing.T) {
	raw := makeZip(t, map[string]string{
		"ppt/slides/slide1.xml":            pptxSlide,
		"ppt/slides/_rels/slide1.xml.rels": pptxRels,
		"ppt/media/image1.png":             string(mustBase64(t, tinyPNG)),
	})

	html, err := pptxHTML(raw)
	if err != nil {
		t.Fatalf("解析失败：%v", err)
	}
	for _, want := range []string{
		`class="pv-slide"`,
		"第 1 页",
		"出差申请",
		"先申请，后出行",
		`class="pv-img"`,
		"data:image/png;base64,",
	} {
		if !strings.Contains(html, want) {
			t.Errorf("缺少片段 %q\n得到：%s", want, html)
		}
	}
	// 大字号标题按 h3 输出
	if !strings.Contains(html, "<h3 style=\"font-size:42px\">出差申请</h3>") {
		t.Errorf("标题字号没有保留：%s", html)
	}
}

const odtContent = `<?xml version="1.0" encoding="UTF-8"?>
<office:document-content
    xmlns:office="urn:oasis:names:tc:opendocument:xmlns:office:1.0"
    xmlns:text="urn:oasis:names:tc:opendocument:xmlns:text:1.0"
    xmlns:table="urn:oasis:names:tc:opendocument:xmlns:table:1.0">
  <office:body><office:text>
    <text:h text:outline-level="1">出差流程</text:h>
    <text:p>先申请，审批通过后订票。</text:p>
    <table:table>
      <table:table-row>
        <table:table-cell><text:p>项目</text:p></table:table-cell>
        <table:table-cell><text:p>金额</text:p></table:table-cell>
      </table:table-row>
      <table:table-row>
        <table:table-cell><text:p>住宿</text:p></table:table-cell>
        <table:table-cell><text:p>300</text:p></table:table-cell>
        <table:table-cell table:number-columns-repeated="2"><text:p></text:p></table:table-cell>
      </table:table-row>
    </table:table>
  </office:text></office:body>
</office:document-content>`

func TestOdtPreview(t *testing.T) {
	raw := makeZip(t, map[string]string{"content.xml": odtContent})
	html, err := odfHTML(raw)
	if err != nil {
		t.Fatalf("解析失败：%v", err)
	}
	for _, want := range []string{"<h1>出差流程</h1>", "先申请，审批通过后订票。", "住宿"} {
		if !strings.Contains(html, want) {
			t.Errorf("缺少片段 %q\n得到：%s", want, html)
		}
	}
	if !strings.Contains(html, `<table class="pv-table">`) {
		t.Errorf("表格没有渲染：%s", html)
	}
	// 重复列要展开成独立单元格，但空单元格不该挤占内容列
	if strings.Count(html, "<td")+strings.Count(html, "<th") < 4 {
		t.Errorf("单元格数量不对：%s", html)
	}
}

func TestZipListing(t *testing.T) {
	raw := makeZip(t, map[string]string{
		"模板/报销单.docx": "x",
		"说明.txt":      "hello",
	})
	html, err := zipListing(raw, "出差资料.zip")
	if err != nil {
		t.Fatalf("解析失败：%v", err)
	}
	if !strings.Contains(html, "报销单.docx") || !strings.Contains(html, "2 个条目") {
		t.Errorf("压缩包列表不对：%s", html)
	}
}

func TestKindOfWPS(t *testing.T) {
	// WPS 专有格式与 Office 老格式必须归到正确的解析分支
	cases := map[string]string{
		"a.wps": "doc", "b.wpt": "doc", "c.dot": "doc",
		"d.et": "xls", "e.ett": "xls",
		"f.dps": "ppt", "g.dpt": "ppt", "h.pps": "ppt",
		"i.pptx": "pptx", "j.ppsx": "pptx",
		"k.odt": "odf", "l.ods": "odf", "m.odp": "odf",
		"n.ofd": "ofd", "o.rtf": "rtf", "p.csv": "csv", "q.zip": "zip",
	}
	for name, want := range cases {
		if got := KindOf(name); got != want {
			t.Errorf("%s → %s，期望 %s", name, got, want)
		}
	}
}

func mustBase64(t *testing.T, s string) []byte {
	t.Helper()
	b, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
