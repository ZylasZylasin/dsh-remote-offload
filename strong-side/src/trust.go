package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// TrustEntry 是一段"这个工程 + 这条命令在 N 分钟内不用再问我"的授权。
//
// 绑定三样东西：工程根目录、权限档、以及**命令原文**。
// 只绑目录不绑命令的话，用户为 `gradlew assembleDebug` 打开的两小时窗口，
// 等于允许弱机在同一个目录里跑任意命令——包括一条被改坏的构建脚本。
// 同一条构建命令重复执行是真实场景，加上命令指纹不会影响正常用法。
type TrustEntry struct {
	Root       string    `json:"root"`
	Permission string    `json:"permission"`
	Command    string    `json:"command"`
	ExpiresAt  time.Time `json:"expiresAt"`
	GrantedBy  string    `json:"grantedBy"` // 批准它的那个任务 id
}

// maxTrustEntries 限制同时存在的信任条目数，防止无限增长。
const maxTrustEntries = 64

var trustStore struct {
	mu      sync.Mutex
	entries []TrustEntry
	loaded  bool
}

func trustPath() string { return filepath.Join(appDir, "trust.json") }

func trustLoadLocked() {
	if trustStore.loaded {
		return
	}
	trustStore.loaded = true
	raw, err := os.ReadFile(trustPath())
	if err != nil {
		return
	}
	var list []TrustEntry
	if json.Unmarshal(raw, &list) != nil {
		return
	}
	now := time.Now()
	for _, e := range list {
		if e.ExpiresAt.After(now) {
			trustStore.entries = append(trustStore.entries, e)
		}
	}
}

func trustSaveLocked() {
	raw, err := json.MarshalIndent(trustStore.entries, "", "  ")
	if err != nil {
		return
	}
	_ = writeFileAtomic(trustPath(), raw, 0o600)
}

func trustKey(root, perm string) (string, string) {
	return strings.ToLower(filepath.Clean(root)), perm
}

// normalizeCmd 把命令里的空白折成单空格再比较，
// 这样 "gradlew  assembleDebug" 和 "gradlew assembleDebug" 算同一条。
func normalizeCmd(cmd string) string {
	return strings.Join(strings.Fields(cmd), " ")
}

// TrustGrant 记录一段信任窗口。
func TrustGrant(root, perm, cmd, jobID string, minutes int) {
	if minutes <= 0 {
		return
	}
	trustStore.mu.Lock()
	defer trustStore.mu.Unlock()
	trustLoadLocked()

	r, p := trustKey(root, perm)
	c := normalizeCmd(cmd)
	exp := time.Now().Add(time.Duration(minutes) * time.Minute)
	for i := range trustStore.entries {
		if trustStore.entries[i].Root == r &&
			trustStore.entries[i].Permission == p &&
			trustStore.entries[i].Command == c {
			trustStore.entries[i].ExpiresAt = exp
			trustStore.entries[i].GrantedBy = jobID
			trustSaveLocked()
			return
		}
	}
	trustStore.entries = append(trustStore.entries, TrustEntry{
		Root: r, Permission: p, Command: c, ExpiresAt: exp, GrantedBy: jobID,
	})
	// 只保留最近的一批，条目本身也会随时间过期，这里只是兜住上限
	if len(trustStore.entries) > maxTrustEntries {
		trustStore.entries = trustStore.entries[len(trustStore.entries)-maxTrustEntries:]
	}
	trustSaveLocked()
}

// TrustCheck 判断这个工程 + 权限档 + 命令是否还在信任窗口内。
func TrustCheck(root, perm, cmd string) (bool, time.Time) {
	trustStore.mu.Lock()
	defer trustStore.mu.Unlock()
	trustLoadLocked()

	r, p := trustKey(root, perm)
	c := normalizeCmd(cmd)
	now := time.Now()
	kept := trustStore.entries[:0]
	var hit time.Time
	for _, e := range trustStore.entries {
		if !e.ExpiresAt.After(now) {
			continue
		}
		kept = append(kept, e)
		if e.Root == r && e.Permission == p && e.Command == c {
			hit = e.ExpiresAt
		}
	}
	if len(kept) != len(trustStore.entries) {
		trustStore.entries = kept
		trustSaveLocked()
	}
	return !hit.IsZero(), hit
}

