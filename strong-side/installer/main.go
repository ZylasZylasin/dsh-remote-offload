package main

// 安装器 UI。两种模式：
//   dsh-remote-setup.exe             → 安装向导
//   dsh-remote-setup.exe /uninstall  → 卸载（也被复制为 dsh-remote-uninstall.exe）

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/lxn/walk"
	. "github.com/lxn/walk/declarative"
	"github.com/lxn/win"
)

var (
	mw          *walk.MainWindow
	detectBox   *walk.TextEdit
	drivesCombo *walk.ComboBox
	installEdit *walk.LineEdit
	dataEdit    *walk.LineEdit
	wsEdit      *walk.LineEdit
	installFree *walk.Label
	dataFree    *walk.Label
	statusLabel *walk.Label
	installBtn  *walk.PushButton
	rescanBtn   *walk.PushButton
	cbStartMenu *walk.CheckBox
	cbDesktop   *walk.CheckBox
	cbAutoStart *walk.CheckBox
	cbLaunch    *walk.CheckBox
)

func main() {
	for _, a := range os.Args[1:] {
		switch strings.ToLower(strings.TrimLeft(a, "/-")) {
		case "uninstall":
			runUninstallUI()
			return
		}
	}
	runSetupUI()
}

// ---------------------------------------------------------------- 安装向导

func runSetupUI() {
	drives := logicalDrives()
	if len(drives) == 0 {
		drives = []string{"C:\\"}
	}
	driveList = drives

	err := MainWindow{
		AssignTo: &mw,
		Title:    fmt.Sprintf("DSH Remote 安装程序 v%s", version),
		MinSize:  Size{Width: 640, Height: 700},
		MaxSize:  Size{Width: 640, Height: 700},
		Layout:   VBox{MarginsZero: false, Margins: Margins{Left: 14, Top: 12, Right: 14, Bottom: 12}},
		Children: []Widget{
			Label{Text: "把 DSH Remote Helper 安装到这台电脑。它会在后台等待局域网里弱机派来的任务，每次执行前都会弹窗等你确认。"},
			Label{Text: "已有安装："},
			TextEdit{AssignTo: &detectBox, ReadOnly: true, MinSize: Size{Height: 56}, MaxSize: Size{Height: 56}, VScroll: true},
			Composite{
				Layout: HBox{},
				Children: []Widget{
					PushButton{AssignTo: &rescanBtn, Text: "重新扫描", OnClicked: rescan},
					PushButton{Text: "一键排列三个目录", OnClicked: autoLayout},
					HSpacer{},
				},
			},

			GroupBox{
				Title:  "程序安装位置",
				Layout: VBox{},
				Children: []Widget{
					Composite{
						Layout: HBox{},
						Children: []Widget{
							Label{Text: "盘符："},
							ComboBox{AssignTo: &drivesCombo, Model: drives, CurrentIndex: 0},
							Label{Text: "文件夹："},
							LineEdit{AssignTo: &installEdit, Text: "", OnTextChanged: func() { refreshSpaceLabels() }},
							PushButton{Text: "浏览…", OnClicked: func() { browseInto(installEdit, "选择安装文件夹", installEdit.Text()) }},
						},
					},
					Label{AssignTo: &installFree, Text: ""},
					Label{Text: "默认装到 C:\\dsh-remote，普通权限即可。选 Program Files 需右键安装器以管理员身份运行。"},
				},
			},

			GroupBox{
				Title:  "数据目录（配置、访问令牌、任务记录、日志）",
				Layout: VBox{},
				Children: []Widget{
					Composite{
						Layout: HBox{},
						Children: []Widget{
							LineEdit{AssignTo: &dataEdit, Text: "", OnTextChanged: func() { refreshSpaceLabels() }},
							PushButton{Text: "浏览…", OnClicked: func() { browseInto(dataEdit, "选择数据目录", dataEdit.Text()) }},
						},
					},
					Label{AssignTo: &dataFree, Text: ""},
					Label{Text: "保持默认（%LOCALAPPDATA%\\dsh-remote）时程序仍是绿色单文件；改到其他盘符会写入 data-dir.txt 标记。"},
				},
			},

			GroupBox{
				Title:  "工作区根目录（弱机工程同步到这里，任务只能读写这个目录）",
				Layout: VBox{},
				Children: []Widget{
					Composite{
						Layout: HBox{},
						Children: []Widget{
							LineEdit{AssignTo: &wsEdit, Text: ""},
							PushButton{Text: "浏览…", OnClicked: func() { browseInto(wsEdit, "选择工作区根目录", wsEdit.Text()) }},
						},
					},
				},
			},

			GroupBox{
				Title:  "附加选项",
				Layout: VBox{},
				Children: []Widget{
					CheckBox{AssignTo: &cbStartMenu, Text: "创建开始菜单快捷方式", Checked: true},
					CheckBox{AssignTo: &cbDesktop, Text: "创建桌面快捷方式"},
					CheckBox{AssignTo: &cbAutoStart, Text: "开机自动启动（写当前用户注册表 Run 键）"},
					CheckBox{AssignTo: &cbLaunch, Text: "安装完成后立即启动", Checked: true},
				},
			},

			VSpacer{},
			Label{AssignTo: &statusLabel, Text: ""},
			Composite{
				Layout: HBox{},
				Children: []Widget{
					HSpacer{},
					PushButton{Text: "退出", OnClicked: func() { mw.Close() }},
					PushButton{AssignTo: &installBtn, Text: "安装", OnClicked: startInstall},
				},
			},
		},
	}.Create()
	if err != nil {
		msgFatal(err)
		return
	}

	drivesCombo.CurrentIndexChanged().Attach(func() { syncDrivePrefix() })
	mw.Closing().Attach(func(canceled *bool, _ walk.CloseReason) {
		// 安装进行中不允许直接关窗：后台协程还要回 UI 线程，关了会崩。
		if installing {
			*canceled = true
		}
	})

	if len(installEdit.Text()) == 0 {
		installEdit.SetText(filepath.Join(strings.TrimSuffix(drives[0], "\\"), appName))
	}
	dataEdit.SetText(defaultDataDir())
	wsEdit.SetText(defaultWorkspace())

	rescan()
	mw.Run()
}

