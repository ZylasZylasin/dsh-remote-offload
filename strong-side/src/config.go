package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

// Version is stamped into the UDP beacon and the health endpoint so the
// dsh plugin can refuse to talk to an incompatible peer.
const Version = "1.3.8"

// Config is the on-disk settings file. Everything the user can change from
// the tray menu or the HTTP API lives here.
type Config struct {
	Port               int    `json:"port"`
	UDPPort            int    `json:"udpPort"`
	Token              string `json:"token"`
	WorkspaceRoot      string `json:"workspaceRoot"`
	Permission         string `json:"permission"` // readonly | workspace | full
	ApprovalTimeoutSec int    `json:"approvalTimeoutSec"`
	BlenderPath        string `json:"blenderPath"`
	MaxConcurrent      int    `json:"maxConcurrent"`
	HostName           string `json:"hostName"`
	// 编译类任务批准后默认给多长的信任窗口（分钟）。0 表示不启用信任窗口，
	// 每次都要人在强机上点确认。
	TrustWindowMin int `json:"trustWindowMin"`
	// 单个任务允许跑多久（分钟）。0 表示不限制。
	// 没有这条时，一个卡住不退出的进程会让任务永远停在 running，
	// running 计数不归还，后续任务全被判队列已满，弱机只能无限轮询。
	JobTimeoutMin int `json:"jobTimeoutMin"`
}

var (
	appDir  string
	cfgPath string
	jobsDir string
	cfg     *Config
	// cfgMu 保护 cfg 的读写。设置可以在托盘菜单或 HTTP 请求里随时被改，
	// 而 HTTP 处理、任务提交、状态采集都在并发读它。
	cfgMu sync.RWMutex
)

// resolveDataDir 按优先级解析数据目录（配置、任务记录、信任表都放这里）：
//  1. 环境变量 DSH_REMOTE_DATA（高级用户手动重定向）
//  2. exe 同目录下的 data-dir.txt（安装器写入的一行路径）
//  3. %LOCALAPPDATA%\dsh-remote（绿色单文件的默认行为，与旧版兼容）
//
// 必须是绝对路径且目录真实存在才采纳：安装器写坏、盘符被拔掉时静默
// 退回默认位置，程序仍然可用，而不是起不来。
func resolveDataDir() string {
	if p := strings.TrimSpace(os.Getenv("DSH_REMOTE_DATA")); filepath.IsAbs(p) {
		if st, err := os.Stat(p); err == nil && st.IsDir() {
			return filepath.Clean(p)
		}
	}
	if exe, err := os.Executable(); err == nil {
		if raw, err := os.ReadFile(filepath.Join(filepath.Dir(exe), "data-dir.txt")); err == nil {
			p := strings.TrimSpace(string(raw))
			if filepath.IsAbs(p) {
				if st, err := os.Stat(p); err == nil && st.IsDir() {
					return filepath.Clean(p)
				}
			}
		}
	}
	base := os.Getenv("LOCALAPPDATA")
	if base == "" {
		base, _ = os.UserConfigDir()
	}
	return filepath.Join(base, "dsh-remote")
}

func initPaths() {
	appDir = resolveDataDir()
	jobsDir = filepath.Join(appDir, "jobs")
	_ = os.MkdirAll(jobsDir, 0o755)
	cfgPath = filepath.Join(appDir, "config.json")
}

func defaultWorkspace() string {
	home := os.Getenv("USERPROFILE")
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	return filepath.Join(home, "dsh-remote-workspace")
}

