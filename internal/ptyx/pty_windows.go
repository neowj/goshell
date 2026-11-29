//go:build windows

package ptyx

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"unsafe"
)

// 这里直接封装 Windows 10 1809+ 的 ConPTY API。
//
// 为什么不用现成的封装库：主流封装（如 aymanbagabas/go-pty）会把模块的
// go 指令抬到 1.25+，强迫使用者升级工具链。这里只用 syscall 调用
// kernel32，保持 go.mod 停在 1.23，本机与 CI 都能直接编译。

var (
	kernel32 = syscall.NewLazyDLL("kernel32.dll")

	procCreatePseudoConsole = kernel32.NewProc("CreatePseudoConsole")
	procResizePseudoConsole = kernel32.NewProc("ResizePseudoConsole")
	procClosePseudoConsole  = kernel32.NewProc("ClosePseudoConsole")
	procCreatePipe          = kernel32.NewProc("CreatePipe")
	procInitAttrList        = kernel32.NewProc("InitializeProcThreadAttributeList")
	procUpdateAttr          = kernel32.NewProc("UpdateProcThreadAttribute")
	procDeleteAttrList      = kernel32.NewProc("DeleteProcThreadAttributeList")
	procCreateProcessW      = kernel32.NewProc("CreateProcessW")
	procWaitForSingleObject = kernel32.NewProc("WaitForSingleObject")
	procGetExitCodeProcess  = kernel32.NewProc("GetExitCodeProcess")
	procTerminateProcess    = kernel32.NewProc("TerminateProcess")
	procCloseHandle         = kernel32.NewProc("CloseHandle")
)

const (
	procThreadAttributePseudoConsole = 0x00020016
	extendedStartupInfoPresent       = 0x00080000
	createUnicodeEnvironment         = 0x00000400
	infinite                         = 0xFFFFFFFF
)

type coord struct {
	X int16
	Y int16
}

type startupInfo struct {
	Cb              uint32
	lpReserved      *uint16
	lpDesktop       *uint16
	lpTitle         *uint16
	dwX             uint32
	dwY             uint32
	dwXSize         uint32
	dwYSize         uint32
	dwXCountChars   uint32
	dwYCountChars   uint32
	dwFillAttribute uint32
	dwFlags         uint32
	wShowWindow     uint16
	cbReserved2     uint16
	lpReserved2     *byte
	hStdInput       syscall.Handle
	hStdOutput      syscall.Handle
	hStdError       syscall.Handle
}

type startupInfoEx struct {
	StartupInfo  startupInfo
	AttributePtr unsafe.Pointer
}

type processInformation struct {
	Process   syscall.Handle
	Thread    syscall.Handle
	ProcessId uint32
	ThreadId  uint32
}

type conptySession struct {
	in     *os.File
	out    *os.File
	pc     syscall.Handle
	proc   syscall.Handle
	pid    int
	waitCh chan int
	once   sync.Once
}

