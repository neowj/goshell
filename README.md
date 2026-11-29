# goshell

跨平台 SSH 终端与本地 Shell 工作台，一个窗口装下日常运维需要的终端、文件传输、编辑器和效率工具。

Go 单进程 + Wails v3，前端资源编译进二进制。不依赖 Node 运行时，不随包分发浏览器内核，也不需要本地监听端口。

![goshell 主界面：本地终端与可切换壁纸](docs/screenshots/01-main-terminal.png)

---

## 为什么做这个

日常运维要在终端、SFTP 客户端、编辑器和验证器之间反复切窗口。goshell 把这几件事收进同一个界面：终端字节走 Wails Stream 的二进制帧（`[kind][sidLen][sid][payload]`，不做 base64），控制指令走 RPC。Stream 不占用 TCP 端口，天然属于当前窗口；所有会话、连接、传输都由同一个 Go 进程持有。

## 界面一览

左侧竖排图标栏是功能入口：打开目录、SSH 会话、身份验证器、SFTP 文件传输，底部是设置。终端区支持多标签和各种分屏布局，标题栏常驻 `k8s` / `aws` 上下文胶囊，右上角是命令片段、批量执行、新建终端和布局切换。

![SSH 会话连接面板：认证方式、密钥选择、「记住密码」与已保存主机](docs/screenshots/02-ssh-connect.png)

## 功能

### 终端

- **本地 shell 与 SSH 会话**：多标签、多布局（双列 / 三列 / 底部双列 / 双行 / 三行 / 四宫格 / 右侧双行）。输出超过每秒 5 次走背压队列，输入不阻塞读循环。
- **连接认证**：自动模式依次尝试 ssh-agent 与 `~/.ssh` 默认私钥；也支持手动密码、指定私钥。扫描到的私钥不落盘，只在连接时读一次。
- **记住密码（可选）**：连接面板、保存档案时都能勾「记住密码」。勾选后，仅在认证成功时把密码写入加密库；下次从档案点连接或重连会自动补密码，不必重输。取消勾选会删除已存的那一份。密码按 `user@host:port` 索引（端口 22/0、主机名大小写归一），SSH 终端与 SFTP 共用同一份凭据，避免「终端能连、SFTP 还要重输」。前端从不读取明文密码，档案列表只回 `hasPassword` 布尔值。
- **会话分组与克隆**：按 `user@host:port` 复用连接池，克隆无需重新认证、不额外占连接。
- **断线与重连**：通道级心跳探活，半开连接最迟 25 秒内发现；异常断开按 1/2/4/8/15 秒退避自动重连，主动 `exit` 不触发重连。
- **批量执行**：`Ctrl+Shift+M` 广播到多个在线会话，哨兵匹配真实输出与真实退出码，结果按主机分块聚合。
- **上下文胶囊**：标题栏常驻 `k8s` / `aws` 上下文，生产环境变红，点击可切换。

### SFTP 文件传输

- **两种接入方式**：跟随已有 SSH 会话（复用连接，免重认证）；面板内独立登录。独立登录同样支持「记住密码」——勾了进加密库，不勾只在本次连接的内存里。
- **登录后自动列出远端主目录**，目录记忆绑定到具体主机，切换会话自动跟随。
- **记住上次登录的主机**：独立登录的主机信息（不含密码）写入数据目录的 `sftp-last.json`，下次打开面板自动预填，点一下「连接」即可；密码由后端加密库补齐。主机信息不存浏览器 localStorage，清 WebView 缓存也不会丢。
- **分段并发**：默认 8 MB 分块、每任务 4 个 worker（最大 8），每个 worker 独立开 SFTP 通道；支持 4/8/16/32 MB 分块。
- **断点续传**：逐分块位图持久化到 `transfers.json`，暂停 / 取消 / 重启后进度不丢。
- **完整性校验**：完成后比对大小与两侧 SHA-256；优先让远端执行 `sha256sum` 计算（只回传摘要），不支持时回退 SFTP 回读。
- **安全提交**：先写 `.goshell-part` 临时文件，全部完成且校验通过后再原子改名；0 字节文件同样处理。
- **冲突策略与队列**：覆盖 / 跳过 / 重命名，同时最多 2 个任务运行。
- **进度反馈**：200 ms 推送一次进度、阶段平均速度、ETA、当前文件；完成后自动刷新远端目录。
- **清理列表**：一键清理已完成 / 已取消 / 失败记录，暂停与进行中的任务保留。

### 文件管理与预览

- **文件树**：懒加载、目录优先、上次目录自动恢复；范围限制在通过面板授权过的目录内。
- **内置编辑器**：自动保存（停手 1.2 秒写回，关闭前强制 flush）、语法高亮（YAML / JSON / TOML / INI / Shell）、Markdown 所见即所得与大纲、mtime 与代次双重冲突保护、保留原文件权限。
- **文档预览**：docx / doc（RTF 中转，GBK / Big5 解码）/ rtf / xlsx / csv / tsv / pptx / pdf / ofd / zip / 常见图片；不支持的旧版二进制格式给「系统打开」按钮。

### 效率工具

