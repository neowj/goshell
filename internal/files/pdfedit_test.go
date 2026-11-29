package files

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// buildPDF 生成一个两页的最小合法 PDF（带正确的 xref 偏移），
// 这样测试不依赖系统里恰好有一份多页文件。
func buildPDF(pages int) []byte {
	objs := []string{
		"<</Type/Catalog/Pages 2 0 R>>",
		"",
	}
	kids := ""
	for i := 0; i < pages; i++ {
		kids += fmt.Sprintf("%d 0 R ", 3+i)
		objs = append(objs, "<</Type/Page/Parent 2 0 R/MediaBox[0 0 300 300]>>")
	}
	objs[1] = fmt.Sprintf("<</Type/Pages/Kids[%s]/Count %d>>", kids, pages)

	var buf bytes.Buffer
	buf.WriteString("%PDF-1.4\n")
	offsets := make([]int, len(objs)+1)
	for i, body := range objs {
		offsets[i+1] = buf.Len()
		fmt.Fprintf(&buf, "%d 0 obj%s endobj\n", i+1, body)
	}
	xref := buf.Len()
	fmt.Fprintf(&buf, "xref\n0 %d\n0000000000 65535 f \n", len(objs)+1)
	for i := 1; i <= len(objs); i++ {
		fmt.Fprintf(&buf, "%010d 00000 n \n", offsets[i])
	}
	fmt.Fprintf(&buf, "trailer<</Size %d/Root 1 0 R>>\nstartxref\n%d\n%%%%EOF\n", len(objs)+1, xref)
	return buf.Bytes()
}

func TestPDFEditSmoke(t *testing.T) {
	raw := buildPDF(2)
	dir := t.TempDir()
	src := filepath.Join(dir, "src.pdf")
	if err := os.WriteFile(src, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	if n := PDFPageCount(src); n != 2 {
		t.Fatalf("生成的两页 PDF 应解析为 2 页，实际 %d", n)
	}

	rot, err := PDFEdit(raw, "rotate-cw", 0)
	if err != nil {
		t.Fatalf("旋转失败：%v", err)
	}
	rotPath := filepath.Join(dir, "rot.pdf")
	if err := os.WriteFile(rotPath, rot, 0o644); err != nil {
		t.Fatal(err)
	}
	if n := PDFPageCount(rotPath); n != 2 {
		t.Fatalf("旋转不应改变页数，实际 %d", n)
	}

	del, err := PDFEdit(raw, "delete", 1)
	if err != nil {
		t.Fatalf("删页失败：%v", err)
	}
	delPath := filepath.Join(dir, "del.pdf")
	if err := os.WriteFile(delPath, del, 0o644); err != nil {
		t.Fatal(err)
	}
	if n := PDFPageCount(delPath); n != 1 {
		t.Fatalf("删一页后应剩 1 页，实际 %d", n)
	}
}
