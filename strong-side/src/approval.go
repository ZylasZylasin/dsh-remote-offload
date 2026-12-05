package main

import (
	"fmt"
	"image"
	"image/color"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/lxn/walk"
	. "github.com/lxn/walk/declarative"
)

// appIcon draws a simple rounded blue tile with a white dot. Keeping the icon
// in code means the exe stays a single file with no side-car assets.
func appIcon() image.Image {
	const size = 32
	img := image.NewRGBA(image.Rect(0, 0, size, size))
	bg := color.RGBA{0x1f, 0x6f, 0xd1, 0xff}
	fg := color.RGBA{0xff, 0xff, 0xff, 0xff}
	for y := 0; y < size; y++ {
		for x := 0; x < size; x++ {
			inCorner := (x < 6 && y < 6) || (x > 25 && y < 6) || (x < 6 && y > 25) || (x > 25 && y > 25)
			if inCorner {
				img.Set(x, y, color.RGBA{0, 0, 0, 0})
				continue
			}
			img.Set(x, y, bg)
		}
	}
	cx, cy, r := 16.0, 16.0, 6.0
	for y := 0; y < size; y++ {
		for x := 0; x < size; x++ {
			dx, dy := float64(x)-cx, float64(y)-cy
			if dx*dx+dy*dy <= r*r {
				img.Set(x, y, fg)
			}
		}
	}
	return img
}

// permissionLabel maps an internal mode to the text shown in the dialog.
func permissionLabel(p string) string {
	switch p {
	case "readonly":
		return "只读（不允许执行）"
	case "full":
		return "完全放开（不拦截路径）"
	default:
		return "工作区内（推荐）"
	}
}

func permissionIndex(p string) int {
	switch p {
	case "readonly":
		return 0
	case "full":
		return 2
	default:
		return 1
	}
}

func indexPermission(i int) string {
	switch i {
	case 0:
		return "readonly"
	case 2:
		return "full"
	default:
		return "workspace"
	}
}

// sleepWarning returns a human readable line when the current standby timeout
// is short enough to kill a long render.
func sleepWarning(stats Stats) string {
	if stats.SleepACSec <= 0 {
		return ""
	}
	mins := stats.SleepACSec / 60
	if mins >= 240 {
		return ""
	}
	return fmt.Sprintf("注意：本机插电后 %d 分钟无操作会睡眠，长时间渲染可能被中断。本程序不会修改你的电源设置。", mins)
}

// kindLabel 把内部任务类型翻成人话。
func kindLabel(j *Job) string {
	switch j.Kind {
	case "render":
		return "渲染"
	case "build":
		s := "编译 / 构建"
		if j.Target != "" {
			s += "（" + j.Target
			if j.Mode != "" {
				s += " / " + j.Mode
			}
			s += "）"
		}
		return s
	case "provision":
		return "安装编译环境"
	default:
		return "命令执行"
	}
}