// TrustRevoke 撤销某个工程的全部信任（危险命令触发时用）。
func TrustRevoke(root string) {
	trustStore.mu.Lock()
	defer trustStore.mu.Unlock()
	trustLoadLocked()

	r := strings.ToLower(filepath.Clean(root))
	kept := trustStore.entries[:0]
	for _, e := range trustStore.entries {
		if e.Root != r {
			kept = append(kept, e)
		}
	}
	trustStore.entries = kept
	trustSaveLocked()
}

func TrustClear() {
	trustStore.mu.Lock()
	defer trustStore.mu.Unlock()
	trustStore.loaded = true
	trustStore.entries = nil
	trustSaveLocked()
}

func TrustList() []TrustEntry {
	trustStore.mu.Lock()
	defer trustStore.mu.Unlock()
	trustLoadLocked()
	out := make([]TrustEntry, len(trustStore.entries))
	copy(out, trustStore.entries)
	return out
}

// dangerousPatterns 命中任意一条就作废信任窗口，重新弹窗。
// 注意这些模式只影响"是否免问"，不会直接拒绝执行 —— 最终还是人在弹窗里决定。
var dangerousPatterns = []struct {
	re   *regexp.Regexp
	what string
}{
	{regexp.MustCompile(`(?i)\b(del|erase)\s+/[a-z]*s`), "递归删除文件"},
	{regexp.MustCompile(`(?i)\b(rd|rmdir)\s+/s`), "递归删除目录"},
	{regexp.MustCompile(`(?i)\b(remove-item|ri|rm)\b[^|]*-(recurse|force)`), "递归删除文件"},
	{regexp.MustCompile(`(?i)\bformat\s+[a-z]:`), "格式化磁盘"},
	{regexp.MustCompile(`(?i)\bdiskpart\b`), "操作磁盘分区"},
	{regexp.MustCompile(`(?i)\breg\s+delete\b`), "删除注册表项"},
	{regexp.MustCompile(`(?i)\bbcdedit\b`), "修改启动配置"},
	{regexp.MustCompile(`(?i)\bvssadmin\b.*delete`), "删除卷影副本"},
	{regexp.MustCompile(`(?i)\bcipher\s+/w`), "擦除磁盘空闲区"},
	{regexp.MustCompile(`(?i)\bshutdown\b`), "关机或重启"},
	{regexp.MustCompile(`(?i)-e(nc|ncodedcommand)\b`), "执行编码后的 PowerShell"},
	{regexp.MustCompile(`(?i)frombase64string`), "解码后执行"},
	{regexp.MustCompile(`(?i)\b(iwr|invoke-webrequest|curl|wget)\b[^|]*\|\s*(iex|invoke-expression|sh|bash|powershell)`), "下载后直接执行"},
	{regexp.MustCompile(`(?i)\bschtasks\b.*\/create`), "创建计划任务"},
	{regexp.MustCompile(`(?i)\bsc\s+create\b`), "注册系统服务"},
	{regexp.MustCompile(`(?i)\bnet\s+user\b.*\/add`), "创建系统账户"},
	{regexp.MustCompile(`(?i)\bnet\s+localgroup\b`), "修改用户组"},
	{regexp.MustCompile(`(?i)\btakeown\b|\bicacls\b.*\/grant|\bcacls\b`), "改写文件权限"},
	{regexp.MustCompile(`(?i)\bmklink\b`), "创建目录联接或符号链接"},
	{regexp.MustCompile(`(?i)>+\s*[a-z]:\\windows`), "写入系统目录"},
	// 常见 LOLBin：系统自带、常被用来下载/解码/执行载荷，
	// 命中即作废信任窗口，重新弹窗让人确认。
	{regexp.MustCompile(`(?i)\bcertutil\b`), "调用 certutil（可下载或解码文件）"},
	{regexp.MustCompile(`(?i)\brundll32\b`), "调用 rundll32 执行动态链接库"},
	{regexp.MustCompile(`(?i)\bwmic\b`), "调用 wmic（可执行命令或查询远程主机）"},
	{regexp.MustCompile(`(?i)\bregsvr32\b`), "调用 regsvr32 注册动态链接库"},
	{regexp.MustCompile(`(?i)\bmshta\b`), "调用 mshta 执行脚本"},
}

// DangerousCommand 返回命中的危险动作描述，没命中返回空串。
func DangerousCommand(cmd string) string {
	for _, p := range dangerousPatterns {
		if p.re.MatchString(cmd) {
			return p.what
		}
	}
	return ""
}