var (
	installing bool
	driveList  []string
	foundList  []Install
)

// rescan 扫描已有安装并预填。有结果时进入升级模式（保留配置与令牌）。
func rescan() {
	foundList = findExistingInstalls()
	found := foundList
	switch {
	case len(found) == 0:
		detectBox.SetText("未检测到已有安装，将进行全新安装（生成新的访问令牌）。")
		installBtn.SetText("安装")
	case len(found) == 1:
		f := found[0]
		detectBox.SetText(fmt.Sprintf(
			"检测到已有安装（%s）：\r\n%s\r\n数据目录：%s。默认保留现有配置与访问令牌（升级模式），改动下方路径后点安装即可原地升级。",
			f.Source, f.Dir, f.DataDir))
		installEdit.SetText(f.Dir)
		dataEdit.SetText(f.DataDir)
		if ws := f.Workspace; ws != "" {
			wsEdit.SetText(ws)
		}
		installBtn.SetText("升级")
	default:
		var b strings.Builder
		fmt.Fprintf(&b, "检测到 %d 处安装：\r\n", len(found))
		for i, f := range found {
			fmt.Fprintf(&b, "%d. %s（%s）\r\n", i+1, f.Dir, f.Source)
		}
		b.WriteString("\r\n已在下方预填第一处，点「升级」原地更新它；要全新安装请把三个路径改成新位置，按钮会自动变回「安装」。")
		detectBox.SetText(b.String())
		installEdit.SetText(found[0].Dir)
		dataEdit.SetText(found[0].DataDir)
		if ws := found[0].Workspace; ws != "" {
			wsEdit.SetText(ws)
		}
		installBtn.SetText("升级")
	}
	refreshSpaceLabels()
}

