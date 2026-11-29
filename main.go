// goshell：跨平台 SSH 终端与本地 shell 工作台。
//
// 进程只有一个：Wails 负责窗口与 WebView，Go 直接持有 PTY 和 SSH 会话。
// 界面与后端之间不走端口、不走 token —— 终端字节通过 Wails 的 Stream 通道传输。
package main

import (
	"archive/zip"
	"bytes"
	"embed"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"

	"github.com/wailsapp/wails/v3/pkg/application"

	"goshell/internal/sshx"
	"goshell/internal/store"
	"goshell/internal/terms"
)

//go:embed all:frontend/dist
var assets embed.FS

// revealInFileManager 在系统文件管理器里选中这个文件。
// 编辑器里改的是配置文件，能直接看到它在磁盘上的位置比路径文本更有用。
func revealInFileManager(path string) error {
	switch runtime.GOOS {
	case "darwin":
		return exec.Command("open", "-R", path).Run()
	case "windows":
		return exec.Command("explorer", "/select,", path).Run()
	default:
		return exec.Command("xdg-open", filepath.Dir(path)).Run()
	}
}

// openWithSystemApp 用系统默认应用打开文件。
//
// 旧版 .doc/.xls、加密 PDF、超大文件都不在预览能力之内，
// 与其装作"打不开"，不如让用户一键交给系统。
func openWithSystemApp(path string) error {
	switch runtime.GOOS {
	case "darwin":
		return exec.Command("open", path).Run()
	case "windows":
		return exec.Command("rundll32", "url.dll,FileProtocolHandler", path).Run()
	default:
		return exec.Command("xdg-open", path).Run()
	}
}

// writeSelftestDocs 造两份最小可用的 Office 样本，供自检走过预览链路。
// 只在 GOSHELL_SELFTEST=1 时执行。
func writeSelftestDocs(dir string) error {
	files := map[string]map[string]string{
		"selftest-sample.docx": {
			"word/document.xml": `<?xml version="1.0" encoding="UTF-8"?>
<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:body>
<w:p><w:pPr><w:pStyle w:val="Heading1"/></w:pPr><w:r><w:t>文档自检</w:t></w:r></w:p>
<w:p><w:r><w:t>这是 Word 预览测试。</w:t></w:r></w:p>
</w:body></w:document>`,
		},
		"selftest-sample.xlsx": {
			"xl/workbook.xml": `<?xml version="1.0" encoding="UTF-8"?>
<workbook xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships">
<sheets><sheet name="自检表" sheetId="1" r:id="rId1"/></sheets></workbook>`,
			"xl/_rels/workbook.xml.rels": `<?xml version="1.0" encoding="UTF-8"?>
<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">
<Relationship Id="rId1" Type="worksheet" Target="worksheets/sheet1.xml"/></Relationships>`,
			"xl/sharedStrings.xml": `<?xml version="1.0" encoding="UTF-8"?>
<sst xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><si><t>名称</t></si><si><t>数量</t></si><si><t>磁盘</t></si></sst>`,
			"xl/worksheets/sheet1.xml": `<?xml version="1.0" encoding="UTF-8"?>
<worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><sheetData>
<row r="1"><c r="A1" t="s"><v>0</v></c><c r="B1" t="s"><v>1</v></c></row>
<row r="2"><c r="A2" t="s"><v>2</v></c><c r="B2"><v>42</v></c></row>
</sheetData></worksheet>`,
		},
	}

	// CSV 是纯文本，不能进上面的 zip 表——那是给 Office 文档用的。
	csv := "项目,金额\n差旅,\"1,200\"\n住宿,300\n"
	if err := os.WriteFile(filepath.Join(dir, "selftest-sample.csv"), []byte(csv), 0o644); err != nil {
		return err
	}

	// 一份最小 PDF：只有骨架、没有内容流，够验证"读到字节并拼成 Blob"。
	pdf := "%PDF-1.4\n" +
		"1 0 obj<</Type/Catalog/Pages 2 0 R>>endobj\n" +
		"2 0 obj<</Type/Pages/Kids[3 0 R]/Count 1>>endobj\n" +
		"3 0 obj<</Type/Page/Parent 2 0 R/MediaBox[0 0 300 200]>>endobj\n" +
		"trailer<</Root 1 0 R>>\n%%EOF\n"
	if err := os.WriteFile(filepath.Join(dir, "selftest-sample.pdf"), []byte(pdf), 0o644); err != nil {
		return err
	}

	for name, entries := range files {
		var buf bytes.Buffer
		zw := zip.NewWriter(&buf)
		for entry, body := range entries {
			w, err := zw.Create(entry)
			if err != nil {
				return err
			}
			if _, err := w.Write([]byte(body)); err != nil {
				return err
			}
		}
		if err := zw.Close(); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(dir, name), buf.Bytes(), 0o644); err != nil {
			return err
		}
	}
	return nil
}