- **TOTP 验证器**：RFC 6238，支持 SHA1 / 256 / 512、6–8 位、自定义周期，密钥 AES-256-GCM 加密落盘。
- **命令片段库**：`Ctrl+Space` / `Ctrl+Shift+P` 唤起，模糊搜索，回车只插入不执行。
- **快捷键自定义**：设置 → 终端 → 快捷键，冲突当场拒绝，macOS 上 Cmd 与 Ctrl 等价。

### 设置

个性化（内置壁纸 + 本地选图、强调色、遮罩、背景模糊）、终端（字号、字体、光标、默认 shell、快捷键）、关于（版本、数据目录、已信任指纹、软件更新检查）。更新只检查不自动安装，发现新版本跳转 GitHub 下载页。

## 快捷键

| 功能 | 快捷键 |
| --- | --- |
| 新建终端 | `Ctrl+T` |
| 切换终端（按编号直达，连按组成任意位数） | `Ctrl+0` … `Ctrl+9` |
| 分屏 / 布局菜单 | `Ctrl+Shift+D` / `Ctrl+D` |
| 关闭终端 | `Ctrl+W` |
| 连接主机 | `Ctrl+Shift+K` |
| 打开目录 / 打开文件 | `Ctrl+O` / `Ctrl+E` |
| 命令片段库 | `Ctrl+Space` / `Ctrl+Shift+P` |
| 批量执行 | `Ctrl+Shift+M` |
| 打开设置 | `Ctrl+,` |

## 技术栈

| 层 | 技术 | 用途 |
| --- | --- | --- |
| 桌面框架 | Wails v3 | WebView 窗口、Go↔前端 RPC、二进制 Stream、资源嵌入 |
| 后端 | Go 1.27+ | 全部业务逻辑，单进程 |
| 前端 | TypeScript 5 + Vite 5 | 界面与交互 |
| 终端渲染 | xterm.js 5（`@xterm/xterm` + `addon-fit` + `addon-unicode11`） | ANSI 转义、真彩、中文宽度、输入法 |
| 前端运行时 | `@wailsio/runtime` 3 | 调用 Go 方法、收发 Stream 帧 |
| 伪终端 | `creack/pty`（Unix）/ ConPTY（Windows，直接调 kernel32） | 真实交互式 shell |
| SSH | `golang.org/x/crypto/ssh` | 连接、认证、会话复用、连接池、心跳 |
| 文件传输 | `github.com/pkg/sftp` | SFTP 目录浏览、上传、下载 |
| 编码 | `golang.org/x/text` | 旧版 Word 的 GBK / Big5 解码 |
| 持久化 | 标准库 `encoding/json` | 设置、会话档案、传输账本、上次登录主机 |
| 加密 | 标准库 `crypto/aes` + `crypto/cipher` | AES-256-GCM 加密落盘（密码库、验证码、命令片段）；主密钥优先存系统钥匙串，回退到 0600 文件 |
| 更新检查 | 标准库 `net/http` | GitHub Releases API |
| WebView | WKWebView（macOS）/ WebView2（Windows） | 系统自带，不随包分发 |

## 项目结构

```
main.go                 窗口创建、资源服务、启动
internal/
  terms/                会话管理、帧协议、RPC 分发、SFTP 处理器
  sshx/                 SSH 客户端、连接池、主机指纹（TOFU）、心跳探活
  ptyx/                 PTY 抽象（Unix creack/pty、Windows ConPTY）
  sftp/                 传输引擎、任务队列、断点续传账本
  files/                文件树、编辑器、文档预览
  store/                JSON 持久化
  otp/                  TOTP 验证码
  snippets/             命令片段库
  creds/                SSH / SFTP 密码库（按 user@host:port 加密存储）
  secret/               加密存储、系统钥匙串
  updater/              软件更新检查
  clictx/               Kubernetes / AWS 上下文读取与切换
frontend/src/           界面、布局、编辑器、快捷键、自检
tools/                  图标生成、本地 SSH 测试服务端
docs/screenshots/       功能截图
```

## 运行与构建

需要 Go 1.27+、Node.js、Xcode Command Line Tools（macOS）。Wails CLI 与库版本必须一致。

```bash
go install github.com/wailsapp/wails/v3/cmd/wails3@v3.1.0
cd frontend && npm install && cd ..

wails3 dev                          # 开发模式，Vite 热更新
wails3 task darwin:package:dmg      # 构建 + 签名 + dmg（macOS）
```

构建产物为 `bin/goshell-<版本>-arm64.dmg`，发布包复制到 `release/`。版本号从 `build/config.yml` 读取。当前为 ad-hoc 签名，外发时需要对方执行：

```bash
xattr -d com.apple.quarantine "/Applications/goshell.app"
```

## 数据目录

macOS `~/Library/Application Support/GoShell`，Windows `%APPDATA%\GoShell`。

**关于密码**：默认不保存——未勾选「记住密码」时，密码只在本次连接的内存里，不落盘、不进日志。勾选后才写入数据目录的 `credentials.json`，内容为 AES-256-GCM 密文、文件权限 0600，主密钥优先放系统钥匙串（Windows 无钥匙串时回退到 0600 文件）。删除档案会一并清掉对应密码；想单独清除某台主机的密码，在保存档案时取消勾选即可。明文密码从不离开 Go 进程，界面只读「有没有密码」的布尔标记。