// Start 在 Windows 上启动 ConPTY 会话。
//
// shell 解析顺序：cfg.Shell > NEBULA_SHELL 环境变量 > MSYS2 bash.exe > powershell.exe。
// 也就是说，装了 MSYS2 就自动获得 unix 工具链，没装则退回 PowerShell 仍可用。
func Start(cfg Config) (Session, error) {
	shell, args := resolveShell(cfg)

	cols, rows := cfg.Cols, cfg.Rows
	if cols == 0 {
		cols = 100
	}
	if rows == 0 {
		rows = 30
	}

	// 1. 两对管道：我们写 inputWrite，ConPTY 读 inputRead；ConPTY 写 outputWrite，我们读 outputRead。
	var inputRead, inputWrite, outputRead, outputWrite syscall.Handle
	r1, _, err := procCreatePipe.Call(
		uintptr(unsafe.Pointer(&inputRead)),
		uintptr(unsafe.Pointer(&inputWrite)),
		0, 0,
	)
	if r1 == 0 {
		return nil, os.NewSyscallError("CreatePipe", err)
	}
	r2, _, err := procCreatePipe.Call(
		uintptr(unsafe.Pointer(&outputRead)),
		uintptr(unsafe.Pointer(&outputWrite)),
		0, 0,
	)
	if r2 == 0 {
		syscall.CloseHandle(inputRead)
		syscall.CloseHandle(inputWrite)
		return nil, os.NewSyscallError("CreatePipe", err)
	}

	// 2. 创建伪控制台。
	var pc syscall.Handle
	hr, _, _ := procCreatePseudoConsole.Call(
		uintptr(packCoord(cols, rows)),
		uintptr(inputRead),
		uintptr(outputWrite),
		0,
		uintptr(unsafe.Pointer(&pc)),
	)
	if int32(hr) < 0 {
		closeHandles(inputRead, inputWrite, outputRead, outputWrite)
		return nil, errors.New("CreatePseudoConsole 失败：需要 Windows 10 1809 及以上版本")
	}
	// ConPTY 已复制句柄，这两端可以关掉，否则读端永远等不到 EOF。
	syscall.CloseHandle(inputRead)
	syscall.CloseHandle(outputWrite)

	// 3. 组装 STARTUPINFOEX，把伪控制台挂到子进程上。
	var attrSize uintptr
	if ok, _, err := procInitAttrList.Call(0, 1, 0, uintptr(unsafe.Pointer(&attrSize))); ok == 0 || attrSize == 0 {
		// 尺寸探测失败时 attrSize 为 0，往下 make([]byte, 0) 再取 &attrBuf[0] 会直接 panic。
		cleanup(pc, outputRead, inputWrite)
		return nil, os.NewSyscallError("InitializeProcThreadAttributeList", err)
	}
	attrBuf := make([]byte, attrSize)
	attrList := unsafe.Pointer(&attrBuf[0])
	if ok, _, err := procInitAttrList.Call(
		uintptr(attrList), 1, 0, uintptr(unsafe.Pointer(&attrSize)),
	); ok == 0 {
		cleanup(pc, outputRead, inputWrite)
		return nil, os.NewSyscallError("InitializeProcThreadAttributeList", err)
	}
	defer procDeleteAttrList.Call(uintptr(attrList))

	pcVal := pc
	if ok, _, err := procUpdateAttr.Call(
		uintptr(attrList),
		0,
		procThreadAttributePseudoConsole,
		uintptr(unsafe.Pointer(&pcVal)),
		unsafe.Sizeof(pcVal),
		0, 0,
	); ok == 0 {
		cleanup(pc, outputRead, inputWrite)
		return nil, os.NewSyscallError("UpdateProcThreadAttribute", err)
	}

	var siEx startupInfoEx
	siEx.StartupInfo.Cb = uint32(unsafe.Sizeof(siEx))
	siEx.AttributePtr = attrList

	cmdLine := buildCommandLine(shell, args)
	cmdLinePtr, _ := syscall.UTF16PtrFromString(cmdLine)
	appNamePtr, _ := syscall.UTF16PtrFromString(shell)

	var cwdPtr *uint16
	if cfg.Dir != "" {
		cwdPtr, _ = syscall.UTF16PtrFromString(cfg.Dir)
	}

	var pi processInformation
	flags := uint32(extendedStartupInfoPresent | createUnicodeEnvironment)
	ok, _, err := procCreateProcessW.Call(
		uintptr(unsafe.Pointer(appNamePtr)),
		uintptr(unsafe.Pointer(cmdLinePtr)),
		0, 0,
		1, // 必须继承管道句柄
		uintptr(flags),
		0,
		uintptr(unsafe.Pointer(cwdPtr)),
		uintptr(unsafe.Pointer(&siEx)),
		uintptr(unsafe.Pointer(&pi)),
	)
	if ok == 0 {
		cleanup(pc, outputRead, inputWrite)
		return nil, os.NewSyscallError("CreateProcessW", err)
	}
	syscall.CloseHandle(pi.Thread)

	s := &conptySession{
		in:     os.NewFile(uintptr(inputWrite), "conpty-in"),
		out:    os.NewFile(uintptr(outputRead), "conpty-out"),
		pc:     pc,
		proc:   pi.Process,
		pid:    int(pi.ProcessId),
		waitCh: make(chan int, 1),
	}

	go func() {
		procWaitForSingleObject.Call(uintptr(pi.Process), infinite)
		var code uint32
		if ok, _, _ := procGetExitCodeProcess.Call(uintptr(pi.Process), uintptr(unsafe.Pointer(&code))); ok == 0 {
			code = 1
		}
		// 进程句柄由这里收尾：若 Close 抢先把句柄关了，GetExitCodeProcess
		// 会拿到无效句柄、退出码恒为 0——"永远成功退出"。
		procCloseHandle.Call(uintptr(pi.Process))
		s.waitCh <- int(code)
	}()

	return s, nil
}