// Version 由构建时的 ldflags 覆盖（-X main.Version=...）：
//
//	wails3 build -ldflags "-X main.Version=0.5.0"
//
// 默认值只用于 go run，正式包一定要注入，否则关于页会显示旧版本。
var Version = "0.5.0"

// windowURL 在自检模式下带上标记，让前端跑一遍功能检查。
func windowURL() string {
	if os.Getenv("GOSHELL_SELFTEST") != "" {
		return "/?selftest=1"
	}
	return "/"
}

func main() {
	paths, err := store.Resolve()
	if err != nil {
		log.Fatalf("解析数据目录失败：%v", err)
	}
	st, err := store.Open(paths)
	if err != nil {
		log.Fatalf("打开数据目录失败：%v", err)
	}
	hostKeys, err := sshx.LoadHostKeyStore(paths.HostKeys)
	if err != nil {
		log.Fatalf("加载主机指纹库失败：%v", err)
	}

	srv := terms.New(st, hostKeys, Version)
	defer srv.Shutdown()

	// 自检需要一个"可写的样本文件"来验证编辑器的自动保存。
	// 只有 GOSHELL_SELFTEST=1 时才落这个文件，生产路径不碰任何多余的东西。
	if os.Getenv("GOSHELL_SELFTEST") != "" {
		sample := filepath.Join(paths.Root, "selftest-sample.md")
		body := "# 编辑器自检\n\n- 第一项\n- 第二项\n\n```sh\necho hello\n```\n"
		if err := os.WriteFile(sample, []byte(body), 0o644); err != nil {
			log.Printf("准备自检样本失败：%v", err)
		}
		if err := writeSelftestDocs(paths.Root); err != nil {
			log.Printf("准备 Office 自检样本失败：%v", err)
		}
	}

	app := application.New(application.Options{
		Name:        "goshell",
		Description: "SSH 终端与本地 shell 工作台",
		Assets: application.AssetOptions{
			// 资源服务已经限定在本窗口内，壁纸再挂一层中间件即可，
			// 不需要另起 HTTP 端口或做 token 校验。
			Handler:    application.AssetFileServerFS(assets),
			Middleware: srv.WallpaperHandler,
		},
		Mac: application.MacOptions{
			ApplicationShouldTerminateAfterLastWindowClosed: true,
		},
	})

	// 终端流：一条连接承载所有会话，帧里带 sessionId 做路由。
	app.HandleStream("terminal", srv.ServeStream)

	// 编辑器的"打开文件"必须走原生面板：WebKit 的 file input 只给 File
	// 对象，拿不到真实路径，编辑器也就无法写回原文件。
	// 发布页交给系统默认浏览器：只放行 GitHub 上的 goshell 仓库（见 rpcUpdateOpen）。
	srv.SetOpenURL(app.Browser.OpenURL)

	srv.SetFileHooks(
		func() (string, error) {
			return app.Dialog.OpenFile().
				SetTitle("打开文件").
				CanChooseFiles(true).
				CanChooseDirectories(false).
				PromptForSingleSelection()
		},
		func() (string, error) {
			return app.Dialog.OpenFile().
				SetTitle("打开目录").
				CanChooseFiles(false).
				CanChooseDirectories(true).
				PromptForSingleSelection()
		},
		revealInFileManager,
		openWithSystemApp,
	)

	app.Window.NewWithOptions(application.WebviewWindowOptions{
		// 必须显式命名：不设时 Wails 会生成 "window-1" 之类的名字，
		// 前端 Window.Get('main') 就找不到窗口——最小化/最大化/关闭
		// 三个按钮会全部静默失效。
		Name:            "main",
		Title:           "goshell",
		Width:           1180,
		Height:          720,
		MinWidth:        900,
		MinHeight:       560,
		InitialPosition: application.WindowCentered,
		Frameless:       true,
		BackgroundType:  application.BackgroundTypeTransparent,
		Mac: application.MacWindow{
			// 保留 AppKit 原生圆角，比自己用 CSS 画更贴近系统观感。
			CornerType: application.MacWindowCornerTypeRounded,
		},
		URL: windowURL(),
	})

	if err := app.Run(); err != nil {
		log.Fatalf("应用退出：%v", err)
	}
}
