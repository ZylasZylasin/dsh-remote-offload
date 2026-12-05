package main

import (
	"context"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

// GPU is one adapter as reported by nvidia-smi.
type GPU struct {
	Name       string `json:"name"`
	Util       int    `json:"util"`
	MemUsedMB  int    `json:"memUsedMb"`
	MemTotalMB int    `json:"memTotalMb"`
}

// Disk is a fixed drive summary.
type Disk struct {
	Path    string `json:"path"`
	FreeGB  int    `json:"freeGb"`
	TotalGB int    `json:"totalGb"`
}

// Stats is the object returned by GET /api/status and embedded in the beacon.
type Stats struct {
	Host         string `json:"host"`
	Version      string `json:"version"`
	CPU          int    `json:"cpu"`
	MemPercent   int    `json:"memPercent"`
	MemTotalMB   int    `json:"memTotalMb"`
	GPUs         []GPU  `json:"gpus"`
	UserPresent  bool   `json:"userPresent"`
	Busy         bool   `json:"busy"`
	Permission   string `json:"permission"`
	Workspace    string `json:"workspace"`
	SleepACSec   int    `json:"sleepAcSec"`
	SleepDCSec   int    `json:"sleepDcSec"`
	Running      int    `json:"running"`
	Pending      int    `json:"pending"`
	UptimeSec    int64  `json:"uptimeSec"`
	Disks        []Disk `json:"disks"`
	BlenderPath  string `json:"blenderPath"`
	BlenderFound bool   `json:"blenderFound"`
	// 工具链摘要，由 handleStatus 填，便于弱机一眼看出能不能编东西
	ToolSummary []string `json:"toolSummary,omitempty"`
}

var startTime = time.Now()

var (
	kernel32                 = syscall.NewLazyDLL("kernel32.dll")
	procGlobalMemoryStatusEx = kernel32.NewProc("GlobalMemoryStatusEx")
)

type memoryStatusEx struct {
	Length               uint32
	MemoryLoad           uint32
	TotalPhys            uint64
	AvailPhys            uint64
	TotalPageFile        uint64
	AvailPageFile        uint64
	TotalVirtual         uint64
	AvailVirtual         uint64
	AvailExtendedVirtual uint64
}

func memInfo() (percent int, totalMB int) {
	var m memoryStatusEx
	m.Length = uint32(unsafe.Sizeof(m))
	r, _, _ := procGlobalMemoryStatusEx.Call(uintptr(unsafe.Pointer(&m)))
	if r == 0 {
		return 0, 0
	}
	return int(m.MemoryLoad), int(m.TotalPhys / 1024 / 1024)
}

// runPS executes a PowerShell one-liner with the console window hidden.
//
// 必须带超时：collectStats 拿着 statsCache.mu 调这里，任何一个挂住的
// PowerShell（被杀毒软件拖住、WMI 服务出毛病）都会把 /api/status、托盘
// tooltip、甚至新任务的提交全部无限阻塞。
func runPS(script string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "powershell", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-Command", script)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	out, err := cmd.Output()
	if err != nil && len(out) == 0 {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func cpuUsage() int {
	s := runPS("(Get-CimInstance Win32_Processor | Measure-Object -Property LoadPercentage -Average).Average")
	v, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil {
		return -1
	}
	return v
}

// 某些驱动/老卡会把利用率或显存报成 [N/A]，用宽松的字段匹配，
// 至少把显卡名字和能读到的数字留下来，不要整个显卡都消失。
var gpuLineRe = regexp.MustCompile(`^(.+?),\s*([^,]*),\s*([^,]*),\s*([^,]*)\s*$`)

func atoiLoose(s string) int {
	n, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil {
		return -1
	}
	return n
}

func gpuInfo() []GPU {
	path, err := exec.LookPath("nvidia-smi")
	if err != nil {
		return nil
	}
	cmd := exec.Command(path, "--query-gpu=name,utilization.gpu,memory.used,memory.total", "--format=csv,noheader,nounits")
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	out, err := cmd.Output()
	if err != nil {
		return nil
	}
	var gpus []GPU
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		m := gpuLineRe.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		util := atoiLoose(m[2])
		used := atoiLoose(m[3])
		total := atoiLoose(m[4])
		if util < 0 {
			util = 0
		}
		if used < 0 {
			used = 0
		}
		if total < 0 {
			total = 0
		}
		gpus = append(gpus, GPU{Name: strings.TrimSpace(m[1]), Util: util, MemUsedMB: used, MemTotalMB: total})
	}
	return gpus
}

func userPresent() bool {
	// One explorer.exe per interactive logon session. A non-zero count means
	// somebody is signed in to the desktop (possibly locked).
	s := runPS("(Get-Process explorer -ErrorAction SilentlyContinue | Measure-Object).Count")
	n, err := strconv.Atoi(strings.TrimSpace(s))
	return err == nil && n > 0
}

var (
	acIdxRe  = regexp.MustCompile(`(?i)Current\s+AC\s+Power\s+Setting\s+Index:\s*0x([0-9a-f]+)`)
	dcIdxRe  = regexp.MustCompile(`(?i)Current\s+DC\s+Power\s+Setting\s+Index:\s*0x([0-9a-f]+)`)
	anyHexRe = regexp.MustCompile(`0x([0-9a-fA-F]{1,8})`)
)

func parseHexSeconds(re *regexp.Regexp, text string) (int, bool) {
	m := re.FindStringSubmatch(text)
	if m == nil {
		return 0, false
	}
	v, err := strconv.ParseUint(m[1], 16, 32)
	if err != nil || v == 0xffffffff { // ffffffff = 不支持，不是 49 天
		return -1, false
	}
	return int(v), true
}

// sleepTimeouts reads the current power scheme's standby idle timeout for AC
// and DC. Values are seconds; 0 means "never", -1 means unknown.
//
// powercfg 的输出是本地化的（中文系统上写“当前交流电源设置索引”），
// 所以先按英文标签精确匹配，匹配不到再退回到"取最后两个 0x 值"——
// 在 STANDBYIDLE 的输出里，最后两行正是 AC、DC 的当前索引，
// 前面的最小/最大/步长值不会排在它们后面。
func sleepTimeouts() (ac int, dc int) {
	out := runPS(`powercfg /q SCHEME_CURRENT SUB_SLEEP STANDBYIDLE`)
	if out == "" {
		return -1, -1
	}
	ac, dc = -1, -1
	acOK, dcOK := false, false
	if v, ok := parseHexSeconds(acIdxRe, out); ok {
		ac, acOK = v, true
	}
	if v, ok := parseHexSeconds(dcIdxRe, out); ok {
		dc, dcOK = v, true
	}
	if acOK && dcOK {
		return ac, dc
	}

	var vals []int
	for _, m := range anyHexRe.FindAllStringSubmatch(out, -1) {
		v, err := strconv.ParseUint(m[1], 16, 32)
		if err != nil {
			continue
		}
		if v == 0xffffffff {
			vals = append(vals, -1)
			continue
		}
		vals = append(vals, int(v))
	}

	// 关键：只给"没解析出来"的那一侧找兜底值。
	// 以前是只要有一侧失败就整体回退到"最后两个 0x"，结果把已经解析正确
	// 的一侧也换成了 Possible Settings 里的值（常见 0x00000000），于是
	// SleepACSec 变成 0，睡眠警告直接消失 —— 这比没解析出来更危险。
	switch {
	case !acOK && !dcOK:
		if len(vals) >= 2 {
			ac, dc = vals[len(vals)-2], vals[len(vals)-1]
		} else if len(vals) == 1 {
			ac, dc = vals[0], vals[0]
		}
	case !acOK:
		if len(vals) >= 2 {
			ac = vals[len(vals)-2]
		}
	case !dcOK:
		if len(vals) >= 1 {
			dc = vals[len(vals)-1]
		}
	}
	return ac, dc
}

func disks() []Disk {
	out := runPS(`Get-CimInstance Win32_LogicalDisk -Filter "DriveType=3" | ForEach-Object { "$($_.DeviceID)|$([math]::Round($_.FreeSpace/1GB,0))|$([math]::Round($_.Size/1GB,0))" }`)
	if out == "" {
		return nil
	}
	var ds []Disk
	for _, line := range strings.Split(out, "\n") {
		parts := strings.Split(strings.TrimSpace(line), "|")
		if len(parts) != 3 {
			continue
		}
		free, _ := strconv.Atoi(parts[1])
		total, _ := strconv.Atoi(parts[2])
		ds = append(ds, Disk{Path: parts[0], FreeGB: free, TotalGB: total})
	}
	return ds
}

func collectStats(m *JobManager) Stats {
	c := cfgSnapshot()
	pct, total := memInfo()
	cpu := cpuUsage()
	gpus := gpuInfo()
	ac, dc := sleepTimeouts()

	running, pending := 0, 0
	for _, j := range m.List() {
		switch j.State {
		case StateRunning:
			running++
		case StatePending:
			pending++
		}
	}

	busy := running > 0 || pending > 0
	if cpu >= 45 {
		busy = true
	}
	for _, g := range gpus {
		if g.Util >= 20 || g.MemUsedMB >= 1024 {
			busy = true
		}
	}

	blender := c.BlenderPath
	if blender == "" {
		if p, err := exec.LookPath("blender"); err == nil {
			blender = p
		}
	}

	return Stats{
		Host:         c.HostName,
		Version:      Version,
		CPU:          cpu,
		MemPercent:   pct,
		MemTotalMB:   total,
		GPUs:         gpus,
		UserPresent:  userPresent(),
		Busy:         busy,
		Permission:   c.Permission,
		Workspace:    c.WorkspaceRoot,
		SleepACSec:   ac,
		SleepDCSec:   dc,
		Running:      running,
		Pending:      pending,
		UptimeSec:    int64(time.Since(startTime).Seconds()),
		Disks:        disks(),
		BlenderPath:  blender,
		BlenderFound: blender != "",
	}
}
