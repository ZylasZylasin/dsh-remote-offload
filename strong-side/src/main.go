package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/lxn/walk"
)

var (
	mainWindow *walk.MainWindow
	notifyIcon *walk.NotifyIcon
	jobManager *JobManager
	stopCh     = make(chan struct{})
	stopOnce   sync.Once

	procAttachConsole = syscall.NewLazyDLL("kernel32.dll").NewProc("AttachConsole")
)

func notifyError(msg string) {
	logf("ERROR: %s", msg)
	if consoleLive {
		fmt.Fprintln(os.Stderr, msg)
	}
	if notifyIcon == nil {
		return
	}
	// 这个函数会被 HTTP 协程调用，托盘图标只能在 UI 线程上操作
	if mainWindow != nil {
		func() {
			defer func() { _ = recover() }()
			mainWindow.Synchronize(func() { _ = notifyIcon.ShowError("dsh-remote", msg) })
		}()
		return
	}
	_ = notifyIcon.ShowError("dsh-remote", msg)
}

func notifyInfo(title, msg string) {
	if notifyIcon != nil {
		_ = notifyIcon.ShowInfo(title, msg)
	}
}

func copyToClipboard(s string) {
	cmd := exec.Command("cmd", "/c", "clip")
	cmd.Stdin = strings.NewReader(s)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	_ = cmd.Run()
}

func openPath(p string) {
	if strings.TrimSpace(p) == "" {
		notifyError("打开失败：路径为空")
		return
	}
	// 不能给 explorer 加 HideWindow：explorer 是外壳进程，CREATE_NO_WINDOW
	// 会让新起的窗口不可见，表现就是"点了菜单没反应"。
	cmd := exec.Command("explorer", p)
	if err := cmd.Start(); err != nil {
		notifyError(fmt.Sprintf("打开 %s 失败：%v", p, err))
	}
}

func setPermission(p string) {
	cfgUpdate(func(c *Config) { c.Permission = p })
	notifyInfo("dsh-remote", "默认权限已切换为："+permissionLabel(p))
}