func (s *conptySession) Read(p []byte) (int, error)  { return s.out.Read(p) }
func (s *conptySession) Write(p []byte) (int, error) { return s.in.Write(p) }

func (s *conptySession) Resize(cols, rows uint16) error {
	if cols == 0 || rows == 0 {
		return nil
	}
	procResizePseudoConsole.Call(uintptr(s.pc), uintptr(packCoord(cols, rows)))
	return nil
}

func (s *conptySession) Wait() (int, error) { return <-s.waitCh, nil }
func (s *conptySession) Pid() int           { return s.pid }

func (s *conptySession) Describe() string { return "conpty" }

func (s *conptySession) Close() error {
	s.once.Do(func() {
		_ = s.in.Close()
		_ = s.out.Close()
		procClosePseudoConsole.Call(uintptr(s.pc))
		// 进程句柄不在这里关：等待 goroutine 还要用它取退出码，
		// 由它在 Wait 返回后收尾（见 Start 里的注释）。
		procTerminateProcess.Call(uintptr(s.proc), 1)
	})
	return nil
}

func packCoord(cols, rows uint16) uintptr {
	c := coord{X: int16(cols), Y: int16(rows)}
	return uintptr(*(*uint32)(unsafe.Pointer(&c)))
}

func closeHandles(hs ...syscall.Handle) {
	for _, h := range hs {
		syscall.CloseHandle(h)
	}
}

func cleanup(pc syscall.Handle, out, in syscall.Handle) {
	procClosePseudoConsole.Call(uintptr(pc))
	syscall.CloseHandle(out)
	syscall.CloseHandle(in)
}

func buildCommandLine(shell string, args []string) string {
	line := quoteArg(shell)
	for _, a := range args {
		line += " " + quoteArg(a)
	}
	return line
}

func quoteArg(s string) string {
	if s == "" {
		return `""`
	}
	need := false
	for _, r := range s {
		if r == ' ' || r == '\t' || r == '"' {
			need = true
			break
		}
	}
	if !need {
		return s
	}
	return `"` + s + `"`
}

// resolveShell 决定 Windows 上实际启动的命令。
//
// MSYS2 是首选：它带来 bash 语义、unix 工具链（ssh/rsync/git/sed/awk），
// 与远端 Linux 的操作习惯一致。找不到时退回 PowerShell，功能不完整但可用。
func resolveShell(cfg Config) (string, []string) {
	if cfg.Shell != "" {
		if len(cfg.Args) > 0 {
			return cfg.Shell, cfg.Args
		}
		return cfg.Shell, nil
	}

	if env := os.Getenv("NEBULA_SHELL"); env != "" {
		return env, nil
	}

	for _, p := range msysCandidates() {
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p, []string{"-l", "-i"}
		}
	}

	if p, err := exec.LookPath("bash.exe"); err == nil {
		return p, []string{"-l", "-i"}
	}
	if p, err := exec.LookPath("powershell.exe"); err == nil {
		return p, []string{"-NoLogo"}
	}
	return "cmd.exe", nil
}

func msysCandidates() []string {
	var out []string
	for _, root := range []string{`C:\msys64`, `C:\msys32`, `C:\tools\msys64`, `C:\tools\msys2`} {
		out = append(out, filepath.Join(root, "usr", "bin", "bash.exe"))
	}
	if local := os.Getenv("LOCALAPPDATA"); local != "" {
		out = append(out, filepath.Join(local, "Programs", "msys64", "usr", "bin", "bash.exe"))
	}
	return out
}

// DefaultShell 返回 Windows 上推荐的默认 shell，供界面展示。
func DefaultShell() (string, []string) {
	shell, args := resolveShell(Config{})
	return shell, args
}