// isUpgrade 安装路径与检测到的某处已有安装一致才算升级（保留配置与令牌）；
// 用户把路径改到新位置就是全新安装。
func isUpgrade(o InstallOptions) bool {
	for _, f := range foundList {
		if strings.EqualFold(filepath.Clean(f.Dir), filepath.Clean(o.InstallDir)) {
			return true
		}
	}
	return false
}

// syncDrivePrefix 盘符下拉变化时，把安装路径的盘符跟着换（文件夹保留）。
func syncDrivePrefix() {
	i := drivesCombo.CurrentIndex()
	if i < 0 || i >= len(driveList) {
		return
	}
	drive := driveList[i]
	cur := installEdit.Text()
	if cur == "" {
		installEdit.SetText(filepath.Join(strings.TrimSuffix(drive, "\\"), appName))
		return
	}
	rest := ""
	if vol := filepath.VolumeName(cur); vol != "" {
		rest = strings.TrimPrefix(cur[len(vol):], `\`)
	} else {
		rest = strings.TrimPrefix(cur, `\`)
	}
	if rest == "" {
		rest = appName
	}
	installEdit.SetText(filepath.Join(strings.TrimSuffix(drive, "\\"), rest))
	refreshSpaceLabels()
}

func browseInto(edit *walk.LineEdit, title, initial string) {
	if p := pickFolder(title, initial); p != "" {
		edit.SetText(p)
	}
}

// autoLayout 按当前盘符一键填入三个平级子目录，省得用户复制粘贴同一个
// 路径忘了改（这正是"无法安装：三个路径不能相同"最常见的成因）。
// 三个目录互不嵌套，天然满足安全边界。
func autoLayout() {
	drive := "C:\\"
	if i := drivesCombo.CurrentIndex(); i >= 0 && i < len(driveList) {
		drive = driveList[i]
	}
	base := filepath.Join(strings.TrimSuffix(drive, "\\")+string(filepath.Separator), appName)
	installEdit.SetText(filepath.Join(base, "程序"))
	dataEdit.SetText(filepath.Join(base, "数据"))
	wsEdit.SetText(filepath.Join(base, "工作"))
	refreshSpaceLabels()
}

func refreshSpaceLabels() {
	if installFree != nil {
		if free, ok := freeBytes(installEdit.Text()); ok {
			installFree.SetText(fmt.Sprintf("该位置所在磁盘剩余空间：%s", humanSize(free)))
		} else {
			installFree.SetText("")
		}
	}
	if dataFree != nil {
		if free, ok := freeBytes(dataEdit.Text()); ok {
			dataFree.SetText(fmt.Sprintf("该位置所在磁盘剩余空间：%s", humanSize(free)))
		} else {
			dataFree.SetText("")
		}
	}
}

func collectOptions() InstallOptions {
	o := InstallOptions{
		InstallDir: strings.TrimSpace(installEdit.Text()),
		DataDir:    strings.TrimSpace(dataEdit.Text()),
		Workspace:  strings.TrimSpace(wsEdit.Text()),
		StartMenu:  cbStartMenu.Checked(),
		Desktop:    cbDesktop.Checked(),
		AutoStart:  cbAutoStart.Checked(),
		Launch:     cbLaunch.Checked(),
	}
	o.KeepConfig = isUpgrade(o)
	return o
}

func startInstall() {
	o := collectOptions()
	// 三个路径重叠（填成同一个或互相嵌套）是最常见的填错方式。与其弹一段
	// 看不懂的错误让用户自己拆，不如自动摆成三个平级子目录再装。摆完先把
	// 结果写回输入框，让用户看到程序真正装到哪。
	if fixedInstall, fixedData, fixedWorkspace, changed := normalizeLayout(o.InstallDir, o.DataDir, o.Workspace); changed {
		o.InstallDir, o.DataDir, o.Workspace = fixedInstall, fixedData, fixedWorkspace
		o.KeepConfig = isUpgrade(o)
		installEdit.SetText(fixedInstall)
		dataEdit.SetText(fixedData)
		wsEdit.SetText(fixedWorkspace)
		statusLabel.SetText("三个路径有重叠，已自动分开：程序 / 数据 / 工作，正在安装…")
	}
	if errs := validatePaths(o.InstallDir, o.DataDir, o.Workspace); len(errs) > 0 {
		walk.MsgBox(mw, "无法安装", strings.Join(errs, "\n"), walk.MsgBoxIconError)
		return
	}
	installing = true
	installBtn.SetEnabled(false)
	rescanBtn.SetEnabled(false)
	statusLabel.SetText("准备安装…")

	go func() {
		var runErr error
		runErr = doInstall(o, func(s string) {
			mw.Synchronize(func() { statusLabel.SetText(s) })
		})
		installing = false
		mw.Synchronize(func() {
			installBtn.SetEnabled(true)
			rescanBtn.SetEnabled(true)
			if runErr != nil {
				statusLabel.SetText("安装失败：" + runErr.Error())
				walk.MsgBox(mw, "安装失败", runErr.Error(), walk.MsgBoxIconError)
				return
			}
			statusLabel.SetText("安装完成。")
			walk.MsgBox(mw, "安装完成",
				fmt.Sprintf("程序：%s\n数据目录：%s\n工作区：%s\n\n弱机配对：右键托盘图标 → 生成配对码。",
					filepath.Join(o.InstallDir, exeName), o.DataDir, o.Workspace),
				walk.MsgBoxIconInformation)
			mw.Close()
		})
	}()
}

// ---------------------------------------------------------------- 卸载模式

func runUninstallUI() {
	err := MainWindow{
		AssignTo: &mw,
		Title:    "卸载 DSH Remote Helper",
		MinSize:  Size{Width: 420, Height: 120},
		Layout:   VBox{},
		Children: []Widget{
			Label{Text: "正在打开卸载向导…"},
		},
	}.Create()
	if err != nil {
		msgFatal(err)
		return
	}
	go func() {
		code := walk.MsgBox(mw, "卸载 DSH Remote Helper",
			"将停止后台程序、删除程序文件、快捷方式和注册表信息。\n\n确定要卸载吗？",
			walk.MsgBoxYesNo|walk.MsgBoxIconQuestion)
		if code != win.IDYES {
			mw.Synchronize(func() { mw.Close() })
			return
		}
		code = walk.MsgBox(mw, "删除数据目录？",
			"是否同时删除数据目录（config.json 访问令牌、任务记录、日志）？\n\n删除后弱机需要重新配对。工作区里的工程文件无论如何都不会被删。\n\n是 —— 全部删除；否 —— 保留数据目录。",
			walk.MsgBoxYesNo|walk.MsgBoxIconQuestion)
		keepData := code != win.IDYES

		var runErr error
		runErr = doUninstall(func(string) {}, keepData)
		mw.Synchronize(func() {
			if runErr != nil {
				walk.MsgBox(mw, "卸载出错", runErr.Error(), walk.MsgBoxIconError)
			} else if keepData {
				walk.MsgBox(mw, "卸载完成", "程序已删除，数据目录已保留。", walk.MsgBoxIconInformation)
			} else {
				walk.MsgBox(mw, "卸载完成", "程序与数据目录均已删除。", walk.MsgBoxIconInformation)
			}
			mw.Close()
		})
	}()
	mw.Run()
}

func msgFatal(err error) {
	// 连窗口都建不起来（极罕见）：把错误写到临时目录里的文件，别无声退出。
	_ = os.WriteFile(filepath.Join(os.TempDir(), "dsh-setup-error.txt"), []byte(err.Error()), 0o644)
	os.Exit(1)
}