func buildMenu() {
	menu := notifyIcon.ContextMenu()

	openWS := walk.NewAction()
	openWS.SetText("打开工作区")
	openWS.Triggered().Attach(func() { openPath(cfgSnapshot().WorkspaceRoot) })
	menu.Actions().Add(openWS)

	openJobs := walk.NewAction()
	openJobs.SetText("打开任务记录")
	openJobs.Triggered().Attach(func() { openPath(jobsDir) })
	menu.Actions().Add(openJobs)

	menu.Actions().Add(walk.NewSeparatorAction())

	pair := walk.NewAction()
	pair.SetText("生成配对码（给弱机用）")
	pair.Triggered().Attach(func() {
		code := newPairCode()
		notifyInfo("配对码", fmt.Sprintf("%s\n5 分钟内有效，在弱机插件里填入即可。", code))
	})
	menu.Actions().Add(pair)

	tokenAction := walk.NewAction()
	tokenAction.SetText("复制访问令牌")
	tokenAction.Triggered().Attach(func() {
		copyToClipboard(cfgSnapshot().Token)
		notifyInfo("dsh-remote", "访问令牌已复制到剪贴板")
	})
	menu.Actions().Add(tokenAction)

	menu.Actions().Add(walk.NewSeparatorAction())

	toolchainAction := walk.NewAction()
	toolchainAction.SetText("查看开发环境")
	toolchainAction.Triggered().Attach(func() {
		rep := getToolchain(true)
		var b strings.Builder
		b.WriteString("已安装：\n")
		for _, t := range rep.Tools {
			if t.Found && t.Key != "winget" {
				v := t.Version
				if v == "" {
					v = "-"
				}
				b.WriteString("  " + t.Label + "  " + v + "\n")
			}
		}
		b.WriteString("\n能不能编：\n")
		for _, k := range []string{"go", "rust", "dotnet", "cpp", "node", "android", "flutter"} {
			mark := "缺"
			if rep.Ready[k] {
				mark = "可以"
			}
			b.WriteString("  " + k + "  " + mark + "\n")
		}
		if len(rep.Missing) > 0 {
			b.WriteString("\n缺什么：\n")
			for _, m := range rep.Missing {
				b.WriteString("  - " + m + "\n")
			}
		}
		walk.MsgBox(mainWindow, "dsh-remote 开发环境", b.String(), walk.MsgBoxIconInformation)
	})
	menu.Actions().Add(toolchainAction)

	clearTrust := walk.NewAction()
	// 菜单是一次性构建的，写死数量会过期；点开时再统计并提示
	clearTrust.SetText("清除编译信任窗口")
	clearTrust.Triggered().Attach(func() {
		n := len(TrustList())
		if n == 0 {
			notifyInfo("dsh-remote", "当前没有处于信任窗口的工程")
			return
		}
		TrustClear()
		notifyInfo("dsh-remote", fmt.Sprintf("已清除 %d 个工程的信任，下次编译会重新弹窗", n))
	})
	menu.Actions().Add(clearTrust)

	menu.Actions().Add(walk.NewSeparatorAction())

	for _, p := range []string{"readonly", "workspace", "full"} {
		mode := p
		a := walk.NewAction()
		a.SetText("默认权限：" + permissionLabel(mode))
		a.SetChecked(cfgSnapshot().Permission == mode)
		a.Triggered().Attach(func() {
			setPermission(mode)
			// 勾选状态要跟着变，否则菜单看起来永远停在启动时那一档
			for i := 0; i < menu.Actions().Len(); i++ {
				if act := menu.Actions().At(i); act != nil {
					_ = act.SetChecked(false)
				}
			}
			_ = a.SetChecked(true)
		})
		menu.Actions().Add(a)
	}

	menu.Actions().Add(walk.NewSeparatorAction())

	// 单任务超时：卡住的进程会永久占着运行位，必须有办法让它自动退场
	timeoutAction := walk.NewAction()
	timeoutAction.SetText("单任务超时：" + timeoutLabel(cfgSnapshot().JobTimeoutMin))
	timeoutAction.Triggered().Attach(func() {
		cur := cfgSnapshot().JobTimeoutMin
		opts := []int{0, 60, 120, 240, 480}
		labels := make([]string, len(opts))
		pick := 0
		for i, m := range opts {
			labels[i] = timeoutLabel(m)
			if m == cur {
				pick = i
			}
		}
		v, ok := promptChoice(mainWindow, "单任务超时",
			"任务超过这个时间还没结束就强制终止（0 = 不限制）。\n"+
				"渲染大场景可以调大，卡死的构建通常几分钟就该结束。", labels, pick)
		if !ok || v < 0 || v >= len(opts) {
			return
		}
		cfgUpdate(func(c *Config) { c.JobTimeoutMin = opts[v] })
		// 菜单是一次性构建的，改完必须回写文案，否则看起来没生效
		_ = timeoutAction.SetText("单任务超时：" + timeoutLabel(opts[v]))
		notifyInfo("dsh-remote", "单任务超时："+timeoutLabel(opts[v]))
	})
	menu.Actions().Add(timeoutAction)

	trustAction := walk.NewAction()
	trustAction.SetText("编译信任窗口：" + trustLabel(cfgSnapshot().TrustWindowMin))
	trustAction.Triggered().Attach(func() {
		cur := cfgSnapshot().TrustWindowMin
		opts := []int{0, 30, 60, 120, 240}
		labels := make([]string, len(opts))
		pick := 0
		for i, m := range opts {
			labels[i] = trustLabel(m)
			if m == cur {
				pick = i
			}
		}
		v, ok := promptChoice(mainWindow, "编译信任窗口",
			"用户点过一次「允许」之后，同一个工程在这段时间内编译不再弹窗。\n"+
				"0 表示每次都问。出现危险命令（删除、格式化、注册表写入）会自动撤销信任。",
			labels, pick)
		if !ok || v < 0 || v >= len(opts) {
			return
		}
		cfgUpdate(func(c *Config) { c.TrustWindowMin = opts[v] })
		_ = trustAction.SetText("编译信任窗口：" + trustLabel(opts[v]))
		notifyInfo("dsh-remote", "编译信任窗口："+trustLabel(opts[v]))
	})
	menu.Actions().Add(trustAction)

	menu.Actions().Add(walk.NewSeparatorAction())

	quitAction := walk.NewAction()
	quitAction.SetText("退出")
	quitAction.Triggered().Attach(func() {
		jobManager.CancelAll()
		stopOnce.Do(func() { close(stopCh) })
		walk.App().Exit(0)
	})
	menu.Actions().Add(quitAction)
}

func tooltipLoop() {
	// 15 秒一次：每次刷新要起几个 PowerShell 采数据，太频繁会白白占 CPU
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-stopCh:
			return
		case <-ticker.C:
			st := getStats()
			state := "空闲"
			if st.Running > 0 {
				state = fmt.Sprintf("运行中 %d", st.Running)
			} else if st.Pending > 0 {
				state = "等待确认"
			}
			txt := fmt.Sprintf("dsh-remote v%s · %s · %s", Version, state, st.Permission)
			func() {
				defer func() { _ = recover() }()
				mainWindow.Synchronize(func() {
					_ = notifyIcon.SetToolTip(txt)
				})
			}()
		}
	}
}