// looksAbsWin 平台无关地判断一个路径是不是 Windows 绝对路径。
// 在 Linux 上 filepath.IsAbs(`C:\foo`) 返回 false，但强机的配置恰恰是
// 从 Windows 写出来的，所以要自己按盘符 / UNC 规则判断，不依赖宿主机。
func looksAbsWin(p string) bool {
	p = strings.TrimSpace(p)
	if len(p) >= 3 && p[1] == ':' && (p[2] == '\\' || p[2] == '/') {
		c := p[0]
		return (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z')
	}
	if len(p) >= 2 && ((p[0] == '\\' && p[1] == '\\') || (p[0] == '/' && p[1] == '/')) {
		return true // \\server\share
	}
	return false
}

// isVolumeRoot 判断路径是不是盘符根（C:\）或 UNC 共享根（\\server\share）。
// filepath.VolumeName 在 Windows 上能拆出卷名，在 Linux 上对 "C:" 返回空，
// 因此补一段手工拆分，保证两侧行为一致。
func isVolumeRoot(p string) bool {
	n := strings.ReplaceAll(strings.TrimSpace(p), `\`, "/")
	vol := filepath.VolumeName(n)
	if vol == "" && len(n) >= 2 && n[1] == ':' {
		vol = n[:2] // Linux 上手工识别 C:
	}
	if vol == "" && strings.HasPrefix(n, "//") {
		parts := strings.SplitN(strings.TrimPrefix(n, "//"), "/", 3)
		if len(parts) >= 2 {
			vol = "//" + parts[0] + "/" + parts[1]
		}
	}
	return strings.Trim(n[len(vol):], "/") == ""
}

// validWorkspaceRoot 校验工作区根目录。
// 信任模型要求程序、数据、工作区三者互不嵌套：工作区一旦和数据目录重叠，
// 弱机上传的构建脚本就能读到令牌、信任表这些强机侧机密。
func validWorkspaceRoot(p string) bool {
	if !filepath.IsAbs(p) && !looksAbsWin(p) {
		return false
	}
	// 先归一化分隔符再 Clean：Linux 上不认 \ 为分隔符，换成 / 才可靠。
	cleaned := filepath.Clean(strings.ReplaceAll(strings.TrimSpace(p), `\`, "/"))
	if isVolumeRoot(cleaned) {
		return false
	}
	if appDir == "" {
		return true
	}
	dataDir := filepath.Clean(strings.ReplaceAll(appDir, `\`, "/"))
	// 两个方向都不能嵌套；pathWithin 对相等也返回 true。
	return !pathWithin(cleaned, dataDir) && !pathWithin(dataDir, cleaned)
}

// redactBadConfig 抹掉损坏配置里的 token 再序列化。
// 备份会长期留在磁盘上，绝不能把明文令牌一起写进去。
func redactBadConfig(raw []byte) ([]byte, error) {
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, err
	}
	for k := range m {
		if strings.EqualFold(k, "token") {
			m[k] = "<redacted>"
		}
	}
	return json.MarshalIndent(m, "", "  ")
}

// cleanOldBadConfigs 删除同目录下超过 7 天的 config.json.bad-* 备份。
// 老版本留下的备份里可能有明文令牌，不能无限堆积。
func cleanOldBadConfigs() {
	dir := filepath.Dir(cfgPath)
	prefix := filepath.Base(cfgPath) + ".bad-"
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	cutoff := time.Now().Add(-7 * 24 * time.Hour)
	for _, e := range entries {
		if e.IsDir() || !strings.HasPrefix(e.Name(), prefix) {
			continue
		}
		old := false
		// 优先按文件名里的毫秒时间戳判断，坏了就用文件修改时间兜底。
		if ms, err := strconv.ParseInt(strings.TrimPrefix(e.Name(), prefix), 10, 64); err == nil {
			old = time.UnixMilli(ms).Before(cutoff)
		} else if info, err := e.Info(); err == nil {
			old = info.ModTime().Before(cutoff)
		}
		if old {
			_ = os.Remove(filepath.Join(dir, e.Name()))
		}
	}
}

func newToken() string {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		// 随机源不可用时继续跑，等于发一个可预测的令牌。宁可拒绝启动。
		fatalBoot("无法从系统随机源生成访问令牌：" + err.Error())
		os.Exit(1)
	}
	return hex.EncodeToString(b)
}

// cfgSnapshot 返回一份配置副本，调用方拿到后随便读，不会跟别的协程打架。
func cfgSnapshot() Config {
	cfgMu.RLock()
	defer cfgMu.RUnlock()
	return *cfg
}

// cfgUpdate 在写锁里改配置，然后落盘。传入的函数不要做 IO。
//
// 落盘也在锁里：托盘菜单和远端 HTTP 可以同时改配置，序列化 + 写盘放在锁外
// 时两个协程的 rename 顺序可能与内存更新顺序相反，重启后看到的是被覆盖的旧值。
// writeFileAtomic 是几十 KB 的写，持锁几百微秒，换"磁盘顺序 = 内存顺序"。
func cfgUpdate(fn func(*Config)) Config {
	cfgMu.Lock()
	defer cfgMu.Unlock()
	fn(cfg)
	c := *cfg
	if err := saveConfig(&c); err != nil {
		logf("保存配置失败（本次修改只在内存里生效）：%v", err)
	}
	return c
}

func defaultConfig() *Config {
	return &Config{
		Port:               45717,
		UDPPort:            45718,
		Token:              newToken(),
		WorkspaceRoot:      defaultWorkspace(),
		Permission:         "workspace",
		ApprovalTimeoutSec: 600,
		MaxConcurrent:      1,
		TrustWindowMin:     120,
		JobTimeoutMin:      360,
	}
}

func loadConfig() *Config {
	c := defaultConfig()
	needSave := false

	// 安全软件/编辑器/同步盘偶尔会短暂占用这个文件，读就会失败。
	// 只读一次的话，这次运行会拿着一套新生成的令牌跑，弱机那边全是 401，
	// 用户完全看不出是"文件被占用"导致的。短暂重试能把这类瞬时占用挡掉。
	var raw []byte
	var readErr error
	for attempt := 0; attempt < 4; attempt++ {
		raw, readErr = os.ReadFile(cfgPath)
		if readErr == nil || os.IsNotExist(readErr) {
			break
		}
		time.Sleep(150 * time.Millisecond)
	}
	switch {
	case readErr == nil:
		if err := json.Unmarshal(raw, c); err != nil {
			// 文件在、内容坏了。先备份再重建：直接按默认值覆盖会把用户的
			// 工作区抹掉。但备份不能带明文 token，必须先脱敏。
			bad := fmt.Sprintf("%s.bad-%d", cfgPath, nowMillis())
			payload, rerr := redactBadConfig(raw)
			if rerr != nil {
				// 连 JSON 都解析不了，退回到只写说明文本：
				// 绝不把原始字节写到磁盘上 —— 那里面可能有明文令牌。
				payload = []byte("config.json 解析失败，原始内容可能含明文 token，故未备份；请人工检查后恢复。\n")
				logf("config.json 解析失败（%v），原始内容无法脱敏备份：%v", err, rerr)
			}
			if werr := os.WriteFile(bad, payload, 0o600); werr != nil {
				logf("config.json 解析失败且备份失败：%v / %v", err, werr)
			} else {
				cleanOldBadConfigs()
				if rerr == nil {
					logf("config.json 解析失败（%v），已脱敏备份到 %s，本次使用默认配置", err, bad)
				} else {
					logf("config.json 解析失败（%v），已写入说明文件 %s，本次使用默认配置", err, bad)
				}
			}
			c = defaultConfig()
			needSave = true
		} else {
			needSave = true
		}
	case os.IsNotExist(readErr):
		needSave = true // 首次运行
	default:
		// 文件存在但读不出来（被安全软件/编辑器占用）。本次用默认值跑，
		// 但绝不写回 —— 覆盖就等于把用户的令牌换掉了。
		logf("config.json 读取失败（%v），本次使用默认配置，不会覆盖磁盘上的文件", readErr)
	}

	if c.Token == "" {
		c.Token = newToken()
		needSave = true
	}
	if c.Port == 0 {
		c.Port = 45717
	}
	if c.UDPPort == 0 {
		c.UDPPort = 45718
	}
	if c.MaxConcurrent <= 0 {
		c.MaxConcurrent = 1
	}
	if c.TrustWindowMin < 0 {
		c.TrustWindowMin = 0
	}
	if c.JobTimeoutMin < 0 {
		c.JobTimeoutMin = 0
	}
	// 上限定得比一天长就没有意义了：到那个程度应该由人来判断，
	// 而不是让一个可能已经死掉的进程无限占着运行位。
	if c.JobTimeoutMin > 24*60 {
		c.JobTimeoutMin = 24 * 60
	}
	if c.ApprovalTimeoutSec <= 0 {
		c.ApprovalTimeoutSec = 600
	}
	if c.WorkspaceRoot == "" {
		c.WorkspaceRoot = defaultWorkspace()
	}
	// 运行期校验：配置是明文文件，不能只做"空则填默认"。非绝对路径、
	// 盘符根（C:\）、以及和数据目录互相嵌套都会破坏三者隔离的信任模型。
	if !validWorkspaceRoot(c.WorkspaceRoot) {
		logf("WorkspaceRoot=%q 非法（非绝对路径、盘符根或与客户数据目录嵌套），回退到 %q", c.WorkspaceRoot, defaultWorkspace())
		c.WorkspaceRoot = defaultWorkspace()
		needSave = true
	}
	switch c.Permission {
	case "readonly", "workspace", "full":
	default:
		c.Permission = "workspace"
	}
	if c.HostName == "" {
		if h, err := os.Hostname(); err == nil {
			c.HostName = h
		} else {
			c.HostName = "windows-pc"
		}
	}
	_ = os.MkdirAll(c.WorkspaceRoot, 0o755)
	if needSave {
		_ = saveConfig(c)
	}
	return c
}

// writeFileAtomic 先写一个唯一的临时文件，再改名到位。
//
// 直接用 os.WriteFile 覆盖同一个路径，在并发写入时会互相截断：进度协程和
// 收尾流程都可能保存同一个 job.json，两个 WriteFile 交错执行就会留下半截
// JSON，下次启动读不出来，任务记录凭空消失。
func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	cleanup := func() { _ = os.Remove(tmp) }

	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		cleanup()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		cleanup()
		return err
	}
	if err := f.Close(); err != nil {
		cleanup()
		return err
	}
	_ = os.Chmod(tmp, perm)
	if err := os.Rename(tmp, path); err != nil {
		// Windows 上目标文件正被别的进程读时改名会失败（共享冲突），
		// 这时退回直接覆盖：拿一次非原子写，好过整个状态没保存。
		if werr := os.WriteFile(path, data, perm); werr == nil {
			cleanup()
			return nil
		}
		cleanup()
		return err
	}
	return nil
}

func saveConfig(c *Config) error {
	raw, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(cfgPath, raw, 0o600)
}

// Windows 上的保留设备名。用它们当目录名会创建失败，或者得到一个
// 莫名奇妙的句柄，所以统一加前缀避开。
var reservedNames = map[string]bool{
	"CON": true, "PRN": true, "AUX": true, "NUL": true,
	"COM1": true, "COM2": true, "COM3": true, "COM4": true, "COM5": true,
	"COM6": true, "COM7": true, "COM8": true, "COM9": true,
	"LPT1": true, "LPT2": true, "LPT3": true, "LPT4": true, "LPT5": true,
	"LPT6": true, "LPT7": true, "LPT8": true, "LPT9": true,
}

// sanitizeSegment keeps a user supplied name from escaping its parent folder.
func sanitizeSegment(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return "unnamed"
	}
	var b strings.Builder
	for _, r := range s {
		switch {
		// 保留中日韩字符：工程名常常是中文，直接丢掉会变成 unnamed
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			b.WriteRune(r)
		case r == '-', r == '_', r == '.':
			b.WriteRune(r)
		case r == ' ':
			b.WriteByte('_')
		default:
			// drop anything that is not obviously safe on NTFS
		}
	}
	out := strings.Trim(b.String(), ".")
	if out == "" {
		return "unnamed"
	}
	// 按字符截断，不能按字节：中文名按字节切会留下半个 UTF-8 字符，
	// 传给 os.MkdirAll 会直接失败。
	if utf8.RuneCountInString(out) > 64 {
		out = string([]rune(out)[:64])
	}
	// NTFS 不允许文件名以点或空格结尾（Windows 会静默去掉，导致路径对不上）
	out = strings.TrimRight(out, ". ")
	if out == "" {
		return "unnamed"
	}
	base := out
	if i := strings.IndexByte(base, '.'); i >= 0 {
		base = base[:i]
	}
	if reservedNames[strings.ToUpper(base)] {
		out = "_" + out
	}
	return out
}

// withinRoot reports whether target is inside root after cleaning both.
//
// 分隔符统一成 / 再比较：Windows 上同一个路径可能写成 C:\a\b 或 C:/a/b，
// 只用 os.PathSeparator 会漏判。这条判断是 zip slip 和"工作区内"权限的
// 最后一道闸，宁可宽松一点也不能漏。
func withinRoot(root, target string) bool {
	absRoot, err1 := filepath.Abs(root)
	absTarget, err2 := filepath.Abs(target)
	if err1 != nil || err2 != nil {
		return false
	}
	if pathWithin(absRoot, absTarget) {
		// 字符串前缀对上还不够：工作区里可以放一个 junction 指到 C:\，
		// 也可以把 C:\Windows 写成 C:\WINDOW~1 这种 8.3 短名绕开前缀比较。
		// 再做一次真实路径比较，两边都通过才算在范围内。
		return pathWithin(realPath(absRoot), realPath(absTarget))
	}
	// 前缀没对上，但如果真实路径对上了就放行：用户把工作区写成
	// C:\PROGRA~1\ws、而请求带的是长名（或反过来）是最常见的误判来源。
	rr, rt := realPath(absRoot), realPath(absTarget)
	if rr == absRoot && rt == absTarget {
		return false
	}
	return pathWithin(rr, rt)
}

// withinRootFast 是 withinRoot 的纯字符串版本，不碰文件系统。
//
// 只给"已经确定在 root 之内、正在遍历"的热循环用（比如产物收集按目录
// 递归时逐个文件判断）。边界判定一律走 withinRoot。
func withinRootFast(root, target string) bool {
	absRoot, err1 := filepath.Abs(root)
	absTarget, err2 := filepath.Abs(target)
	if err1 != nil || err2 != nil {
		return false
	}
	return pathWithin(absRoot, absTarget)
}

// sameDir 判断两个路径是不是同一个目录：Clean 归一化之后按 Windows 的
// 规则做大小写不敏感比较。工作目录防并发、信任键的比较都用它——
// 字节级相等在 Windows 上是错的：C:\WS\Proj 和 c:\ws\proj 是同一个目录，
// 严格比较会让两个任务并发跑进同一工程，互相覆盖产物和签名文件。
// 不含 8.3 短名换算（那要碰文件系统）；对防并发而言，提交时两边都来自
// 同一种写法，且路径守卫已经保证在 WorkspaceRoot 内，风险可控。
func sameDir(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	return strings.ToLower(filepath.Clean(a)) == strings.ToLower(filepath.Clean(b))
}

// pathWithin 只做归一化后的前缀比较。
func pathWithin(root, target string) bool {
	norm := func(p string) string {
		p = strings.ReplaceAll(p, `\`, "/")
		p = strings.ToLower(p)
		return strings.TrimSuffix(p, "/")
	}
	r := norm(root)
	t := norm(target)
	if t == r {
		return true
	}
	return strings.HasPrefix(t, r+"/")
}

// realPath 尽量解析出文件的真实路径：展开 junction / 符号链接，
// 顺带把 8.3 短名换成磁盘上的长名。
//
// 目标还不存在时（新建任务目录、解压前的落点），从深到浅找到第一个
// 存在的前缀做解析，再把剩下的部分原样拼回去。
func realPath(p string) string {
	if p == "" {
		return ""
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return p
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return resolved
	}
	dir := abs
	var rest []string
	for {
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		rest = append([]string{filepath.Base(dir)}, rest...)
		dir = parent
		if _, err := os.Lstat(dir); err != nil {
			continue
		}
		if resolved, err := filepath.EvalSymlinks(dir); err == nil {
			parts := append([]string{resolved}, rest...)
			return filepath.Join(parts...)
		}
		break
	}
	return abs
}
