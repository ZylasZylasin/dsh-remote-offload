package main

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime/debug"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

// GUI 子系统下没有控制台：任何 panic、任何 os.Exit 都是"双击一下，什么都没发生"。
// 所以这里接管三件事——日志落盘、致命错误弹窗、单实例提示。
var (
	procAllocConsole = kernel32.NewProc("AllocConsole")
	procCreateMutexW = kernel32.NewProc("CreateMutexW")
	procMessageBoxW  = syscall.NewLazyDLL("user32.dll").NewProc("MessageBoxW")

	logMu       sync.Mutex
	logFile     *os.File
	logPath     string
	consoleLive bool
	singleMutex uintptr
	logBytes    int64 // 本次打开日志文件以来累计写入的字节数
)

// logInit 必须尽早调用。优先写到数据目录（安装器指定的位置，用户一眼能找到），
// exe 放在 Program Files 之类只读位置时再退到 exe 同目录、%LOCALAPPDATA% 和临时目录。
func logInit() {
	var candidates []string
	if dir := resolveDataDir(); dir != "" {
		candidates = append(candidates, filepath.Join(dir, "dsh-remote.log"))
	}
	if exe, err := os.Executable(); err == nil {
		if real, err2 := filepath.EvalSymlinks(exe); err2 == nil {
			exe = real
		}
		candidates = append(candidates, filepath.Join(filepath.Dir(exe), "dsh-remote.log"))
	}
	if base := os.Getenv("LOCALAPPDATA"); base != "" {
		candidates = append(candidates, filepath.Join(base, "dsh-remote", "dsh-remote.log"))
	}
	candidates = append(candidates, filepath.Join(os.TempDir(), "dsh-remote.log"))

	for _, p := range candidates {
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
		rotateLog(p)
		f, err := os.OpenFile(p, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			continue
		}
		logFile = f
		logPath = p
		logBytes = 0
		return
	}
}

// rotateLog 在日志超过 4MB 时把它挪到 .1（只保留一份）。
// 这个文件是追加写的，程序常驻几个月也不会自己变小；万一某个错误每秒
// 刷一次，几周就能把系统盘写满，用户只看到"电脑突然很卡、C 盘红了"。
func rotateLog(p string) {
	st, err := os.Stat(p)
	if err != nil || st.Size() < 4<<20 {
		return
	}
	_ = os.Remove(p + ".1")
	_ = os.Rename(p, p+".1")
}

// rotateIfLarge 在运行途中检查日志是否超过上限。rotateLog 只在启动时跑一次，
// 常驻进程里错误刷屏（比如 beacon 每秒重连失败）照样能把盘写满，所以
// logf 每次写入后累计字节数，过了阈值就把当前文件挪走、重新打开。
// 必须在持有 logMu 时调用。
func rotateIfLarge() {
	if logFile == nil || logPath == "" || logBytes < 4<<20 {
		return
	}
	_ = logFile.Close()
	_ = os.Remove(logPath + ".1")
	_ = os.Rename(logPath, logPath+".1")
	f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		// 重开失败（目录被删等）：这次日志丢弃，下次写入还会再试
		logFile = nil
		logBytes = 0
		return
	}
	logFile = f
	logBytes = 0
}

func logf(format string, a ...any) {
	line := time.Now().Format("2006-01-02 15:04:05.000") + "  " + fmt.Sprintf(format, a...)
	logMu.Lock()
	if logFile != nil {
		n, _ := logFile.WriteString(line + "\n")
		logBytes += int64(n) + 1
		_ = logFile.Sync()
		rotateIfLarge()
	}
	live := consoleLive
	logMu.Unlock()
	if live {
		_, _ = fmt.Fprintln(os.Stderr, line)
	}
}

// messageBox 是 GUI 子系统下唯一能让人看见错误的手段。
func messageBox(title, text string) {
	// 按字符截断：按字节切会把中文或 emoji 切成半个字符，
	// 转成 UTF-16 之后弹窗里是一串方块。
	if r := []rune(text); len(r) > 1800 {
		text = string(r[:1800]) + "\n…（完整内容见日志）"
	}
	t, err1 := syscall.UTF16PtrFromString(text)
	c, err2 := syscall.UTF16PtrFromString(title)
	if err1 != nil || err2 != nil {
		return
	}
	const mbIconError = 0x00000010
	const mbTopMost = 0x00040000
	_, _, _ = procMessageBoxW.Call(0,
		uintptr(unsafe.Pointer(t)), uintptr(unsafe.Pointer(c)), mbIconError|mbTopMost)
}

func fatalBoot(msg string) {
	logf("FATAL: %s", msg)
	hint := ""
	if logPath != "" {
		hint = "\n\n日志文件：\n" + logPath
	}
	messageBox("dsh-remote 启动失败", msg+hint)
}

// guardPanic 用 defer 包住 main，把 panic 变成看得见的弹窗。
func guardPanic() {
	if r := recover(); r != nil {
		fatalBoot(fmt.Sprintf("内部错误：%v\n\n%s", r, debug.Stack()))
	}
}

// acquireSingleInstance 用命名互斥量区分"真的没启动"和"已经在跑但图标被折叠"。
// 拿不到句柄（权限问题等）时选择继续启动，不能因为检测失败就不让人用。
func acquireSingleInstance() bool {
	name, err := syscall.UTF16PtrFromString(`Local\dsh-remote-singleton`)
	if err != nil {
		return true
	}
	h, _, callErr := procCreateMutexW.Call(0, 0, uintptr(unsafe.Pointer(name)))
	if h == 0 {
		logf("单实例检测失败（继续启动）：%v", callErr)
		return true
	}
	singleMutex = h
	if errno, ok := callErr.(syscall.Errno); ok && errno == 183 { // ERROR_ALREADY_EXISTS
		return false
	}
	return true
}

func markConsole() {
	logMu.Lock()
	consoleLive = true
	logMu.Unlock()
}

// allocConsole 给 -console 用：GUI 程序自己开一个控制台窗口显示日志。
func allocConsole() {
	if r, _, _ := procAllocConsole.Call(); r == 0 {
		return
	}
	if out, err := os.OpenFile("CONOUT$", os.O_WRONLY, 0); err == nil {
		os.Stdout = out
		os.Stderr = out
		markConsole()
	}
	if in, err := os.OpenFile("CONIN$", os.O_RDONLY, 0); err == nil {
		os.Stdin = in
	}
}

func selfPath() string {
	if exe, err := os.Executable(); err == nil {
		return exe
	}
	return os.Args[0]
}
