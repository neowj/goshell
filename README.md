# goshell

跨平台 SSH 终端与本地 Shell 工作台。Go 单进程 + Wails v3，前端资源编译进二进制，不依赖 Node 运行时或自带浏览器。

## 技术栈

| 层 | 技术 | 用途 |
| --- | --- | --- |
| 桌面框架 | Wails v3.1.0 | WebView 窗口、Go↔前端 RPC、二进制 Stream、资源嵌入 |
| 后端 | Go 1.27.4 | 全部业务逻辑，单进程 |
| 前端 | TypeScript 5 + Vite 5 | 界面与交互 |
| 终端渲染 | xterm.js 5（`@xterm/xterm` + `addon-fit` + `addon-unicode11`） | ANSI 转义、真彩、中文宽度、输入法 |
| 前端运行时 | `@wailsio/runtime` 3 | 调用 Go 方法、收发 Stream 帧 |
| 伪终端 | `creack/pty`（Unix）/ ConPTY（Windows，直接调 kernel32） | 真实交互式 shell |
| SSH | `golang.org/x/crypto/ssh` | 连接、认证、会话复用、连接池、心跳 |
| 文件传输 | `github.com/pkg/sftp` | SFTP 目录浏览、上传、下载 |
| 编码 | `golang.org/x/text` | 旧版 Word 的 GBK / Big5 解码 |
| 持久化 | 标准库 `encoding/json` | 设置、会话档案、传输账本、密钥、片段 |
| 加密 | 标准库 `crypto/aes` + `crypto/cipher` | AES-256-GCM 加密落盘（验证码、命令片段） |
| 更新检查 | 标准库 `net/http` | GitHub Releases API |
| WebView | WKWebView（macOS）/ WebView2（Windows） | 系统自带，不随包分发 |

前后端通信：终端字节走 Wails Stream 的二进制帧（`[kind][sidLen][sid][payload]`，不做 base64），控制指令走 RPC。Stream 不占用 TCP 端口，连接天然属于当前窗口。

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
  secret/               加密存储、系统钥匙串
  updater/              软件更新检查
  clictx/               Kubernetes / AWS 上下文读取与切换
frontend/src/           界面、布局、编辑器、快捷键、自检
tools/                  图标生成、本地 SSH 测试服务端
```

## 功能

### 终端

- **本地 shell 与 SSH 会话**：多标签、多布局（双列 / 三列 / 底部双列 / 双行 / 三行 / 四宫格 / 右侧双行），每秒 5 次以上的输出走背压队列，输入不阻塞读循环
- **连接认证**：自动模式（ssh-agent + `~/.ssh` 默认私钥依次尝试）、手动密码、指定私钥；扫描到的私钥不落盘，仅在连接时读一次
- **会话分组与克隆**：按 `user@host:port` 复用连接池，克隆无需重新认证、不额外占连接
- **断线与重连**：通道级心跳探活，半开连接最迟 25 秒内发现；异常断开按 1/2/4/8/15 秒退避自动重连，主动 `exit` 不触发重连
- **批量执行**：`Ctrl+Shift+M` 广播到多个在线会话，哨兵匹配真实输出与真实退出码，结果按主机分块聚合
- **上下文胶囊**：标题栏常驻 `k8s` / `aws` 上下文，生产环境变红，点击可切换

### SFTP 文件传输

- **两种接入方式**：跟随已有 SSH 会话（复用连接，免重认证）；面板内独立登录（凭据只存内存）
- **登录后自动列出远端主目录**，目录记忆绑定到具体主机，切换会话自动跟随
- **分段并发**：默认 8MB 分块、每任务 4 个 worker（最大 8），每个 worker 独立开 SFTP 通道；支持 4/8/16/32MB 分块
- **断点续传**：逐分块位图持久化到 `transfers.json`，暂停 / 取消 / 重启后进度不丢
- **完整性校验**：传输完成后比对大小与两侧 SHA-256；优先让远端执行 `sha256sum` 计算（只回传摘要），不支持时回退 SFTP 回读
- **安全提交**：先写 `.goshell-part` 临时文件，全部完成且校验通过后再原子改名；0 字节文件同样处理
- **冲突策略与队列**：覆盖 / 跳过 / 重命名，同时最多 2 个任务运行
- **进度反馈**：200ms 推送一次进度、阶段平均速度、ETA、当前文件；完成后自动刷新远端目录
- **清理列表**：一键清理已完成 / 已取消 / 失败记录，暂停与进行中的任务保留

### 文件管理与预览

- **文件树**：懒加载、目录优先、上次目录自动恢复；范围限制在通过面板授权过的目录内
- **内置编辑器**：自动保存（停手 1.2 秒写回，关闭前强制 flush）、语法高亮（YAML / JSON / TOML / INI / Shell）、Markdown 所见即所得与大纲、mtime 与代次双重冲突保护、保留原文件权限
- **文档预览**：docx / doc（RTF 中转，GBK/Big5 解码）/ rtf / xlsx / csv / tsv / pptx / pdf / ofd / zip / 常见图片；不支持的旧版二进制格式给「系统打开」按钮

### 效率工具

- **TOTP 验证器**：RFC 6238，支持 SHA1/256/512、6–8 位、自定义周期，密钥 AES-256-GCM 加密落盘
- **命令片段库**：`Ctrl+Space` / `Ctrl+Shift+P` 唤起，模糊搜索，回车只插入不执行
- **快捷键自定义**：设置 → 终端 → 快捷键，冲突当场拒绝，macOS 上 Cmd 与 Ctrl 等价

### 设置

个性化（内置壁纸 + 本地选图、强调色、遮罩、背景模糊）、终端（字号、字体、光标、默认 shell、快捷键）、关于（版本、数据目录、已信任指纹、软件更新检查）。更新只检查不自动安装，发现新版本跳转 GitHub 下载页。

## 快捷键

| 功能 | 快捷键 |
| --- | --- |
| 新建终端 | `Ctrl+T` |
| 切换终端（按编号直达） | `Ctrl+1` … `Ctrl+9` |
| 切换终端（输入编号） | `Ctrl+G` |
| 下一个终端 | `Ctrl+Tab` |
| 分屏 / 布局菜单 | `Ctrl+Shift+D` / `Ctrl+D` |
| 关闭终端 | `Ctrl+W` |
| 连接主机 | `Ctrl+Shift+K` |
| 打开目录 / 打开文件 | `Ctrl+O` / `Ctrl+E` |
| 命令片段库 | `Ctrl+Space` / `Ctrl+Shift+P` |
| 批量执行 | `Ctrl+Shift+M` |
| 打开设置 | `Ctrl+,` |

## 运行与构建

需要 Go 1.27+、Node.js、Xcode Command Line Tools（macOS）。Wails CLI 与库版本必须一致。

```bash
go install github.com/wailsapp/wails/v3/cmd/wails3@v3.1.0
cd frontend && npm install && cd ..

wails3 dev                          # 开发模式，Vite 热更新
wails3 task darwin:package:dmg      # 构建 + 签名 + dmg
```

安装镜像位于 `release/goshell-<版本>-arm64.dmg`。当前为 ad-hoc 签名，外发时需要对方执行：

```bash
xattr -d com.apple.quarantine "/Applications/goshell.app"
```

## 数据目录

macOS `~/Library/Application Support/GoShell`，Windows `%APPDATA%\GoShell`。密码只在本次连接的内存里保存，不落盘、不进日志。
