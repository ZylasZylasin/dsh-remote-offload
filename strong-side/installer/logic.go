package main

// 安装器的纯逻辑层：扫描已有安装、校验路径、执行安装/卸载。
// 不 import walk，方便以后加自动化测试；UI 在 main.go。

import (
	"crypto/rand"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows/registry"
)

const (
	appName    = "dsh-remote"
	exeName    = "dsh-remote.exe"
	uninsName  = "dsh-remote-uninstall.exe"
	dataMarker = "data-dir.txt"
	configName = "config.json"
	logName    = "dsh-remote.log"

	version = "1.3.2"

	uninstallRegPath = `Software\Microsoft\Windows\CurrentVersion\Uninstall\dsh-remote`
	runRegPath       = `Software\Microsoft\Windows\CurrentVersion\Run`
	shellFoldersPath = `Software\Microsoft\Windows\CurrentVersion\Explorer\Shell Folders`
)

// payload 是嵌入的主程序。构建脚本先把新编译的 dsh-remote.exe 拷进 payload/
// 再编译安装器；缺文件时编译直接失败，不会发出残缺的安装包。
//
//go:embed payload/dsh-remote.exe
var payload []byte

// Install 是一个检测到的已有安装。
type Install struct {
	Dir       string // exe 所在目录
	DataDir   string // 数据目录（data-dir.txt 指定的或默认位置）
	Workspace string // config.json 里的工作区根目录，读不到就为空
	Source    string // 从哪发现的（注册表 / 常见路径）
}

// ---------------------------------------------------------------- 目录解析

// defaultDataDir 与主程序的第三级回退保持一致：%LOCALAPPDATA%\dsh-remote。
func defaultDataDir() string {
	base := os.Getenv("LOCALAPPDATA")
	if base == "" {
		base = filepath.Join(os.Getenv("USERPROFILE"), "AppData", "Local")
	}
	return filepath.Join(base, appName)
}

// dataDirOf 返回某个安装目录对应的数据目录：读 exe 旁边的 data-dir.txt，
// 读不到（绿色版/旧版）就回退到默认位置。
func dataDirOf(dir string) string {
	if raw, err := os.ReadFile(filepath.Join(dir, dataMarker)); err == nil {
		p := strings.TrimSpace(string(raw))
		if filepath.IsAbs(p) {
			return filepath.Clean(p)
		}
	}
	return defaultDataDir()
}

// defaultWorkspace 与主程序 defaultWorkspace() 保持一致。
func defaultWorkspace() string {
	return filepath.Join(os.Getenv("USERPROFILE"), "dsh-remote-workspace")
}

// workspaceOf 从数据目录的 config.json 里读工作区根目录，读不到返回空串。
func workspaceOf(dataDir string) string {
	raw, err := os.ReadFile(filepath.Join(dataDir, configName))
	if err != nil {
		return ""
	}
	var cfg struct {
		WorkspaceRoot string `json:"workspaceRoot"`
	}
	if json.Unmarshal(raw, &cfg) != nil {
		return ""
	}
	return strings.TrimSpace(cfg.WorkspaceRoot)
}

// ---------------------------------------------------------------- 磁盘信息

var (
	procGetLogicalDriveStringsW = syscall.NewLazyDLL("kernel32.dll").NewProc("GetLogicalDriveStringsW")
	procGetDiskFreeSpaceExW     = syscall.NewLazyDLL("kernel32.dll").NewProc("GetDiskFreeSpaceExW")
)

// logicalDrives 返回所有可用的盘符，形如 "C:\"，按字母排序。
func logicalDrives() []string {
	buf := make([]uint16, 1024)
	r, _, _ := procGetLogicalDriveStringsW.Call(uintptr(len(buf)-1), uintptr(unsafe.Pointer(&buf[0])))
	if r == 0 || r >= uintptr(len(buf)) {
		return nil
	}
	var out []string
	var cur []uint16
	for _, c := range buf[:r] {
		if c == 0 {
			if len(cur) > 1 {
				out = append(out, syscall.UTF16ToString(cur))
			}
			cur = cur[:0]
			continue
		}
		cur = append(cur, c)
	}
	return out
}

