package main

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"syscall"
	"time"
	"unsafe"

	"github.com/lxn/walk"
)

// runDiag 是"双击没反应"时用的自检：把每一项单独跑一遍，失败的那项会
// 明确写出来，并且结果同时在控制台和日志里。
var procRtlGetVersion = syscall.NewLazyDLL("ntdll.dll").NewProc("RtlGetVersion")

type osVersionInfoExW struct {
	Size             uint32
	MajorVersion     uint32
	MinorVersion     uint32
	BuildNumber      uint32
	PlatformID       uint32
	CSDVersion       [128]uint16
	ServicePackMajor uint16
	ServicePackMinor uint16
	SuiteMask        uint16
	ProductType      byte
	Reserved         byte
}

func osVersionString() string {
	var vi osVersionInfoExW
	vi.Size = uint32(unsafe.Sizeof(vi))
	r, _, _ := procRtlGetVersion.Call(uintptr(unsafe.Pointer(&vi)))
	if r != 0 {
		return "未知"
	}
	return fmt.Sprintf("Windows %d.%d build %d", vi.MajorVersion, vi.MinorVersion, vi.BuildNumber)
}

func runDiag() {
	p := func(format string, a ...any) {
		line := fmt.Sprintf(format, a...)
		fmt.Println(line)
		logf("diag: %s", line)
	}

	p("dsh-remote %s 自检", Version)
	p("exe    : %s", selfPath())
	p("系统   : %s", osVersionString())
	if logPath == "" {
		p("日志   : 写不进去（exe 目录、LOCALAPPDATA、TEMP 全都不可写）")
	} else {
		p("日志   : %s", logPath)
	}
	p("数据   : %s", appDir)

	// 端口：能不能监听
	c := cfgSnapshot()
	for _, item := range []struct {
		name string
		addr string
	}{
		{"HTTP 端口", fmt.Sprintf("0.0.0.0:%d", c.Port)},
		{"UDP 端口", fmt.Sprintf("0.0.0.0:%d", c.UDPPort)},
	} {
		network := "tcp"
		if item.name == "UDP 端口" {
			network = "udp"
		}
		ln, err := net.Listen(network, item.addr)
		if err != nil {
			p("%-7s: 占用或不可用（%v）", item.name, err)
			continue
		}
		_ = ln.Close()
		p("%-7s: 可用 %s", item.name, item.addr)
	}

	// 工作区：能不能建目录、写文件
	if err := os.MkdirAll(c.WorkspaceRoot, 0o755); err != nil {
		p("工作区 : 无法创建（%v）", err)
	} else {
		probe := filepath.Join(c.WorkspaceRoot, ".dsh-write-test")
		if err := os.WriteFile(probe, []byte("ok"), 0o644); err != nil {
			p("工作区 : 不可写（%v）", err)
		} else {
			_ = os.Remove(probe)
			p("工作区 : 可写 %s", c.WorkspaceRoot)
		}
	}

	p("托盘   : 尝试创建（4 秒后自动退出）")
	mw, err := walk.NewMainWindow()
	if err != nil {
		p("  失败：创建窗口 —— %v", err)
		return
	}
	mw.Hide()
	ni, err := walk.NewNotifyIcon(mw)
	if err != nil {
		p("  失败：创建托盘图标 —— %v", err)
		return
	}
	if icon, ierr := walk.NewIconFromImage(appIcon()); ierr == nil {
		_ = ni.SetIcon(icon)
	} else {
		p("  提示：图标绘制失败（%v），改用默认图标", ierr)
	}
	_ = ni.SetToolTip("dsh-remote · 自检中")
	if err := ni.SetVisible(true); err != nil {
		p("  失败：显示托盘图标 —— %v", err)
		return
	}
	p("  成功：任务栏右下角应该出现图标（可能在「^」里）")
	_ = ni.ShowInfo("dsh-remote 自检", "托盘正常，4 秒后自动关闭")

	time.AfterFunc(4*time.Second, func() {
		func() {
			defer func() { _ = recover() }()
			walk.App().Exit(0)
		}()
	})
	mw.Run()
	p("自检结束")
}