// sensitiveEnvKey 判断环境变量名是否敏感：弹窗展示时把它的值换成 ***，
// 避免签名密码一类直接显示在屏幕上（值本身仍会照常注入任务进程）。
func sensitiveEnvKey(k string) bool {
	lower := strings.ToLower(k)
	for _, needle := range []string{"password", "passwd", "secret", "token", "key", "凭据"} {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}

// approvalDecision 是一次审批的答复。用带缓冲 channel 交付，彻底和"窗口
// 能不能正常关闭"解耦：只要用户点了按钮/超时，答复就一定送得到，任务就能
// 继续往下走，不再依赖 dlg.Run() 这个脆弱的 modal 循环退出。
type approvalDecision struct {
	decision string // approved / rejected / expired
	perm     string
	trust    int
}

// hideApproval 只做"从屏幕上消失"，不触发 walk 的关闭链。
//
// 关键教训：无论 dlg.Close(0)（同步 SendMessage WM_CLOSE）还是 PostMessage
// WM_CLOSE，最终都会进 FormBase.WndProc 的 WM_CLOSE 分支 —— 那里先
// SetWindowPos(owner, SWP_SHOWWINDOW) 把空主窗口显示成白底，再 fb.close()
// → Dispose() 递归销毁整棵子控件树。只要其中一个控件在销毁时卡住/panic，
// wb.hWnd 就归不了零，mainLoop 的 `for fb.hWnd != 0` 永远不退出 —— 表现
// 就是：倒计时停了、白窗露出来了、但对话框不消失。
//
// SetVisible(false) 走的是 ShowWindow(SW_HIDE)，既不发 WM_CLOSE、也不
// Dispose，窗口立刻从屏幕消失，且不会显示 owner。这正是我们要的。
func hideApproval(dlg *walk.Dialog) {
	if dlg == nil {
		return
	}
	defer func() { _ = recover() }()
	dlg.SetVisible(false)
}

// showApproval blocks the calling goroutine until the user answers. It must be
// called from a goroutine that is safe to block; the actual window is created
// on the UI thread through Synchronize.
//
// 返回值第三个是信任窗口分钟数：只有编译类任务且用户勾选了才非零。
func showApproval(mw *walk.MainWindow, j *Job, st Stats) (result string, perm string, trust int) {
	result = "rejected"
	perm = j.Permission
	trust = 0

	kind := j.Kind
	isBuild := kind == "build"
	c := cfgSnapshot()
	trustAvail := isBuild && c.TrustWindowMin > 0

	// 用带缓冲 channel 交付答复：与"窗口能否正常关闭"彻底解耦。
	// 只要用户作答或倒计时到点，任务就一定能拿到结果继续走。
	answer := make(chan approvalDecision, 1)
	mw.Synchronize(func() {
		// UI 线程上的任何 panic 都必须在这里被吞掉，不能带崩托盘。
		defer func() { _ = recover() }()

		var dlg *walk.Dialog
		var combo *walk.ComboBox
		var countdown *walk.Label
		var trustBox *walk.CheckBox

		deadline := time.Now().Add(time.Duration(c.ApprovalTimeoutSec) * time.Second)
		var timer *time.Timer
		// finished 会在 UI 线程上写、在定时器协程上读，必须用原子变量。
		// 普通 bool 在这里是真数据竞争：读到的可能是"还没关"的旧值，
		// 于是两个按钮各自执行一次 closeWith，第二个把结果覆盖成 rejected。
		var finished atomic.Bool

		settle := func(v string) {
			if finished.Swap(true) {
				return
			}
			p := perm
			if combo != nil {
				p = indexPermission(combo.CurrentIndex())
			}
			t := 0
			if trustBox != nil && trustAvail {
				if trustBox.Checked() && v == "approved" {
					t = c.TrustWindowMin
				}
			}
			if timer != nil {
				timer.Stop()
			}
			// 先把答复发出去——任务能否继续绝不能依赖窗口销毁成功。
			answer <- approvalDecision{v, p, t}
			// 再从屏幕上移除窗口。Hide 不发 WM_CLOSE、不 Dispose，
			// 因此既不会有白窗，也不会卡在销毁子控件那一步。
			hideApproval(dlg)
			if mainWindow != nil {
				func() {
					defer func() { _ = recover() }()
					mainWindow.Hide()
				}()
			}
		}

		children := []Widget{
			Label{Text: "弱机请求在这台电脑上执行下面的任务："},
			Composite{
				Layout: VBox{},
				Children: []Widget{
					Label{Text: "任务类型"},
					LineEdit{Text: kindLabel(j), ReadOnly: true},
					Label{Text: "任务名"},
					LineEdit{Text: j.Name, ReadOnly: true},
					Label{Text: "执行命令"},
					TextEdit{Text: j.Command, ReadOnly: true, VScroll: true, MinSize: Size{Height: 90}},
					Label{Text: "工作目录"},
					LineEdit{Text: j.WorkDir, ReadOnly: true},
				},
			},
		}

		// 环境变量必须在点「允许」之前让用户看到：jobs.go 会把它们写进
		// run.bat 的 set 行并注入子进程 cmd.Env。不展示等于在不知情的情况
		// 下批准注入，签名密码一类尤其危险。
		if len(j.Env) > 0 {
			keys := make([]string, 0, len(j.Env))
			for k := range j.Env {
				keys = append(keys, k)
			}
			sort.Strings(keys) // 固定顺序，避免 map 遍历导致展示顺序随机
			var envText strings.Builder
			for _, k := range keys {
				v := j.Env[k]
				if sensitiveEnvKey(k) && v != "" {
					v = "***"
				}
				envText.WriteString(fmt.Sprintf("%s=%s\n", k, v))
			}
			children = append(children,
				Label{Text: "环境变量（本次任务会注入进程，请确认）"},
				TextEdit{Text: strings.TrimRight(envText.String(), "\n"), ReadOnly: true, VScroll: true, MinSize: Size{Height: 60}},
			)
		}

		if len(j.Artifacts) > 0 {
			children = append(children, Label{Text: "产物规则：" + joinArtifacts(j.Artifacts)})
		}

		children = append(children,
			Label{Text: "本次权限档（只影响这一次任务）"},
			ComboBox{
				AssignTo:     &combo,
				Model:        []string{"只读（不允许执行）", "工作区内（推荐）", "完全放开（不拦截路径）"},
				CurrentIndex: permissionIndex(j.Permission),
			},
		)

		if trustAvail {
			children = append(children, CheckBox{
				AssignTo: &trustBox,
				Text: fmt.Sprintf("记住「这个工程 + 这条命令」%d 分钟，期间不再询问（命令改一个字、换工程、出现危险动作都会重新问；默认不勾选，需手动勾选才会开启）",
					c.TrustWindowMin),
				Checked: false,
			})
		}

		children = append(children,
			Label{Text: sleepWarning(st)},
			Label{AssignTo: &countdown, Text: ""},
			Composite{
				Layout: HBox{},
				Children: []Widget{
					HSpacer{},
					PushButton{
						Text:      "拒绝",
						OnClicked: func() { settle("rejected") },
					},
					PushButton{
						Text:      "允许执行",
						OnClicked: func() { settle("approved") },
					},
				},
			},
		)

		if err := (Dialog{
			AssignTo: &dlg,
			Title:    "来自弱机的任务请求",
			MinSize:  Size{Width: 640, Height: 480},
			Layout:   VBox{},
			Children: children,
		}).Create(mw); err != nil {
			settle("rejected")
			return
		}
		// 用户点右上角 X / Alt+F4：取消 walk 的默认关闭（那条路会显示 owner
		// 白窗并 Dispose），改为走 settle，和点"拒绝"完全一样。
		dlg.Closing().Attach(func(canceled *bool, reason walk.CloseReason) {
			*canceled = true
			settle("rejected")
		})

		timer = time.AfterFunc(time.Second, func() {
			var tick func()
			tick = func() {
				// tick 跑在 UI 线程上，这里 panic 会把整个程序带走
				defer func() { _ = recover() }()
				if finished.Load() {
					return
				}
				left := int(time.Until(deadline).Seconds())
				if left <= 0 {
					settle("expired")
					return
				}
				if countdown != nil {
					countdown.SetText(fmt.Sprintf("%d 分 %d 秒后自动作废", left/60, left%60))
				}
				time.AfterFunc(time.Second, func() {
					if finished.Load() {
						return
					}
					defer func() { _ = recover() }()
					dlg.Synchronize(tick)
				})
			}
			if finished.Load() {
				return
			}
			defer func() { _ = recover() }()
			dlg.Synchronize(tick)
		})

		// 关键：非模态显示，不调用 dlg.Run()。
		// 窗口消息由主消息循环 mw.Run() 统一分发，审批结果通过 answer 通道
		// 返回。这样彻底没有嵌套 modal 循环，也就不存在"关闭时 Dispose 卡住
		// → hWnd 归不了零 → 窗口不消失"的问题。
		dlg.Show()
	})

	// 等 UI 线程上的 settle 把答复送出来；同时保留一层超时兜底，
	// 万一 UI 线程整体异常，任务也不会永久卡在审批上。
	var dec approvalDecision
	tmo := time.Duration(c.ApprovalTimeoutSec)*time.Second + 20*time.Second
	select {
	case dec = <-answer:
	case <-time.After(tmo):
		dec = approvalDecision{"rejected", perm, 0}
	}
	result, perm, trust = dec.decision, dec.perm, dec.trust

	// 选了只读等于不允许执行
	if result == "approved" && perm == "readonly" {
		return "rejected", perm, 0
	}
	return strings.TrimSpace(result), perm, trust
}

// joinArtifacts 把产物规则拼成一行，太长就省略。
// 按字符截断，不能按字节，否则中文规则会被切成乱码。
func joinArtifacts(list []string) string {
	s := strings.Join(list, "、")
	if r := []rune(s); len(r) > 160 {
		s = string(r[:160]) + "…"
	}
	return s
}

// timeoutLabel / trustLabel 把分钟数翻成人话。
func timeoutLabel(min int) string {
	if min <= 0 {
		return "不限制"
	}
	if min%60 == 0 {
		return fmt.Sprintf("%d 小时", min/60)
	}
	return fmt.Sprintf("%d 分钟", min)
}

func trustLabel(min int) string {
	if min <= 0 {
		return "每次都要问"
	}
	return fmt.Sprintf("%d 分钟", min)
}

// promptChoice 弹一个"从列表里选一项"的对话框。
// 托盘菜单是一次性构建的，档位改完要重建整个菜单才能显示新勾选状态，
// 用子菜单做档位会在两个地方各存一份状态、很容易对不上，所以统一用对话框。
func promptChoice(owner *walk.MainWindow, title, hint string, options []string, current int) (int, bool) {
	if current < 0 || current >= len(options) {
		current = 0
	}
	var dlg *walk.Dialog
	var combo *walk.ComboBox
	chosen := -1

	if err := (Dialog{
		AssignTo: &dlg,
		Title:    title,
		MinSize:  Size{Width: 440, Height: 200},
		Layout:   VBox{},
		Children: []Widget{
			Label{Text: hint},
			ComboBox{
				AssignTo:     &combo,
				Model:        options,
				CurrentIndex: current,
			},
			Composite{
				Layout: HBox{},
				Children: []Widget{
					HSpacer{},
					PushButton{
						Text: "取消",
						OnClicked: func() {
							chosen = -1
							func() {
								defer func() { _ = recover() }()
								dlg.Cancel()
							}()
						},
					},
					PushButton{
						Text: "确定",
						OnClicked: func() {
							chosen = combo.CurrentIndex()
							func() {
								defer func() { _ = recover() }()
								dlg.Accept()
							}()
						},
					},
				},
			},
		},
	}.Create(owner)); err != nil {
		notifyError("无法创建设置窗口：" + err.Error())
		return -1, false
	}
	dlg.Run()
	if chosen < 0 {
		return -1, false
	}
	return chosen, true
}