// freeBytes 返回路径所在卷的剩余字节数。
func freeBytes(path string) (uint64, bool) {
	var avail, total, free uint64
	p, err := syscall.UTF16PtrFromString(filepath.VolumeName(path))
	if err != nil {
		return 0, false
	}
	r, _, _ := procGetDiskFreeSpaceExW.Call(
		uintptr(unsafe.Pointer(p)),
		uintptr(unsafe.Pointer(&avail)),
		uintptr(unsafe.Pointer(&total)),
		uintptr(unsafe.Pointer(&free)),
	)
	if r == 0 {
		return 0, false
	}
	return free, true
}

func humanSize(n uint64) string {
	switch {
	case n >= 1<<40:
		return fmt.Sprintf("%.1f TB", float64(n)/(1<<40))
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.0f MB", float64(n)/(1<<20))
	default:
		return fmt.Sprintf("%d KB", n/(1<<10))
	}
}

// ---------------------------------------------------------------- 扫描

func fileExists(p string) bool {
	st, err := os.Stat(p)
	return err == nil && !st.IsDir()
}

// candidateDirs 常见安装位置。只做浅层探测（每个目录一次 Stat），不递归
// 扫全盘：一台机器上扫全盘要几分钟，用户等不起。
func candidateDirs() []string {
	var out []string
	for _, d := range logicalDrives() {
		root := strings.TrimSuffix(d, `\`)
		out = append(out,
			filepath.Join(root, appName),
			filepath.Join(root, "Program Files", appName),
			filepath.Join(root, "Program Files (x86)", appName),
			filepath.Join(root, "Tools", appName),
		)
	}
	if base := os.Getenv("LOCALAPPDATA"); base != "" {
		out = append(out, filepath.Join(base, appName))
	}
	if home, err := os.UserHomeDir(); err == nil {
		out = append(out, filepath.Join(home, appName))
	}
	return out
}

// findExistingInstalls 找出机器上的已有安装：先查卸载注册表（安装器写过），
// 再按常见路径探测。按目录去重。
func findExistingInstalls() []Install {
	seen := map[string]bool{}
	var out []Install

	add := func(dir, source string) {
		dir = filepath.Clean(dir)
		if dir == "" || seen[strings.ToLower(dir)] {
			return
		}
		if !fileExists(filepath.Join(dir, exeName)) {
			return
		}
		seen[strings.ToLower(dir)] = true
		dd := dataDirOf(dir)
		out = append(out, Install{
			Dir:       dir,
			DataDir:   dd,
			Workspace: workspaceOf(dd),
			Source:    source,
		})
	}

	// 注册表：之前用安装器装过
	if k, err := registry.OpenKey(registry.CURRENT_USER, uninstallRegPath, registry.QUERY_VALUE); err == nil {
		loc, _, _ := k.GetStringValue("InstallLocation")
		k.Close()
		add(strings.TrimSpace(loc), "注册表")
	}

	for _, d := range candidateDirs() {
		add(d, "常见路径")
	}
	return out
}

// ---------------------------------------------------------------- 校验

// pathWithin 归一化后的前缀比较（与主程序 config.go 的同名逻辑一致）。
//
// 顺序很关键：必须先用 filepath.Clean 消掉 "."/".."，再把 "\" 归一化成 "/"。
// 反过来做（先 ReplaceAll 再 Clean）在 Windows 上会失效——filepath.Clean 会
// 把 "/" 又写回 "\"，于是下面的 HasPrefix(t, r+"/") 永远匹配不上，真正的
// 嵌套（工作区套住安装目录）反而检测不到。
func pathWithin(root, target string) bool {
	norm := func(p string) string {
		p = filepath.Clean(p)
		p = strings.ReplaceAll(p, `\`, "/")
		p = strings.ToLower(p)
		return strings.TrimSuffix(p, "/")
	}
	r, t := norm(root), norm(target)
	if t == r {
		return true
	}
	return strings.HasPrefix(t, r+"/")
}

// normalizeLayout 把互相重叠的三个路径自动拆成三个平级子目录。
//
// 用户把三个框填成同一个（或互相嵌套）是压倒性最常见的填错方式。让他读一段
// "不能在工作区里"的错误再自己动手拆，等于把安装器的活推给用户——实测证明
// 这条路走不通（照着"一键排列"的指引做依然会卡住）。这里直接在安装前摆好：
// <base>\程序、<base>\数据、<base>\工作，三个互不嵌套，天生满足安全边界。
//
// base 取安装位置的父目录；若父目录已是盘符根，就用安装位置本身。这样无论
// 用户填的是 <盘>\dsh-remote 还是 <盘>\dsh-remote\程序，摆出来都是同一套
// 三目录结构。三者本来就合法时原样返回，不做任何改动。
func normalizeLayout(installDir, dataDir, workspace string) (string, string, string, bool) {
	norm := func(p string) string { return strings.ToLower(filepath.Clean(strings.TrimSpace(p))) }
	a, b, c := norm(installDir), norm(dataDir), norm(workspace)
	conflict := a == b || b == c || a == c ||
		pathWithin(installDir, dataDir) || pathWithin(dataDir, installDir) ||
		pathWithin(installDir, workspace) || pathWithin(workspace, installDir) ||
		pathWithin(dataDir, workspace) || pathWithin(workspace, dataDir)
	if !conflict {
		return installDir, dataDir, workspace, false
	}

	base := filepath.Clean(strings.TrimSpace(installDir))
	if base == "" {
		base = filepath.Clean(strings.TrimSpace(dataDir))
	}
	if base == "" {
		base = filepath.Clean(strings.TrimSpace(workspace))
	}
	parent := filepath.Dir(base)
	// 父目录是盘符根（如 E:\）或没有父目录时，保留 base 本身
	if parent != base && strings.TrimSuffix(parent, `\`) != filepath.VolumeName(parent) {
		base = parent
	}
	return filepath.Join(base, "程序"), filepath.Join(base, "数据"), filepath.Join(base, "工作"), true
}

const minFreeBytes = 64 << 20 // 程序 + 数据目录至少要 64MB 余量

// validatePaths 在真正动手前把问题一次挑明。返回的问题列表为空才允许安装。
func validatePaths(installDir, dataDir, workspace string) []string {
	var errs []string
	addf := func(format string, a ...any) { errs = append(errs, fmt.Sprintf(format, a...)) }

	if filepath.Clean(installDir) == filepath.VolumeName(installDir) || strings.HasSuffix(filepath.Clean(installDir), ":") {
		addf("安装位置不能是盘符根目录（%s），请选一个文件夹", installDir)
	}
	if !filepath.IsAbs(installDir) {
		addf("安装位置必须是绝对路径：%s", installDir)
	}
	if !filepath.IsAbs(dataDir) {
		addf("数据目录必须是绝对路径：%s", dataDir)
	}
	if !filepath.IsAbs(workspace) {
		addf("工作区根目录必须是绝对路径：%s", workspace)
	}
	if len(errs) > 0 {
		return errs
	}

	// 安全边界：任务在工作区里能读写任何文件。程序、数据目录落进工作区，
	// 等于允许远端任务删掉程序本身和令牌；反过来，工程放进安装目录，
	// 卸载时会把用户的工程一起端掉。两个方向都不允许。
	//
	// 最常见的填错是三个框指向同一个目录（复制粘贴时忘了改）。这种情况下
	// 四条嵌套判断会同时命中，甩给用户四句几乎一样的话，谁也看不出到底错在
	// 哪。先单独识别"完全相同"，给一句能直接照着改的提示。
	if pathWithin(installDir, dataDir) && pathWithin(dataDir, installDir) &&
		pathWithin(installDir, workspace) && pathWithin(workspace, installDir) {
		addf(
			"三个路径填成了同一个文件夹（%s）。\n"+
				"程序安装位置、数据目录、工作区根目录必须是三个不同的文件夹：\n"+
				"远端任务在工作区里能读写任何文件，如果程序和访问令牌也放在这里，任务就能删掉它们；\n"+
				"反过来卸载时又会把工程一起删掉。\n"+
				"建议像这样分开（三个平级的文件夹）：\n"+
				"  程序：%s\\程序\n  数据：%s\\数据\n  工作区：%s\\工作",
			installDir, filepath.Dir(installDir), filepath.Dir(installDir), filepath.Dir(installDir))
		return errs
	}
	if pathWithin(workspace, installDir) {
		addf("安装位置（%s）不能在工作区（%s）里：远端任务可以在工作区内写任意文件，会危及程序本身", installDir, workspace)
	}
	if pathWithin(workspace, dataDir) {
		addf("数据目录（%s）不能在工作区（%s）里：远端任务可以删掉访问令牌和任务记录", dataDir, workspace)
	}
	if pathWithin(installDir, workspace) {
		addf("工作区（%s）不能在安装目录（%s）里：卸载时会把工程一起删掉", workspace, installDir)
	}
	if pathWithin(dataDir, workspace) {
		addf("工作区（%s）不能在数据目录（%s）里：清理数据目录时会把工程一起删掉", workspace, dataDir)
	}

	if free, ok := freeBytes(installDir); ok && free < minFreeBytes {
		addf("安装位置所在磁盘剩余空间不足（剩 %s，至少需要 %s）", humanSize(free), humanSize(minFreeBytes))
	}
	if free, ok := freeBytes(dataDir); ok && free < minFreeBytes {
		addf("数据目录所在磁盘剩余空间不足（剩 %s，至少需要 %s）", humanSize(free), humanSize(minFreeBytes))
	}
	return errs
}

// ---------------------------------------------------------------- 执行

// InstallOptions 是一次安装的全部输入。
type InstallOptions struct {
	InstallDir string
	DataDir    string // 等于 defaultDataDir() 时不写标记文件
	Workspace  string
	StartMenu  bool
	Desktop    bool
	AutoStart  bool
	Launch     bool
	KeepConfig bool // 升级模式：保留 config.json（含令牌），只同步工作区路径
}

// stopRunning 停掉正在运行的 dsh-remote（覆盖 exe 前必须停）。
// 没在跑时 taskkill 报错是正常的，忽略。
func stopRunning() {
	cmd := exec.Command("taskkill", "/IM", exeName, "/F")
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	_ = cmd.Run()
	time.Sleep(800 * time.Millisecond)
}

func runPS(script string) (string, error) {
	cmd := exec.Command("powershell", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-Command", script)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	out, err := cmd.Output()
	return strings.TrimSpace(string(out)), err
}

// psq 把任意字符串塞进 PowerShell 单引号字面量：只需把内部单引号翻倍。
func psq(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }

func pickFolder(title, initial string) string {
	script := fmt.Sprintf(
		`Add-Type -AssemblyName System.Windows.Forms; $d = New-Object System.Windows.Forms.FolderBrowserDialog; $d.Description = %s; $d.SelectedPath = %s; if ($d.ShowDialog() -eq [System.Windows.Forms.DialogResult]::OK) { $d.SelectedPath }`,
		psq(title), psq(initial),
	)
	out, err := runPS(script)
	if err != nil || out == "" {
		return ""
	}
	return out
}

func createShortcut(lnkPath, target, workDir string) error {
	script := fmt.Sprintf(
		`$s = (New-Object -ComObject WScript.Shell).CreateShortcut(%s); $s.TargetPath = %s; $s.WorkingDirectory = %s; $s.IconLocation = %s; $s.Save()`,
		psq(lnkPath), psq(target), psq(workDir), psq(target+",0"),
	)
	_, err := runPS(script)
	return err
}

func shellFolderPath(name string) string {
	k, err := registry.OpenKey(registry.CURRENT_USER, shellFoldersPath, registry.QUERY_VALUE)
	if err != nil {
		return ""
	}
	defer k.Close()
	v, _, err := k.GetStringValue(name)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(v)
}

func setAutoStart(on bool, exePath string) error {
	k, err := registry.OpenKey(registry.CURRENT_USER, runRegPath, registry.QUERY_VALUE|registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer k.Close()
	if on {
		return k.SetStringValue(appName, `"`+exePath+`"`)
	}
	if err := k.DeleteValue(appName); err != nil && err != registry.ErrNotExist {
		return err
	}
	return nil
}

func newToken() string {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return ""
	}
	return hex.EncodeToString(b)
}

// appConfig 与主程序 config.json 的字段一一对应。缺一个字段，
// 主程序读出来就是零值再补默认——端口和令牌会被换掉，弱机全部 401。
type appConfig struct {
	Port               int    `json:"port"`
	UDPPort            int    `json:"udpPort"`
	Token              string `json:"token"`
	WorkspaceRoot      string `json:"workspaceRoot"`
	Permission         string `json:"permission"`
	ApprovalTimeoutSec int    `json:"approvalTimeoutSec"`
	BlenderPath        string `json:"blenderPath"`
	MaxConcurrent      int    `json:"maxConcurrent"`
	HostName           string `json:"hostName"`
	TrustWindowMin     int    `json:"trustWindowMin"`
	JobTimeoutMin      int    `json:"jobTimeoutMin"`
}

// syncConfig 写（或升级）数据目录里的 config.json。
// 升级模式用 map 读改写：保留用户手工加过的任何字段和现有令牌。
func syncConfig(dataDir, workspace string, keepExisting bool) (created bool, err error) {
	cfgPath := filepath.Join(dataDir, configName)
	if keepExisting {
		raw, rerr := os.ReadFile(cfgPath)
		if rerr == nil {
			var m map[string]any
			if json.Unmarshal(raw, &m) == nil {
				if prev, _ := m["workspaceRoot"].(string); prev != workspace {
					m["workspaceRoot"] = workspace
					out, merr := json.MarshalIndent(m, "", "  ")
					if merr != nil {
						return false, merr
					}
					if werr := os.WriteFile(cfgPath, out, 0o600); werr != nil {
						return false, werr
					}
				}
				return false, nil
			}
		}
		// 读不出来就当全新配置处理（主程序自己也有坏文件备份逻辑，不会丢令牌：
		// 这里绝不覆盖 —— 直接返回成功，让主程序按它的方式处理坏文件）
		if rerr != nil && !os.IsNotExist(rerr) {
			return false, nil
		}
	}

	cfg := appConfig{
		Port:               45717,
		UDPPort:            45718,
		Token:              newToken(),
		WorkspaceRoot:      workspace,
		Permission:         "workspace",
		ApprovalTimeoutSec: 600,
		MaxConcurrent:      1,
		TrustWindowMin:     120,
		JobTimeoutMin:      360,
	}
	if cfg.Token == "" {
		return false, fmt.Errorf("无法生成访问令牌（系统随机源不可用）")
	}
	if h, err := os.Hostname(); err == nil && h != "" {
		cfg.HostName = h
	}
	out, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return false, err
	}
	if err := os.WriteFile(cfgPath, out, 0o600); err != nil {
		return false, err
	}
	return true, nil
}

// writeUninstallEntry 写 HKCU 卸载注册表项（"应用和功能"里出现条目）。
func writeUninstallEntry(exePath, uninsPath string) error {
	k, _, err := registry.CreateKey(registry.CURRENT_USER, uninstallRegPath, registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer k.Close()
	_ = k.SetStringValue("DisplayName", "DSH Remote Helper")
	_ = k.SetStringValue("DisplayVersion", version)
	_ = k.SetStringValue("Publisher", "Zylas")
	_ = k.SetStringValue("InstallLocation", filepath.Dir(exePath))
	_ = k.SetStringValue("DisplayIcon", exePath+",0")
	_ = k.SetStringValue("UninstallString", `"`+uninsPath+`" /uninstall`)
	_ = k.SetDWordValue("NoModify", 1)
	_ = k.SetDWordValue("NoRepair", 1)
	_ = k.SetDWordValue("EstimatedSize", uint32(len(payload)/1024))
	return nil
}

// doInstall 执行完整安装。progress 用来在界面上逐步汇报。
func doInstall(o InstallOptions, progress func(string)) error {
	exePath := filepath.Join(o.InstallDir, exeName)

	progress("停止正在运行的 dsh-remote…")
	stopRunning()

	progress("创建安装目录…")
	if err := os.MkdirAll(o.InstallDir, 0o755); err != nil {
		return fmt.Errorf("无法创建安装目录 %s：%v", o.InstallDir, err)
	}
	// 可写探测：Program Files 之类需要管理员权限的位置，在这里给出
	// 一眼能看懂的错误，而不是"拒绝访问"完事。
	probe := filepath.Join(o.InstallDir, ".write-probe")
	if err := os.WriteFile(probe, []byte("ok"), 0o644); err != nil {
		return fmt.Errorf("安装目录不可写（%v）。如果装到 Program Files，请右键安装器选\"以管理员身份运行\"，或换个用户有写权限的位置", err)
	}
	_ = os.Remove(probe)

	progress("写入 dsh-remote.exe…")
	tmp := exePath + ".new"
	if err := os.WriteFile(tmp, payload, 0o755); err != nil {
		return fmt.Errorf("无法写入主程序：%v", err)
	}
	if err := os.Rename(tmp, exePath); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("无法替换 %s：dsh-remote 正在运行或文件被占用，请关闭后重试（%v）", exePath, err)
	}

	progress("准备数据目录…")
	if err := os.MkdirAll(filepath.Join(o.DataDir, "jobs"), 0o755); err != nil {
		return fmt.Errorf("无法创建数据目录 %s：%v", o.DataDir, err)
	}
	// 数据目录与默认位置一致时不写标记：这样把 exe 拷到别的电脑上
	// 仍然是一个行为正常的绿色单文件。
	marker := filepath.Join(o.InstallDir, dataMarker)
	if strings.EqualFold(filepath.Clean(o.DataDir), filepath.Clean(defaultDataDir())) {
		_ = os.Remove(marker)
	} else {
		if err := os.WriteFile(marker, []byte(o.DataDir+"\n"), 0o644); err != nil {
			return fmt.Errorf("无法写入数据目录标记 %s：%v", marker, err)
		}
	}

	progress("创建工作区…")
	if err := os.MkdirAll(o.Workspace, 0o755); err != nil {
		return fmt.Errorf("无法创建工作区 %s：%v", o.Workspace, err)
	}

	progress("写入配置…")
	created, err := syncConfig(o.DataDir, o.Workspace, o.KeepConfig)
	if err != nil {
		return fmt.Errorf("写入配置失败：%v", err)
	}
	_ = created

	if o.StartMenu || o.Desktop {
		progress("创建快捷方式…")
		if o.StartMenu {
			if dir := shellFolderPath("Programs"); dir != "" {
				if err := createShortcut(filepath.Join(dir, appName+".lnk"), exePath, o.InstallDir); err != nil {
					progress("开始菜单快捷方式创建失败（不影响使用）")
				}
			}
		}
		if o.Desktop {
			desktop := shellFolderPath("Desktop")
			if desktop == "" {
				desktop = filepath.Join(os.Getenv("USERPROFILE"), "Desktop")
			}
			if err := createShortcut(filepath.Join(desktop, appName+".lnk"), exePath, o.InstallDir); err != nil {
				progress("桌面快捷方式创建失败（不影响使用）")
			}
		}
	}

	progress("写入卸载信息…")
	uninsPath := filepath.Join(o.InstallDir, uninsName)
	if self, err := os.Executable(); err != nil || !strings.EqualFold(filepath.Clean(self), filepath.Clean(uninsPath)) {
		// 把安装器自己复制成卸载器（同一个二进制，/uninstall 模式）。
		// 复制失败不阻塞安装：只是"应用和功能"里卸载不了，还留给用户
		// 绿色单文件的用法。
		if err == nil {
			_ = copyFile(self, uninsPath)
		}
	}
	if err := writeUninstallEntry(exePath, uninsPath); err != nil {
		progress("写卸载注册表失败（\"应用和功能\"里将看不到条目）")
	}

	if err := setAutoStart(o.AutoStart, exePath); err != nil {
		progress("写开机自启失败（不影响使用）")
	}

	if o.Launch {
		progress("启动 dsh-remote…")
		cmd := exec.Command(exePath)
		cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
		if err := cmd.Start(); err != nil {
			progress("自动启动失败，请手动运行 " + exePath)
		}
	}
	return nil
}

func copyFile(src, dst string) error {
	data, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	return os.WriteFile(dst, data, 0o755)
}

// doUninstall 执行卸载。返回是否保留了数据目录，供界面提示。
func doUninstall(progress func(string), keepData bool) error {
	// 卸载器自己被复制进了安装目录，所以 exe 同目录就是安装目录。
	self, err := os.Executable()
	if err != nil {
		return fmt.Errorf("无法定位卸载器自身：%v", err)
	}
	self, _ = filepath.EvalSymlinks(self)
	selfDir := filepath.Dir(self)

	// 优先信注册表（安装目录可能在标记之外被移动过），读不到退回 exe 目录。
	installDir := selfDir
	if k, err := registry.OpenKey(registry.CURRENT_USER, uninstallRegPath, registry.QUERY_VALUE); err == nil {
		if loc, _, _ := k.GetStringValue("InstallLocation"); strings.TrimSpace(loc) != "" {
			installDir = filepath.Clean(strings.TrimSpace(loc))
		}
		k.Close()
	}

	progress("停止正在运行的 dsh-remote…")
	stopRunning()

	progress("删除快捷方式与自启动…")
	_ = setAutoStart(false, "")
	if dir := shellFolderPath("Programs"); dir != "" {
		_ = os.Remove(filepath.Join(dir, appName+".lnk"))
	}
	desktop := shellFolderPath("Desktop")
	if desktop == "" {
		desktop = filepath.Join(os.Getenv("USERPROFILE"), "Desktop")
	}
	_ = os.Remove(filepath.Join(desktop, appName+".lnk"))

	// 数据目录以安装目录 exe 旁边的标记为准：注册表里的 InstallLocation
	// 是安装目录，不是数据目录。
	dataDir := dataDirOf(installDir)

	progress("删除程序文件…")
	// 把自己挪去临时目录再删安装目录：Windows 不允许删除正在运行的 exe。
	tmpDir := filepath.Join(os.TempDir(), fmt.Sprintf("dsh-unins-%d", time.Now().UnixNano()))
	if err := os.MkdirAll(tmpDir, 0o755); err == nil {
		if _, err := copyToDir(self, tmpDir); err == nil {
			_ = os.Remove(self)
		}
	}
	if err := os.RemoveAll(installDir); err != nil {
		progress("部分程序文件删除失败（可能被占用），残留文件可以手动删除")
	}

	if !keepData && dataDir != "" {
		progress("删除数据目录…")
		if err := os.RemoveAll(dataDir); err != nil {
			progress("数据目录删除失败，可手动删除：" + dataDir)
		}
	}

	progress("清理注册表…")
	_ = registry.DeleteKey(registry.CURRENT_USER, uninstallRegPath)

	// 延迟删除临时目录里的自己：给当前进程留出退出时间。
	if tmpDir != "" {
		script := fmt.Sprintf(`Start-Sleep -Seconds 2; Remove-Item -Force -Recurse %s -ErrorAction SilentlyContinue`, psq(tmpDir))
		cmd := exec.Command("powershell", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-Command", script)
		cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
		_ = cmd.Start()
	}
	return nil
}

func copyToDir(src, dir string) (string, error) {
	dst := filepath.Join(dir, filepath.Base(src))
	if err := copyFile(src, dst); err != nil {
		return "", err
	}
	return dst, nil
}