func runGUI() {
	logf("gui: 创建主窗口")
	mw, err := walk.NewMainWindow()
	if err != nil {
		fatalBoot("创建窗口失败：" + err.Error() +
			"\n\n常见原因是系统缺少通用控件库（comctl32.dll）或被安全软件拦截。")
		return
	}
	mainWindow = mw
	mw.SetTitle("dsh-remote")
	mw.Hide()
	logf("gui: 主窗口已创建")

	ni, err := walk.NewNotifyIcon(mw)
	if err != nil {
		fatalBoot("创建托盘图标失败：" + err.Error())
		return
	}
	notifyIcon = ni
	logf("gui: 托盘图标已创建")

	if icon, err := walk.NewIconFromImage(appIcon()); err == nil {
		_ = ni.SetIcon(icon)
	} else {
		logf("gui: 托盘图标绘制失败（继续用默认图标）：%v", err)
	}
	_ = ni.SetToolTip("dsh-remote · 启动中")
	if err := ni.SetVisible(true); err != nil {
		fatalBoot("显示托盘图标失败：" + err.Error())
		return
	}
	logf("gui: 托盘图标已显示")

	buildMenu()

	jobManager.approvalFn = func(j *Job) (string, string, int) {
		// 权限档由 awaitApproval 统一写回（那里持锁），这里只负责弹窗
		return showApproval(mw, j, getStats())
	}

	boot := cfgSnapshot()
	go startHTTP(stopCh, func() {
		// 端口真的监听成功后再说"已启动"：以前是先弹提示再异步监听，
		// 端口被占用时用户看到的是"已启动"，弱机却怎么都连不上。
		notifyInfo("dsh-remote", fmt.Sprintf("dsh-remote v%s 已启动\n端口 %d\n工作区 %s",
			Version, boot.Port, boot.WorkspaceRoot))
	})
	go startBeacon(stopCh)
	go tooltipLoop()

	logf("gui: http:%d udp:%d workspace:%s perm:%s", boot.Port, boot.UDPPort, boot.WorkspaceRoot, boot.Permission)

	logf("gui: 进入消息循环")
	mw.Run()
	logf("gui: 消息循环结束，进程退出")
}

func runHeadless() {
	go startHTTP(stopCh, nil)
	go startBeacon(stopCh)
	boot := cfgSnapshot()
	fmt.Printf("dsh-remote headless\n  port: %d (udp %d)\n  workspace: %s\n  token: %s\n",
		boot.Port, boot.UDPPort, boot.WorkspaceRoot, boot.Token)

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	<-sig
	jobManager.CancelAll()
	stopOnce.Do(func() { close(stopCh) })
	time.Sleep(500 * time.Millisecond)
}

// attachParentConsole 让 GUI 子系统的 exe 从 cmd 启动时也能看到输出。
// 双击运行时父进程是 explorer.exe，AttachConsole 会失败，直接返回。
// 只在 -token / -perf / -headless 这些调试参数下调用。
func attachParentConsole() {
	const attachParentProcess = ^uintptr(0) // ATTACH_PARENT_PROCESS
	if r, _, _ := procAttachConsole.Call(attachParentProcess); r == 0 {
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

func main() {
	headless := flag.Bool("headless", false, "无托盘模式，仅启动服务（调试用）")
	printToken := flag.Bool("token", false, "打印访问令牌后退出")
	printPerf := flag.Bool("perf", false, "打印一次系统状态采集结果后退出")
	consoleMode := flag.Bool("console", false, "同时开一个诊断控制台窗口显示启动日志（双击没反应时用这个）")
	diag := flag.Bool("diag", false, "自检：逐项检查运行环境后退出")
	flag.Parse()

	switch {
	case *consoleMode, *diag:
		allocConsole()
	case *printToken, *printPerf, *headless:
		attachParentConsole()
	}

	logInit()
	logf("=== dsh-remote %s 启动 pid=%d ===", Version, os.Getpid())
	logf("exe=%s", selfPath())
	if logPath != "" {
		logf("日志=%s", logPath)
	}
	if *consoleMode {
		fmt.Println("dsh-remote", Version)
		if logPath != "" {
			fmt.Println("日志文件:", logPath)
		}
	}

	defer guardPanic()

	interactive := !*printToken && !*printPerf && !*headless && !*diag
	if interactive && !acquireSingleInstance() {
		logf("已有实例在运行，本次启动退出")
		messageBox("dsh-remote 已在运行",
			"已经有一个 dsh-remote 在跑了，这次不会重复启动。\n\n"+
				"托盘图标可能被折叠在任务栏右下角的「^」里，点开就能看到。\n"+
				"如果确实找不到图标，用任务管理器结束 dsh-remote.exe 再双击一次。")
		return
	}

	initPaths()
	logf("数据目录=%s", appDir)
	cfg = loadConfig()
	jobManager = NewJobManager()
	jobManager.loadAll()
	logf("配置 port=%d udp=%d perm=%s workspace=%s",
		cfgSnapshot().Port, cfgSnapshot().UDPPort, cfgSnapshot().Permission, cfgSnapshot().WorkspaceRoot)

	switch {
	case *printToken:
		fmt.Println(cfgSnapshot().Token)
		return
	case *diag:
		runDiag()
		return
	case *printPerf:
		st := collectStats(jobManager)
		raw, _ := json.MarshalIndent(st, "", "  ")
		fmt.Println(string(raw))
		return
	case *headless:
		runHeadless()
	default:
		runGUI()
	}
}
