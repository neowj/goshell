// Package ptyx 提供跨平台的伪终端会话抽象。
//
// 上层（API 层、SSH 层）只依赖 Session 接口，不关心底层是 Unix 的
// posix pty 还是 Windows 的 ConPTY。两个平台的实现分别在
// pty_unix.go 与 pty_windows.go 中，编译期由构建标签选择。
package ptyx

import "io"

// Config 描述一个本地 shell 会话的启动参数。
type Config struct {
	// Shell 为可执行文件路径。为空时按平台默认值推断。
	Shell string
	// Args 为传给 shell 的参数。为空时按平台默认值推断（通常是登录 shell）。
	Args []string
	// Env 为完整环境变量列表。为空时继承当前进程环境并补充 TERM。
	Env []string
	// Dir 为工作目录。为空时继承当前进程工作目录。
	Dir string
	// Cols/Rows 为初始终端尺寸（字符列数/行数）。
	Cols uint16
	Rows uint16
}

// Session 是一个已启动的终端会话。
type Session interface {
	io.ReadWriteCloser
	// Resize 调整终端尺寸。某些后端失败是良性的，调用方可忽略错误。
	Resize(cols, rows uint16) error
	// Wait 阻塞直到子进程退出，返回退出码。只应调用一次。
	Wait() (int, error)
	// Pid 返回底层进程号，无法获取时返回 0。
	Pid() int
	// Describe 返回后端类型描述，用于日志与界面提示（如 "unix-pty" / "conpty"）。
	Describe() string
}
