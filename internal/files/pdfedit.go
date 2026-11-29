package files

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/pdfcpu/pdfcpu/pkg/api"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/model"
)

// PDF 编辑：页面级操作（旋转 / 删除页）。
//
// 为什么只做页面级：PDF 没有"段落—行—字"的重排模型，真正改正文文字
// 需要重写内容流与字体子集，现有开源库都做不到可靠。页面操作覆盖了
// 扫描件最常见的问题（方向反了、扫进了空白页、多插了一页），而且可逆——
// 每次写回前都会留一版历史。

// PDFPageCount 返回 PDF 页数；解析失败返回 0（不影响预览）。
func PDFPageCount(path string) int {
	n, err := api.PageCountFile(context.Background(), path)
	if err != nil {
		return 0
	}
	return n
}

// PDFEdit 在 raw 上执行一次页面操作，返回新的 PDF 字节。
//
// action:
//   - rotate-cw / rotate-ccw：所有页面顺时针 / 逆时针 90°
//   - delete：删除第 page 页（1 起）
func PDFEdit(raw []byte, action string, page int) ([]byte, error) {
	dir, err := os.MkdirTemp("", "goshell-pdf-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)

	in := filepath.Join(dir, "in.pdf")
	out := filepath.Join(dir, "out.pdf")
	if err := os.WriteFile(in, raw, 0o600); err != nil {
		return nil, err
	}

	conf := model.NewDefaultConfiguration()
	conf.ValidationMode = model.ValidationRelaxed
	ctx := context.Background()

	switch action {
	case "rotate-cw", "rotate-ccw":
		rot := 90
		if action == "rotate-ccw" {
			rot = -90
		}
		if err := api.RotateFile(ctx, in, out, rot, nil, conf); err != nil {
			return nil, fmt.Errorf("旋转失败：%w", err)
		}
	case "delete":
		if page < 1 {
			return nil, fmt.Errorf("页码无效")
		}
		count, err := api.PageCountFile(ctx, in)
		if err != nil {
			return nil, fmt.Errorf("读取页数失败：%w", err)
		}
		if page > count {
			return nil, fmt.Errorf("页码超出范围（共 %d 页）", count)
		}
		if count <= 1 {
			return nil, fmt.Errorf("只剩一页，不能删除")
		}
		if err := api.RemovePagesFile(ctx, in, out, []string{fmt.Sprint(page)}, conf); err != nil {
			return nil, fmt.Errorf("删除页失败：%w", err)
		}
	default:
		return nil, fmt.Errorf("不支持的操作：%s", action)
	}

	return os.ReadFile(out)
}
