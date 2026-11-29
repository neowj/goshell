//go:build !windows

package ptyx

import (
	"errors"
	"os"
	"os/exec"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/creack/pty"
)

type unixSession struct {
	f      *os.File
	cmd    *exec.Cmd
	waitCh chan int
	once   sync.Once
	// exited 在 cmd.Wait 返回后置位。Close 用它决定还要不要发信号——
	// 子进程已经被回收时，它的 PID 可能已经分给了别人，
	// 这时 kill(-pid) 打的是无关进程组。
	exited atomic.Bool
}

// Start 在 Unix（macOS / Linux）上启动一个 posix pty 会话。
func Start(cfg Config) (Session, error) {
	shell := cfg.Shell
	if shell == "" {
		shell = os.Getenv("SHELL")
	}
	if shell == "" {
		shell = "/bin/zsh"
	}

	args := cfg.Args
	if len(args) == 0 {
		// -l 加载 profile（PATH、环境变量），-i 才是关键：
		// 非交互模式下 zsh 不读 .zshrc、bash 不读 .bashrc，
		// 用户定义的 ll / la 这类别名会全部消失。
		args = []string{"-l", "-i"}
	}

	cmd := exec.Command(shell, args...)
	cmd.Dir = cfg.Dir
	if len(cfg.Env) > 0 {
		cmd.Env = cfg.Env
	} else {
		cmd.Env = append(os.Environ(), "TERM=xterm-256color", "COLORTERM=truecolor")
	}

	cols, rows := cfg.Cols, cfg.Rows
	if cols == 0 {
		cols = 100
	}
	if rows == 0 {
		rows = 30
	}

	f, err := pty.StartWithSize(cmd, &pty.Winsize{Cols: cols, Rows: rows})
	if err != nil {
		return nil, err
	}

	s := &unixSession{f: f, cmd: cmd, waitCh: make(chan int, 1)}
	go func() {
		err := cmd.Wait()
		code := 0
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			if ws, ok := exitErr.Sys().(syscall.WaitStatus); ok {
				code = ws.ExitStatus()
			} else {
				code = exitErr.ExitCode()
			}
		} else if err != nil {
			code = -1
		}
		// 先置标记再发退出码：Close 靠它判断"还该不该发信号"。
		// 直接读 cmd.ProcessState 会和这里的 Wait 抢同一个字段。
		s.exited.Store(true)
		s.waitCh <- code
	}()

	return s, nil
}

func (s *unixSession) Read(p []byte) (int, error)  { return s.f.Read(p) }
func (s *unixSession) Write(p []byte) (int, error) { return s.f.Write(p) }

func (s *unixSession) Resize(cols, rows uint16) error {
	if cols == 0 || rows == 0 {
		return nil
	}
	return pty.Setsize(s.f, &pty.Winsize{Cols: cols, Rows: rows})
}

func (s *unixSession) Wait() (int, error) { return <-s.waitCh, nil }

func (s *unixSession) Pid() int {
	if s.cmd.Process == nil {
		return 0
	}
	return s.cmd.Process.Pid
}

func (s *unixSession) Describe() string { return "unix-pty" }

func (s *unixSession) Close() error {
	var err error
	s.once.Do(func() {
		// pty.Start 会把子进程放进独立会话组，杀整组才能带走 vim/top 等前台进程。
		//
		// 但只在子进程还没被回收时才杀：pump 的收尾顺序是 Read 出错 → Wait（回收）
		// → Close，走到这里 PID 可能早已被系统分配给别的进程，
		// 一个 kill(-PID) 就会误伤无关的进程组。
		if s.cmd.Process != nil && !s.exited.Load() {
			_ = syscall.Kill(-s.cmd.Process.Pid, syscall.SIGTERM)
			// SIGTERM 可能被忽略（trap 了 TERM 的程序、僵死的驱动）：
			// 不升级的话 cmd.Wait 永远不返回，会话永远挂着、goroutine 永远泄漏。
			// 给 500ms 宽限，仍活着就 SIGKILL 收尾。
			deadline := time.Now().Add(500 * time.Millisecond)
			for !s.exited.Load() && time.Now().Before(deadline) {
				time.Sleep(20 * time.Millisecond)
			}
			if !s.exited.Load() {
				_ = syscall.Kill(-s.cmd.Process.Pid, syscall.SIGKILL)
			}
		}
		err = s.f.Close()
	})
	return err
}

// DefaultShell 返回当前平台推荐的默认 shell，供界面展示与设置项回退。
func DefaultShell() (string, []string) {
	shell := os.Getenv("SHELL")
	if shell == "" {
		shell = "/bin/zsh"
	}
	return shell, []string{"-l", "-i"}
}
