# goshell

跨平台 SSH 终端与本地 Shell 工作台。Go 单进程 + Wails v3，前端资源编译进二进制，不依赖 Node 运行时，也不随包分发浏览器内核。

![goshell 主界面：本地终端与可切换壁纸](docs/screenshots/01-main-terminal.png)

## 为什么做这个

日常运维要在终端、SFTP 客户端、编辑器和验证器之间反复切窗口。goshell 把这几件事收进同一个界面：

- **启动快、单文件**：前端资源编译进二进制，下载即用，不需要 Node 或浏览器内核。
- **不占端口**：终端字节走 Wails Stream 二进制帧（不做 base64），连接天然绑定窗口，同机其它进程连不进来。
- **大文件传输**：SFTP 单任务最高支持 2 TB 上传 / 下载，分块并发、断点续传。
- **一站式**：终端、SFTP、文件编辑与预览、TOTP 验证器都在一个窗口，切标签而非切应用。
- **凭据可控**：密码默认只在内存；勾选「记住密码」才 AES-256-GCM 加密落盘，主密钥优先放系统钥匙串。

## 界面一览

左侧图标栏是功能入口：打开目录、SSH 会话、身份验证器、SFTP；底部是设置。终端区支持多标签与多种分屏布局，标题栏常驻 `k8s` / `aws` 上下文胶囊，右上角是命令片段、批量执行、新建终端和布局切换。

![SSH 会话连接面板：认证方式、密钥选择、「记住密码」与已保存主机](docs/screenshots/02-ssh-connect.png)

## 功能

### 终端

- 本地 shell 与 SSH 会话：多标签、多布局（双列 / 三列 / 四宫格等）；输出走背压队列，输入不阻塞读循环。
- 认证：ssh-agent、默认私钥、密码、指定私钥；按 `user@host:port` 复用连接池，克隆会话免重认证。
- 断线按 1/2/4/8/15 秒退避自动重连，主动 `exit` 不重连；心跳探活 25 秒内发现半开连接。
- 批量执行：广播到多个在线会话，结果按主机分块聚合；标题栏 `k8s` / `aws` 胶囊点击可切换上下文。

### SFTP 文件传输

- 跟随已有 SSH 会话，或面板内独立登录；上次登录主机自动预填，密码由加密库补齐。
- 8 MB 分块并发、断点续传、SHA-256 完整性校验、`.goshell-part` 临时文件加原子提交；覆盖 / 跳过 / 重命名冲突策略，进度与 ETA 实时反馈。

### 文件管理与预览

- 文件树（懒加载、授权目录内浏览）+ 内置编辑器（自动保存、语法高亮、YAML 缩进参考线、Markdown 所见即所得）。
- Excel 单元格可直接改并写回 `.xlsx`；PDF 支持页面旋转与删除。
- docx / xlsx / pptx / pdf / ofd / 图片等格式可预览，不支持的旧版二进制给「系统打开」按钮。

### 效率工具

- TOTP 验证器（RFC 6238，密钥加密落盘）、命令片段库（模糊搜索）。
- 设置：内置壁纸 + 本地选图、强调色、终端字体字号、默认 shell、软件更新检查（只检查不自动安装）。

## 技术栈

| 层 | 技术 |
| --- | --- |
| 桌面 | Wails v3（WKWebView / WebView2） |
| 后端 | Go 1.27+，单进程 |
| 前端 | TypeScript 5 + Vite 5 + xterm.js 5 |
| SSH / SFTP | `golang.org/x/crypto/ssh`、`pkg/sftp` |
| PTY | `creack/pty`（Unix）/ ConPTY（Windows） |
| 加密 | AES-256-GCM，主密钥存系统钥匙串（回退 0600 文件） |

## 运行与构建

构建命令已收敛到 `scripts/build.sh`：

```bash
./scripts/build.sh check   # 检查工具链、版本与权限
./scripts/build.sh setup   # 首次：装 wails3 CLI + 前端依赖
./scripts/build.sh dev     # 开发模式，Vite 热更新
./scripts/build.sh dmg     # 构建 + 签名 + 打包 dmg
./scripts/build.sh clean   # 清理中间产物
```

脚本要求 Go ≥ `go.mod` 中的版本、Node.js/npm、wails3 CLI 与库版本一致，macOS 还需 Xcode Command Line Tools；打包用 ad-hoc 签名，不需要 Developer ID 证书。`dev` / `dmg` 会自动预检，不通过就停下并提示缺什么。`check` 会逐项报告 Go 与 npm 版本、wails3 CLI 与库版本是否匹配、Xcode CLT / codesign 是否可用，以及 `bin/`、`release/`、`frontend/` 的写权限。

版本号从 `build/config.yml` 读取，产物为 `bin/goshell-<版本>-arm64.dmg`，并自动复制到 `release/`。ad-hoc 签名外发时需要：

```bash
xattr -d com.apple.quarantine "/Applications/goshell.app"
```

## 数据目录

macOS `~/Library/Application Support/GoShell`，Windows `%APPDATA%\GoShell`。未勾选「记住密码」时密码只在内存；勾选后写入 `credentials.json`（AES-256-GCM 密文、0600），删除档案会连带清除，明文密码不离开 Go 进程。

## 开源与第三方声明

项目采用 MIT 许可（见 [LICENSE](LICENSE)）。第三方组件按其各自许可证分发，版权归原作者：

| 许可证 | 组件 |
| --- | --- |
| MIT | Wails v3、creack/pty、xterm.js、@wailsio/runtime、Vite |
| Apache-2.0 | pdfcpu、TypeScript |
| BSD-3-Clause | pkg/sftp、x/crypto、x/text |

内置壁纸为本项目提供的示例素材。
