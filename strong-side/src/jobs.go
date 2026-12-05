package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Job states.
const (
	StatePending  = "pending_approval"
	StateApproved = "approved"
	StateRejected = "rejected"
	StateExpired  = "expired"
	StateRunning  = "running"
	StateDone     = "done"
	StateFailed   = "failed"
	StateCanceled = "canceled"
)

// maxPendingApprovals 是同时允许挂着等确认的任务数。
// 每个待确认任务在强机上都是一个真实弹窗，堆太多用户就没法正常用电脑了。
const maxPendingApprovals = 6

// permRank 把权限档换成可以比较大小的序号。数值越大放得越开。
func permRank(p string) int {
	switch p {
	case "full":
		return 2
	case "workspace":
		return 1
	default: // readonly 或任何没见过的值
		return 0
	}
}

// Job is the durable record of one remote task.
type Job struct {
	ID         string     `json:"id"`
	Name       string     `json:"name"`
	Kind       string     `json:"kind"` // render | build | provision | script
	Command    string     `json:"command"`
	WorkDir    string     `json:"workDir"`
	Permission string     `json:"permission"`
	State      string     `json:"state"`
	CreatedAt  time.Time  `json:"createdAt"`
	StartedAt  *time.Time `json:"startedAt,omitempty"`
	FinishedAt *time.Time `json:"finishedAt,omitempty"`
	ExitCode   int        `json:"exitCode"`
	PID        int        `json:"pid"`
	FrameCur   int        `json:"frameCur"`
	FrameStart int        `json:"frameStart"`
	FrameEnd   int        `json:"frameEnd"`
	Progress   int        `json:"progress"`
	Error      string     `json:"error,omitempty"`
	OutputDir  string     `json:"outputDir"`

	// 构建类任务专用
	Artifacts    []string          `json:"artifacts,omitempty"`    // 产物 glob
	Env          map[string]string `json:"env,omitempty"`          // 额外环境变量
	Target       string            `json:"target,omitempty"`       // go / rust / android ...
	Mode         string            `json:"mode,omitempty"`         // debug / release
	ProgressNote string            `json:"progressNote,omitempty"` // "正在执行 :app:compileDebugKotlin"
	Diagnostics  []string          `json:"diagnostics,omitempty"`  // 从日志里抓出来的错误行
	DiagSummary  string            `json:"diagSummary,omitempty"`  // 一句话结论
	ArtifactList []string          `json:"artifactList,omitempty"` // 实际归档到的相对路径
	ApprovedBy   string            `json:"approvedBy,omitempty"`   // user | trust-window
	Warnings     []string          `json:"warnings,omitempty"`     // 非致命提示，比如"危险命令已撤销信任"
	LogBytes     int64             `json:"logBytes,omitempty"`
}

// SubmitRequest is the JSON body of POST /api/jobs.
type SubmitRequest struct {
	Name       string            `json:"name"`
	Kind       string            `json:"kind"`
	Command    string            `json:"command"`
	WorkDir    string            `json:"workDir"`
	Permission string            `json:"permission"`
	FrameStart int               `json:"frameStart"`
	FrameEnd   int               `json:"frameEnd"`
	Artifacts  []string          `json:"artifacts"`
	Env        map[string]string `json:"env"`
	Target     string            `json:"target"`
	Mode       string            `json:"mode"`
	// TrustMinutes > 0 表示如果用户批准，同时开启这么长的信任窗口。
	TrustMinutes int `json:"trustMinutes"`
}

// JobManager owns the job table, the running processes and the approval gate.
type JobManager struct {
	mu         sync.Mutex
	jobs       map[string]*Job
	procs      map[string]*exec.Cmd
	running    int
	approvalFn func(*Job) (result string, perm string, trustMinutes int)
	// approvalMu 保证同一时刻只有一个确认弹窗。
	// 每个待确认任务都会自己起一个协程去弹窗，两个任务同时到就会叠两个
	// 窗口，用户在下面那个点"允许"时上面那个还挡着，很容易点错。
	approvalMu sync.Mutex
}

func NewJobManager() *JobManager {
	return &JobManager{
		jobs:  make(map[string]*Job),
		procs: make(map[string]*exec.Cmd),
	}
}

// clone 深拷贝一份任务记录。HTTP 处理器在锁外序列化它，
// 必须拿副本，否则会跟进度协程读写同一块内存。
func (j *Job) clone() *Job {
	c := *j
	c.Artifacts = append([]string(nil), j.Artifacts...)
	c.Diagnostics = append([]string(nil), j.Diagnostics...)
	c.ArtifactList = append([]string(nil), j.ArtifactList...)
	c.Warnings = append([]string(nil), j.Warnings...)
	if j.Env != nil {
		c.Env = make(map[string]string, len(j.Env))
		for k, v := range j.Env {
			c.Env[k] = v
		}
	}
	return &c
}

// redacted 返回把敏感 Env 值脱敏后的副本。
//
// Android 签名密码按约定走环境变量注入（STORE_PASSWORD 等），而 List/Get
// 的返回值会被弱机原文打印进会话、写进日志。值本身留在内存里不受影响，
// 这里只是不给"通过 /api/jobs 读回密码"的机会。
func (j *Job) redacted() *Job {
	c := j.clone()
	if len(c.Env) > 0 {
		out := make(map[string]string, len(c.Env))
		for k, v := range c.Env {
			if secretEnvRe.MatchString(k) && v != "" {
				out[k] = "******（已脱敏，值仍会注入任务进程）"
				continue
			}
			out[k] = v
		}
		c.Env = out
	}
	return c
}

// secretEnvRe 匹配名字里带密码/密钥/令牌的环境变量。
var secretEnvRe = regexp.MustCompile(`(?i)password|passwd|secret|token|api[_-]?key`)

// persistable 返回落盘用的副本：Env 整个剥离。
//
// 任务执行只用内存里的这份 Job；进程重启后 running 任务的 Env 本来就
// 不会恢复（任务直接判失败），把它写进 job.json 除了让明文密码在
// %LOCALAPPDATA% 里长住之外没有任何用处。
func (j *Job) persistable() *Job {
	c := j.clone()
	c.Env = nil
	return c
}

func jobDir(id string) string { return filepath.Join(jobsDir, id) }

// newJobID 拼一个随机后缀。
//
// Windows 上 time.Now() 的实际精度只有 1-15ms，同一 tick 内提交的两个同名
// 任务会拿到同一个 ID：后者覆盖 map 里的前者，两个 goroutine 共用一个 job
// 目录，run.bat 互相截断、日志互相覆盖，其中一个还永远取消不掉。
func newJobID(name string) string {
	base := sanitizeSegment(name)
	if base == "" {
		base = "job"
	}
	b := make([]byte, 3)
	if _, err := rand.Read(b); err != nil {
		// 随机源不可用时至少还有纳秒级时间戳，比固定 ID 好
		return fmt.Sprintf("%s-%d", base, time.Now().UnixNano())
	}
	return fmt.Sprintf("%s-%d-%s", base, time.Now().UnixNano(), hex.EncodeToString(b))
}

// save 在锁内完成"序列化 + 落盘"，中途不放手。
//
// 之前只把 Marshal 放在锁里、写盘放在锁外，两个协程会交错成：
// 进度协程 marshal(旧) → 收尾 marshal(新) → 收尾写盘(新) → 进度写盘(旧)。
// 结果磁盘上的 job.json 退回 running，重启后这条任务被判失败，而进程不重启
// 的话弱机永远看到 running。写盘只阻塞几毫秒（job.json 很小），换来的是
// "磁盘上的顺序 = 内存里的顺序"。
//
// 落盘仍走 writeFileAtomic：进程在写一半时被杀也不会留下半截 JSON。
func (m *JobManager) save(j *Job) {
	m.mu.Lock()
	defer m.mu.Unlock()
	// Env 不落盘：签名密码这类值不能在磁盘上留明文。
	raw, err := json.MarshalIndent(j.persistable(), "", "  ")
	if err != nil {
		return
	}
	dir := jobDir(j.ID)
	_ = os.MkdirAll(dir, 0o755)
	_ = writeFileAtomic(filepath.Join(dir, "job.json"), raw, 0o644)
}

func (m *JobManager) loadAll() {
	entries, err := os.ReadDir(jobsDir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(jobsDir, e.Name(), "job.json"))
		if err != nil {
			continue
		}
		var j Job
		if json.Unmarshal(raw, &j) != nil || j.ID == "" {
			continue
		}
		// A job that was running when the process died can never resume.
		if j.State == StateRunning || j.State == StateApproved {
			// 进程还活着：强机被任务管理器结束/崩溃时，cmd.exe 和它拉起来的
			// gradle / npm / rustc 会继续跑。重启后再照常启动新任务，两个进程
			// 会同时写同一个工程，产物和源码互相踩。
			reapStaleProcess(j.PID, filepath.Join(jobsDir, j.ID, "run.cmd"))
			j.State = StateFailed
			j.Error = "executor restarted while the job was running"
			now := time.Now()
			j.FinishedAt = &now
			m.save(&j)
		}
		// 重启前还在等确认的任务：弹窗早就没了，没人会再点它。
		// 留着 pending 会让弱机永远轮询下去，直接判作废。
		if j.State == StatePending {
			j.State = StateExpired
			j.Error = "强机程序重启，等待中的审批已作废，请重新提交"
			now := time.Now()
			j.FinishedAt = &now
			m.save(&j)
		}
		// 终态且超过 7 天的任务目录直接删掉：run.log 对渲染/构建任务可达
		// 几百 MB，程序常驻几个月这里能吃掉几十 GB。工作区里的工程和产物
		// 不动，只回收 appDir/jobs/<id> 这份"任务记录"。
		if j.FinishedAt != nil && isTerminalState(j.State) &&
			time.Since(*j.FinishedAt) > 7*24*time.Hour {
			_ = os.RemoveAll(filepath.Join(jobsDir, e.Name()))
			continue
		}
		// 被拒绝/超时/崩溃的任务不会走 prepareBuild，同步过来的明文签名
		// 密码就留在磁盘上了，这里顺手清掉。
		sweepSigningSecrets(j.WorkDir)
		// 产物归档时旧目录会改名成 output.old-<nano> 暂存。正常流程里它们
		// 会被删掉，但"复制失败保留上一版"的分支会故意留着 —— 那条路径
		// 没人回收，攒几次就能把磁盘吃掉。
		pruneOldOutputs(j.WorkDir)
		m.jobs[j.ID] = &j
	}
}

// isTerminalState 报告一个状态是不是不会再变化。
func isTerminalState(s string) bool {
	switch s {
	case StateDone, StateFailed, StateExpired, StateRejected, StateCanceled:
		return true
	}
	return false
}

// reapStaleProcess 收掉上一轮遗留的任务进程。
//
// 只按 PID 就 kill 是不安全的：重启后 PID 会被复用，可能杀掉用户自己的程序。
// 镜像名校验（cmd.exe）也不够——用户自己的脚本窗口同样是 cmd.exe。
// 所以还要用 PowerShell 取这个 PID 的完整命令行，确认里面带着本任务的
// run.cmd 路径才动手。三道都对不上宁可放过，遗留进程最多多跑一会儿。
func reapStaleProcess(pid int, marker string) {
	if pid <= 0 || pid == os.Getpid() {
		return
	}
	out, err := exec.Command("tasklist", "/FI", fmt.Sprintf("PID eq %d", pid), "/FO", "CSV", "/NH").Output()
	if err != nil {
		return
	}
	if !strings.HasPrefix(strings.ToLower(strings.TrimSpace(string(out))), `"cmd.exe"`) {
		return
	}
	// 第二道：命令行里必须出现这个任务的 run.cmd。镜像名谁都能是 cmd.exe，
	// 命令行特征才区分得了"我们的任务"和用户自己开的窗口。
	script := strings.ToLower(marker)
	if script != "" {
		ps := fmt.Sprintf(
			`(Get-CimInstance Win32_Process -Filter "ProcessId=%d").CommandLine`, pid)
		cl := strings.ToLower(runPS(ps))
		if cl == "" || !strings.Contains(cl, script) {
			logf("PID %d 现在跑的不是本任务的进程（命令行不含 %s），跳过回收", pid, marker)
			return
		}
	}
	logf("回收上一轮遗留的任务进程 pid=%d", pid)
	killTree(pid)
}

// pruneOldOutputs 回收超过一天的 output.old-* 目录。
func pruneOldOutputs(workDir string) {
	if workDir == "" {
		return
	}
	ms, err := filepath.Glob(filepath.Join(workDir, "output.old-*"))
	if err != nil {
		return
	}
	cutoff := time.Now().Add(-24 * time.Hour)
	for _, p := range ms {
		if st, err := os.Stat(p); err == nil && st.ModTime().After(cutoff) {
			continue
		}
		_ = os.RemoveAll(p)
	}
}

// sweepSigningSecrets 删除工作区里残留的明文签名材料。
//
// 弱机同步时会把 .dsh-signing/ 整个传过来：里面既有 signing.json（明文
// storePassword / keyPassword），也有 keystore 本身（私钥）。正常流程里
// prepareBuild 用它们生成 keystore.properties 后就把 signing.json 删掉；
// 但用户拒绝、审批超时、程序被强杀时这条路径压根不执行，明文和私钥就会
// 长期躺在强机磁盘上，下次同步还会再传一遍。
//
// 整个目录都清掉是安全的：它是同步过来的副本，弱机那边还有原件，下一次
// 构建会重新传。留一份私钥在别人（哪怕是自己另一台）机器上没有任何好处。
func sweepSigningSecrets(workDir string) {
	if workDir == "" {
		return
	}
	stage := filepath.Join(workDir, ".dsh-signing")
	if st, err := os.Stat(stage); err != nil || !st.IsDir() {
		return
	}
	if os.RemoveAll(stage) == nil {
		logf("已清理残留的签名材料：%s", stage)
	}
}

// Get 返回任务副本。调用方拿到的对象不会再被后台协程改动。
func (m *JobManager) Get(id string) *Job {
	m.mu.Lock()
	defer m.mu.Unlock()
	if j := m.jobs[id]; j != nil {
		// 对外只给脱敏副本：签名密码这类 Env 值不能被读回
		return j.redacted()
	}
	return nil
}

// getLive 只在管理器内部用：返回真实指针，调用方必须自己持锁。
func (m *JobManager) getLive(id string) *Job {
	return m.jobs[id]
}

func (m *JobManager) List() []*Job {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]*Job, 0, len(m.jobs))
	for _, j := range m.jobs {
		out = append(out, j.redacted())
	}
	return out
}

func (m *JobManager) Busy() bool {
	maxConc := cfgSnapshot().MaxConcurrent
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.running >= maxConc
}

// normalizeKind 把外部传进来的任务类型收敛到已知的几种。
// 不认识的一律当 script，走最保守的每次确认。
func normalizeKind(k string) string {
	switch strings.ToLower(strings.TrimSpace(k)) {
	case "render", "blender":
		return "render"
	case "build", "compile":
		return "build"
	case "provision", "install":
		return "provision"
	default:
		return "script"
	}
}

// Submit validates, persists and then asks the user (through approvalFn)
// before anything is executed.
func (m *JobManager) Submit(req SubmitRequest) (*Job, error) {
	c := cfgSnapshot()
	if strings.TrimSpace(req.Command) == "" {
		return nil, errors.New("命令为空")
	}
	// 命令里带裸换行的，写进 run.bat 会变成多行分别执行：信任窗口的命令
	// 指纹把换行折成空格，"gradlew\r\nmalware" 和 "gradlew malware" 指纹
	// 相同、行为完全不同。这种命令一律不收，多行意图请拆成多次提交。
	if strings.ContainsAny(req.Command, "\r\n") {
		return nil, errors.New("命令里不能有换行；多条命令请拆成多次提交，或写成一行")
	}
	if c.Permission == "readonly" {
		return nil, errors.New("强机当前处于只读模式，拒绝执行任何任务")
	}
	perm := req.Permission
	if perm == "" {
		perm = c.Permission
	}
	switch perm {
	case "workspace", "full":
	default:
		return nil, errors.New("提交时选择了只读档，任务不会被执行")
	}
	// 配置里的档位是"本机允许的最高档"，不是默认值。
	// 之前请求可以自己填 full，等于跳过强机上的设置把权限放到最大。
	if permRank(perm) > permRank(c.Permission) {
		return nil, fmt.Errorf(
			"强机当前最高只允许 %s 档，不能按 %s 档执行。"+
				"要放开请在强机的托盘菜单里调整权限档位",
			c.Permission, perm)
	}

	kind := normalizeKind(req.Kind)
	workDir := strings.TrimSpace(req.WorkDir)
	if workDir == "" {
		workDir = filepath.Join(c.WorkspaceRoot, "projects", sanitizeSegment(req.Name))
	} else if !filepath.IsAbs(workDir) {
		// 相对路径是相对工作区，而不是相对 exe 的启动目录，
		// 否则用户填 projects\foo 会被判成越界。
		workDir = filepath.Join(c.WorkspaceRoot, workDir)
	}
	if !withinRoot(c.WorkspaceRoot, workDir) {
		return nil, fmt.Errorf("工作目录必须位于 %s 之内", c.WorkspaceRoot)
	}
	// 目录等到真正执行时再建：提交阶段就 MkdirAll 等于"还没人点允许，
	// 工作区里已经多了一个目录"。路径合法性和目录是否存在是两件事，
	// withinRoot 对不存在的路径同样能判断。

	if perm == "workspace" {
		if bad, ok := findEscapingPath(req.Command, c.WorkspaceRoot, workDir); ok {
			return nil, fmt.Errorf(
				"命令里出现了工作区之外的路径 %s，workspace 档下拒绝执行。"+
					"输出路径请改到 %s 之内；如果只是想调用装在别处的程序，把程序名写进 PATH 再调用即可",
				bad, c.WorkspaceRoot)
		}
	}
	// 产物规则也要管：glob 里写 ../.. 能把扫描起点指到工作区外面，
	// 那等于给了一个读任意文件的接口。
	if len(req.Artifacts) > 64 {
		return nil, errors.New("产物规则太多（上限 64 条）")
	}
	for _, g := range req.Artifacts {
		if badArtifactGlob(g) {
			return nil, fmt.Errorf("产物规则 %q 不合法：只能是工作目录内的相对 glob，不能含 .. 或盘符", g)
		}
	}

	now := time.Now()
	j := &Job{
		ID:         newJobID(req.Name),
		Name:       strings.TrimSpace(req.Name),
		Kind:       kind,
		Command:    req.Command,
		WorkDir:    workDir,
		Permission: perm,
		State:      StatePending,
		CreatedAt:  now,
		FrameStart: req.FrameStart,
		FrameEnd:   req.FrameEnd,
		OutputDir:  filepath.Join(workDir, "output"),
		Artifacts:  append([]string(nil), req.Artifacts...),
		Target:     req.Target,
		Mode:       req.Mode,
	}
	if j.Name == "" {
		j.Name = "job"
	}
	if len(req.Env) > 0 {
		j.Env = make(map[string]string, len(req.Env))
		for k, v := range req.Env {
			j.Env[k] = v
		}
	}
	// 编译类没有可信的百分比，用 -1 表示"进度未知"，让弱机显示成不定态，
	// 而不是一个永远停在 0% 的假进度条。
	if kind == "build" || kind == "provision" {
		j.Progress = -1
	}

	// 危险命令先撤销这个工程的信任窗口，再走正常审批。
	// 只影响"免不免问"，不会直接拒绝执行。
	if danger := DangerousCommand(req.Command); danger != "" {
		TrustRevoke(workDir)
		j.Warnings = append(j.Warnings,
			fmt.Sprintf("命令里含有「%s」这类动作，已撤销该工程的信任窗口，本次需要你在强机上确认", danger))
	}

	// 编译类任务命中信任窗口时直接放行，不再打扰用户。
	// 带 Env 的任务不给命中：信任指纹只看命令文本，PATH 里插一个同步进
	// 工作区的目录（内放特洛伊 gradlew.bat）就能换掉真正执行的程序。
	autoApproved := false
	if kind == "build" && len(j.Warnings) == 0 && len(req.Env) == 0 {
		if ok, until := TrustCheck(workDir, perm, req.Command); ok {
			autoApproved = true
			j.Warnings = append(j.Warnings,
				fmt.Sprintf("这条命令在这个工程下处于信任窗口内（有效期至 %s），本次未弹窗", until.Format("15:04")))
		}
	}
	if autoApproved {
		j.State = StateApproved
		j.ApprovedBy = "trust-window"
	}

	// 所有字段都定下来之后再登记，避免 HTTP 读到半成品。
	m.mu.Lock()
	// 待确认的任务要有上限：每个 pending 都是一个真实弹窗，弱机可以
	// 连续提交把强机的屏幕铺满，用户根本没法操作。这个计数必须在锁里做，
	// 否则两个并发提交都会以为自己没超。
	pending := 0
	for _, x := range m.jobs {
		if x.State == StatePending {
			pending++
		}
	}
	if pending >= maxPendingApprovals {
		m.mu.Unlock()
		return nil, fmt.Errorf(
			"强机上已经有 %d 个任务在等确认，用户来不及点。"+
				"请先去强机处理掉弹出的窗口再提交", pending)
	}
	// 同一个工作目录不允许同时跑两个任务。
	// output/、local.properties、keystore.properties 都是按工作目录共用的：
	// 两个任务同时跑，一个收尾时把 output 改名重建，另一个正在往里写帧；
	// 签名文件也会互相覆盖又互相删除。MaxConcurrent>1 时这条尤其重要。
	for _, x := range m.jobs {
		// Windows 路径不区分大小写（也不区分 8.3 短名），字节级比较会让
		// C:\WS\Proj 和 c:\ws\proj 判成两个目录，绕过"同工程不许并发"的守卫。
		if !sameDir(x.WorkDir, workDir) {
			continue
		}
		if x.State == StateRunning || x.State == StatePending || x.State == StateApproved {
			state := x.State
			m.mu.Unlock()
			return nil, fmt.Errorf(
				"这个工作目录下已经有任务在跑（%s，状态 %s）。同一个工程同时只能有一个任务，"+
					"否则产物目录和签名文件会互相覆盖。等它结束或先取消它再提交",
				x.ID, state)
		}
	}
	m.jobs[j.ID] = j
	// 返回给 HTTP 的也是脱敏副本（提交响应里同样不该有明文密码）
	ret := j.redacted()
	m.mu.Unlock()
	m.save(j)

	if autoApproved {
		go m.run(j)
		return ret, nil
	}
	go m.awaitApproval(j)
	return ret, nil
}

func (m *JobManager) awaitApproval(j *Job) {
	c := cfgSnapshot()
	deadline := time.Duration(c.ApprovalTimeoutSec) * time.Second
	type answer struct {
		v     string
		perm  string
		trust int
	}
	ch := make(chan answer, 1)

	if m.approvalFn == nil {
		// headless / 没有托盘的一次性运行：没有任何界面能让人点确认。
		// 这时必须拒绝并说清原因，不能假装"用户拒绝了"。
		logf("任务 %s 需要人工确认，但当前没有确认界面，已拒绝", j.ID)
		m.mu.Lock()
		if j.State == StatePending {
			j.State = StateRejected
			j.Error = "强机以无界面模式运行（-headless），没有可以让用户点确认的窗口，" +
				"任何任务都不会执行。请在强机上用托盘模式启动 dsh-remote"
			now := time.Now()
			j.FinishedAt = &now
		}
		m.mu.Unlock()
		m.save(j)
		return
	}

	// 传副本：弹窗只读任务信息，不能直接摸正在被别的协程改的结构体。
	// 克隆本身也要在锁里做，否则会和 Cancel 的写入撞车。
	m.mu.Lock()
	snap := j.clone()
	m.mu.Unlock()

	go func() {
		// 串行化：同一时刻只让一个弹窗存在
		m.approvalMu.Lock()
		defer m.approvalMu.Unlock()
		// 排队期间任务可能已经被取消作废，别再弹窗了
		m.mu.Lock()
		gone := j.State != StatePending
		m.mu.Unlock()
		if gone {
			ch <- answer{v: "gone"}
			return
		}
		v, perm, trust := m.approvalFn(snap)
		ch <- answer{v: v, perm: perm, trust: trust}
	}()

	select {
	case a := <-ch:
		m.mu.Lock()
		// 用户在弹窗还开着的时候从弱机取消了任务，就不要再执行
		if j.State == StateCanceled || a.v == "gone" {
			m.mu.Unlock()
			m.save(j)
			return
		}
		if j.State != StatePending {
			// 外层超时已经把它判成 expired/rejected，弹窗晚到的结果不再生效
			m.mu.Unlock()
			return
		}
		switch a.v {
		case "approved":
			j.State = StateApproved
			j.ApprovedBy = "user"
			// 用户在弹窗里可能改了权限档，以弹窗的选择为准
			if a.perm != "" {
				j.Permission = a.perm
			}
		case "expired":
			j.State = StateExpired
			j.Error = "审批超时，任务作废"
			// 终态必须有结束时间：弱机以 FinishedAt 判断"这次轮询可以停了"，
			// 缺了它弱机会把这个任务永远轮询下去。
			now := time.Now()
			j.FinishedAt = &now
		default:
			j.State = StateRejected
			j.Error = "用户在强机上拒绝了这个任务"
			now := time.Now()
			j.FinishedAt = &now
		}
		approved := a.v == "approved"
		newPerm := j.Permission
		m.mu.Unlock()
		m.save(j)
		if approved {
			if a.trust > 0 && j.Kind == "build" {
				TrustGrant(j.WorkDir, newPerm, j.Command, j.ID, a.trust)
			}
			go m.run(j)
		}
	case <-time.After(deadline + 15*time.Second):
		// 比弹窗自己的倒计时多留 15 秒：弹窗会先到点、自己关掉并回报
		// "expired"。这里只是兜住"UI 线程忙到弹窗都没弹出来"的情况，
		// 两个计时器同时到点会让状态和窗口对不上。
		m.mu.Lock()
		if j.State == StatePending {
			j.State = StateExpired
			j.Error = "审批超时，任务作废"
			now := time.Now()
			j.FinishedAt = &now
		}
		m.mu.Unlock()
		m.save(j)
	}
}

func (m *JobManager) run(j *Job) {
	maxConc := cfgSnapshot().MaxConcurrent
	m.mu.Lock()
	if j.State == StateCanceled {
		m.mu.Unlock()
		return
	}
	if m.running >= maxConc {
		j.State = StateFailed
		j.Error = "强机已有任务在跑，队列已满"
		// 失败也要有结束时间和退出码，否则弱机那边看到的是
		// "失败但永远没有结束时间"，一直轮询下去。
		j.ExitCode = -1
		now := time.Now()
		j.FinishedAt = &now
		m.mu.Unlock()
		m.save(j)
		return
	}
	m.running++
	j.State = StateRunning
	now := time.Now()
	j.StartedAt = &now
	m.mu.Unlock()
	m.save(j)

	dir := jobDir(j.ID)
	_ = os.MkdirAll(dir, 0o755)
	// 工作目录在这里才建：提交阶段（还没人点允许）不该在工作区留下任何东西
	if err := os.MkdirAll(j.WorkDir, 0o755); err != nil {
		m.finish(j, -1, "无法创建工作目录: "+err.Error())
		return
	}
	if err := os.MkdirAll(j.OutputDir, 0o755); err != nil {
		m.finish(j, -1, "无法创建产物目录: "+err.Error())
		return
	}

	// 构建前的现场准备：补 local.properties、生成 keystore.properties。
	// 这些路径依赖强机自己的目录结构，只能在强机侧算。
	// 第二个返回值负责在任务结束后擦掉明文签名密码。
	prepareWarns, cleanupPrepare := prepareBuild(j)
	if cleanupPrepare != nil {
		defer cleanupPrepare()
	}
	// 本次用的 .ps1 安装脚本跑完就没用了，别留在工作区里
	defer cleanupProvisionScript(j.Command)
	if len(prepareWarns) > 0 {
		m.mu.Lock()
		j.Warnings = append(j.Warnings, prepareWarns...)
		m.mu.Unlock()
		m.save(j)
	}

	// 任务正文写进 run.bat，用 UTF-8 保存；再配一个纯 ASCII 的 run.cmd
	// 先 chcp 65001 再 call 它。这样命令里带中文（工程名、素材名）时，
	// cmd 不会按 GBK 去解释 UTF-8 字节。
	bat := filepath.Join(dir, "run.bat")
	var sb strings.Builder
	sb.WriteString("@echo off\r\n")
	for k, v := range j.Env {
		if !safeEnvEntry(k, v) {
			continue
		}
		sb.WriteString(`set "` + k + "=" + v + "\"\r\n")
	}
	// 进程的 CWD 已经由 cmd.Dir 设成工作目录，这里不再写 cd，
	// 减少中文路径出现在批处理里的机会。
	sb.WriteString(j.Command + "\r\n")
	// 显式透传退出码，确保 bat 里多条命令时取到最后一条的结果
	sb.WriteString("exit /b %errorlevel%\r\n")
	if err := os.WriteFile(bat, []byte(sb.String()), 0o600); err != nil {
		m.finish(j, -1, "无法写入执行脚本: "+err.Error())
		return
	}
	loader := filepath.Join(dir, "run.cmd")
	loaderBody := "@echo off\r\nchcp 65001 >nul\r\ncall \"%~dp0run.bat\"\r\nexit /b %errorlevel%\r\n"
	if err := os.WriteFile(loader, []byte(loaderBody), 0o644); err != nil {
		m.finish(j, -1, "无法写入启动脚本: "+err.Error())
		return
	}

	logFile := filepath.Join(dir, "run.log")
	f, err := os.OpenFile(logFile, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		m.finish(j, -1, "无法创建日志: "+err.Error())
		return
	}
	defer f.Close()

	cmd := exec.Command("cmd", "/d", "/c", loader)
	cmd.Dir = j.WorkDir
	cmd.Stdout = f
	cmd.Stderr = f
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	cmd.Env = mergeEnv(buildEnv(getToolchain(false)), j.Env)

	if err := cmd.Start(); err != nil {
		m.finish(j, -1, "启动失败: "+err.Error())
		return
	}

	m.mu.Lock()
	m.procs[j.ID] = cmd
	j.PID = cmd.Process.Pid
	// 启动这段时间里用户可能刚好取消了任务，补一刀，避免它继续跑
	canceledAfterStart := j.State == StateCanceled
	m.mu.Unlock()
	m.save(j)
	if canceledAfterStart {
		killTree(cmd.Process.Pid)
	}

	stop := make(chan struct{})
	go m.watchProgress(j, logFile, stop)

	// cmd.Wait 在没有 timeout 的情况下可能永远不返回：一个等输入的
	// 子进程、一个死锁的构建、一个自己 fork 出去又占着管道句柄的脚本，
	// 都会让任务永久停在 running。running 计数不归还，后续任务全被判
	// "队列已满"，弱机那边只能无限轮询。
	timeoutMin := cfgSnapshot().JobTimeoutMin
	waitDone := make(chan error, 1)
	go func() { waitDone <- cmd.Wait() }()

	var waitErr error
	timedOut := false
	if timeoutMin > 0 {
		timer := time.NewTimer(time.Duration(timeoutMin) * time.Minute)
		select {
		case waitErr = <-waitDone:
			timer.Stop()
		case <-timer.C:
			// 两个 case 同时就绪时 select 是随机选的：进程恰好在到点这一刻
			// 自己正常退出，也会走进这个分支。此时不能再按"超时"处理，
			// 否则一次成功的构建会被记成失败，产物也不收集。
			select {
			case waitErr = <-waitDone:
				// 抢在 kill 之前拿到了结果，说明进程已经结束
			default:
				timedOut = true
				killTree(cmd.Process.Pid)
				// taskkill /F 之后一般几百毫秒就退；这里再兜 30 秒，
				// 免得收尾流程被一个杀不掉的进程一直挂着。
				select {
				case waitErr = <-waitDone:
					// 退出码是 -1（被强杀）时仍是超时；如果它自己退了就是正常结束
					if waitErr == nil {
						timedOut = false
					}
				case <-time.After(30 * time.Second):
					waitErr = errors.New("超时后进程仍未退出")
				}
			}
		}
	} else {
		waitErr = <-waitDone
	}
	close(stop)

	code := 0
	if waitErr != nil {
		if ee, ok := waitErr.(*exec.ExitError); ok {
			code = ee.ExitCode()
		} else {
			code = -1
		}
	}

	m.mu.Lock()
	delete(m.procs, j.ID)
	canceled := j.State == StateCanceled
	m.mu.Unlock()

	if canceled {
		m.finish(j, code, "用户已取消")
		return
	}
	if timedOut {
		m.finish(j, -1, fmt.Sprintf(
			"任务运行超过 %d 分钟仍未结束，已强制终止。如果这是正常的长任务（比如大场景渲染），"+
				"在强机托盘菜单里把「单任务超时」调大或设为不限制", timeoutMin))
		return
	}
	if code == 0 {
		m.finish(j, 0, "")
	} else {
		m.finish(j, code, fmt.Sprintf("进程退出码 %d", code))
	}
}

var (
	frameRe    = regexp.MustCompile(`Fra:(\d+)`)
	shortFrame = regexp.MustCompile(`(?i)frame[=\s:]+(\d+)`)
	gradleTask = regexp.MustCompile(`>\s*Task\s+:([\w:\-]+)`)
	msbuildPct = regexp.MustCompile(`\[\s*(\d{1,3})%\]`)
	rustCrate  = regexp.MustCompile(`Compiling\s+(\S+)`)
	goPkg      = regexp.MustCompile(`^#\s*(\S+)$`)
)

func (m *JobManager) watchProgress(j *Job, logPath string, stop <-chan struct{}) {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	kind := j.Kind

	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
			// 收尾协程可能已经把任务判成 done 并把 Progress 写成 100；
			// 这里再写一次旧值，弱机就会看到"已完成但进度 73%"。
			m.mu.Lock()
			stillRunning := j.State == StateRunning
			m.mu.Unlock()
			if !stillRunning {
				return
			}

			tail := readTail(logPath, 16384)
			if tail == "" {
				continue
			}

			var size int64
			if st, err := os.Stat(logPath); err == nil {
				size = st.Size()
			}

			switch kind {
			case "render":
				last := ""
				for _, mm := range frameRe.FindAllStringSubmatch(tail, -1) {
					last = mm[1]
				}
				if last == "" {
					for _, mm := range shortFrame.FindAllStringSubmatch(tail, -1) {
						last = mm[1]
					}
				}
				if last == "" {
					m.mu.Lock()
					if j.State != StateRunning {
						m.mu.Unlock()
						return
					}
					j.LogBytes = size
					m.mu.Unlock()
					continue
				}
				n, err := strconv.Atoi(last)
				if err != nil {
					continue
				}
				m.mu.Lock()
				if j.State != StateRunning {
					m.mu.Unlock()
					return
				}
				j.LogBytes = size
				if n != j.FrameCur {
					j.FrameCur = n
					if j.FrameEnd >= j.FrameStart && j.FrameEnd > 0 {
						span := j.FrameEnd - j.FrameStart + 1
						done := n - j.FrameStart + 1
						if span > 0 {
							j.Progress = clamp(done*100/span, 0, 100)
						}
					}
				}
				m.mu.Unlock()
				m.save(j)

			default:
				// 编译类：如实反映"正在干什么"，不伪造百分比。
				// 只有构建系统自己给出百分比（MSBuild）时才填进度。
				note := ""
				if mm := gradleTask.FindAllStringSubmatch(tail, -1); len(mm) > 0 {
					last := mm[len(mm)-1][1]
					note = "正在执行 :" + last
				} else if mm := rustCrate.FindAllStringSubmatch(tail, -1); len(mm) > 0 {
					note = "正在编译 " + mm[len(mm)-1][1]
				} else if mm := goPkg.FindAllStringSubmatch(tail, -1); len(mm) > 0 {
					note = "正在编译 " + mm[len(mm)-1][1]
				}

				pct := -1
				if mm := msbuildPct.FindAllStringSubmatch(tail, -1); len(mm) > 0 {
					if v, err := strconv.Atoi(mm[len(mm)-1][1]); err == nil {
						pct = v
					}
				}

				m.mu.Lock()
				if j.State != StateRunning {
					m.mu.Unlock()
					return
				}
				j.LogBytes = size
				if note != "" && note != j.ProgressNote {
					j.ProgressNote = note
				}
				if pct >= 0 && pct != j.Progress {
					j.Progress = pct
				}
				m.mu.Unlock()
				m.save(j)
			}
		}
	}
}

func (m *JobManager) finish(j *Job, code int, msg string) {
	logPath := filepath.Join(jobDir(j.ID), "run.log")
	var logSize int64
	if st, err := os.Stat(logPath); err == nil {
		logSize = st.Size()
	}

	// 失败时把关键错误行挑出来，弱机那边就不用拉两万行日志了。
	// 这一段只读日志文件，放在锁外做，别让长时间的读盘卡住状态查询。
	var diags []string
	var summary string
	if code != 0 {
		if text := readTail(logPath, 2<<20); text != "" {
			if d := extractDiagnostics(text, 20); len(d) > 0 {
				diags = d
				summary = classifyDiag(d)
			}
		}
	}

	// 构建成功后按约定规则把产物收进 output/，这样 fetch 只用一套逻辑。
	// 旧产物先挪开而不是直接删：万一产物规则一条都没命中，还能恢复回去，
	// 不会出现"构建成功但目录被清空"。
	var artifacts []string
	noArtifact := false
	failedCopy := 0
	keptOld := ""
	if code == 0 && len(j.Artifacts) > 0 {
		oldOut := ""
		if _, err := os.Stat(j.OutputDir); err == nil {
			candidate := fmt.Sprintf("%s.old-%d", j.OutputDir, time.Now().UnixNano())
			if err := os.Rename(j.OutputDir, candidate); err == nil {
				oldOut = candidate
			}
		}
		_ = os.MkdirAll(j.OutputDir, 0o755)
		list, failed := collectArtifacts(j.WorkDir, j.Artifacts, j.OutputDir)
		failedCopy = failed
		if len(list) > 0 {
			artifacts = list
			if failed > 0 {
				// 产物不完整时先留着上一版：至少用户手里还有一份能用的，
				// 而不是被半套新产物顶掉
				keptOld = oldOut
			} else if oldOut != "" {
				_ = os.RemoveAll(oldOut)
			}
		} else {
			noArtifact = true
			_ = os.RemoveAll(j.OutputDir)
			if oldOut != "" {
				_ = os.Rename(oldOut, j.OutputDir)
			}
		}
	}

	m.mu.Lock()
	j.LogBytes = logSize
	if len(diags) > 0 {
		j.Diagnostics = diags
		j.DiagSummary = summary
	}
	if len(artifacts) > 0 {
		j.ArtifactList = artifacts
	}
	if noArtifact {
		j.Warnings = append(j.Warnings,
			"构建返回成功，但按产物规则没找到任何文件。可能是输出路径和预期不同，检查命令里的输出参数")
	}
	if failedCopy > 0 {
		msg := fmt.Sprintf("%d 个产物复制失败（磁盘空间不足或文件被占用），这次收到的产物不完整", failedCopy)
		if keptOld != "" {
			msg += "；上一版产物保留在 " + filepath.Base(keptOld)
		}
		j.Warnings = append(j.Warnings, msg)
	}
	if j.State != StateCanceled {
		if code == 0 {
			j.State = StateDone
		} else {
			j.State = StateFailed
		}
	}
	j.ExitCode = code
	if msg != "" {
		j.Error = msg
	}
	if code == 0 {
		j.Progress = 100
	}
	now := time.Now()
	j.FinishedAt = &now
	m.running--
	if m.running < 0 {
		m.running = 0
	}
	m.mu.Unlock()
	m.save(j)
	// 任务结束后清掉明文签名材料（被拒绝/超时/取消的任务不会走 prepareBuild 的清理）
	sweepSigningSecrets(j.WorkDir)
}

// Cancel 取消一个任务。等待确认、已批准未启动、正在运行三种状态都能取消；
// 已经结束的任务返回错误，避免把 done 改成 canceled 造成误判。
func (m *JobManager) Cancel(id string) error {
	m.mu.Lock()
	j := m.getLive(id)
	if j == nil {
		m.mu.Unlock()
		return errors.New("任务不存在")
	}
	switch j.State {
	case StatePending, StateApproved:
		// 还没真正跑起来：只改状态。awaitApproval / run 都会在拿到锁后复查。
		j.State = StateCanceled
		j.Error = "用户取消（尚未开始）"
		now := time.Now()
		j.FinishedAt = &now
		m.mu.Unlock()
		m.save(j)
		return nil

	case StateRunning:
		pid := j.PID
		cmd := m.procs[id]
		j.State = StateCanceled
		j.Error = "用户取消"
		m.mu.Unlock()
		m.save(j)
		if cmd == nil || pid <= 0 {
			return nil
		}
		killTree(pid)
		return nil

	default:
		state := j.State
		m.mu.Unlock()
		return fmt.Errorf("任务已经结束（%s），不需要取消", state)
	}
}

func killTree(pid int) {
	_ = exec.Command("taskkill", "/PID", strconv.Itoa(pid), "/T", "/F").Run()
}

func (m *JobManager) CancelAll() {
	for _, j := range m.List() {
		switch j.State {
		case StateRunning, StatePending, StateApproved:
			_ = m.Cancel(j.ID)
		}
	}
}

// badArtifactGlob 拦住会扫到工作目录之外的产物规则。
func badArtifactGlob(g string) bool {
	g = strings.TrimSpace(g)
	if g == "" {
		return true
	}
	if filepath.IsAbs(g) || strings.HasPrefix(g, `\\`) || (len(g) >= 2 && g[1] == ':') {
		return true
	}
	for _, seg := range strings.Split(filepath.ToSlash(g), "/") {
		if seg == ".." {
			return true
		}
	}
	return false
}

// findEscapingPath returns the first absolute path in cmd that lives outside
// root. It is a guard against accidents, not a security boundary.
//
// workspace 档允许引用工作区之外**已经存在的文件**（典型是装在
// C:\Program Files 里的 blender.exe / ffmpeg.exe）。拦的是指向外部目录或
// 不存在路径的写法 —— 那两种几乎都是准备往工作区外面写东西。
var (
	// 正斜杠也要认：cmd 的多数内建命令（copy/type/mkdir）接受 C:/Windows/x，
	// 只写 `[a-z]:\\` 会把它整条放过。
	absPathRe = regexp.MustCompile(`(?i)(?:[a-z]:[/\\][^\s"']*|\\\\[^\s"']+)`)
	quotedRe  = regexp.MustCompile(`"([^"]*)"`)
	// 相对路径的 .. 穿越。absPathRe 只认盘符和 UNC，`..\..\Windows\x`
	// 完全匹配不到 —— workspace 档曾把这类命令整条放行。
	dotDotRe = regexp.MustCompile(`(?i)(?:\.\.[\\/])+[^\s"'|&<>;]*`)
	// 裸 .. 片段：dotDotRe 要求 .. 后面紧跟 \ 或 /，`cd .. & cd .. & cd ..`
	// 这种写法 .. 后面直接是空格/串尾，整条放行，能一路退出工作区。
	// 这里只认独立 token 的 ..（前后是空白、引号、管道符或串尾），
	// 不误伤 file..txt、version.. 之类的普通文件名。
	bareDotDotRe = regexp.MustCompile(`(?i)(?:^|[\s"'])\.\.(?:$|[\s"'&|<>;])`)
	// %USERPROFILE%\x 和 $env:TEMP\x 都是"看起来不是绝对路径"的绝对路径，
	// 展开之后才认得出来。
	winVarRe = regexp.MustCompile(`%([A-Za-z_][A-Za-z0-9_()]*)%`)
	psVarRe  = regexp.MustCompile(`(?i)\$\{?env:([A-Za-z_][A-Za-z0-9_()]*)\}?`)
)

// expandEnvRefs 把命令里的环境变量按**强机自己**的环境展开。
//
// 展开的意义在于判定而不是执行：`%TEMP%\x.txt` 在弹窗里看着像相对路径，
// 实际指向 C:\Users\...\Temp。不展开就会把它当成"工作区内的普通文件名"放行。
func expandEnvRefs(cmd string) string {
	cmd = winVarRe.ReplaceAllStringFunc(cmd, func(m string) string {
		name := m[1 : len(m)-1]
		if v := os.Getenv(name); v != "" {
			return v
		}
		return m
	})
	cmd = psVarRe.ReplaceAllStringFunc(cmd, func(m string) string {
		name := psVarRe.FindStringSubmatch(m)[1]
		if v := os.Getenv(name); v != "" {
			return v
		}
		return m
	})
	return cmd
}

// findEscapingPath 返回命令里第一个指向工作区外的路径。
// base 是相对路径的基准（任务的 workDir），通常比 root 深好几层。
func findEscapingPath(cmd, root, base string) (string, bool) {
	escaping := func(p string) bool {
		p = strings.TrimSpace(strings.Trim(p, `"'`))
		if len(p) < 3 {
			return false
		}
		isAbs := (p[1] == ':' && (p[2] == '\\' || p[2] == '/')) || strings.HasPrefix(p, `\\`)
		if !isAbs {
			return false
		}
		if withinRoot(root, p) || withinRoot(root, filepath.Dir(p)) {
			return false
		}
		if st, err := os.Stat(p); err == nil && st.Mode().IsRegular() {
			return false
		}
		return true
	}
	// 把 %VAR% / $env:VAR 先展开，再开始扫。
	cmd = expandEnvRefs(cmd)

	if base == "" {
		base = root
	}

	// scanBare 在"没有引号包裹"的空白分词环境下找绝对路径和 .. 穿越。
	scanBare := func(text string) (string, bool) {
		for _, p := range absPathRe.FindAllString(text, -1) {
			if escaping(p) {
				return p, true
			}
		}
		for _, p := range dotDotRe.FindAllString(text, -1) {
			resolved := filepath.Clean(filepath.Join(base, filepath.FromSlash(strings.ReplaceAll(p, `\`, `/`))))
			if !withinRoot(root, resolved) {
				return p, true
			}
		}
		// 裸 .. 当成相对片段按 base 解析。cmd 里多次 `cd ..` 的 cwd 是
		// 累加的（base 常常是工作区下两层的 projects\name，单次 .. 还在
		// 工作区内），所以把所有裸 .. 叠加后一起判定，才能抓住连退多层。
		if bare := bareDotDotRe.FindAllString(text, -1); len(bare) > 0 {
			ups := strings.Repeat(".."+string(filepath.Separator), len(bare))
			resolved := filepath.Clean(filepath.Join(base, filepath.FromSlash(strings.ReplaceAll(ups, `\`, `/`))))
			if !withinRoot(root, resolved) {
				return "..", true
			}
		}
		return "", false
	}

	// 先看引号里的内容：带空格的路径只会以引号形式出现，
	// 按空白切分会把 "C:\Program Files\..." 截成 "C:\Program"，
	// 结果把一条正常命令报成越界。
	//
	// 引号里还可能是**一整段嵌套命令**（cmd /c "..." 、powershell -Command "..."），
	// 里面的绝对路径同样要判，所以对引号内容再做一次裸扫描。
	for _, m := range quotedRe.FindAllStringSubmatch(cmd, -1) {
		if escaping(m[1]) {
			return m[1], true
		}
		if bad, ok := scanBare(m[1]); ok {
			return bad, true
		}
	}
	// 引号里的已经判过了，从命令里剔掉再做无引号扫描：
	// 不剔的话 "C:\Program Files\x.exe" 还是会被切成 "C:\Program"。
	stripped := quotedRe.ReplaceAllString(cmd, " ")
	if bad, ok := scanBare(stripped); ok {
		return bad, true
	}
	return "", false
}

// readTail 只读末尾 n 字节。构建日志可能有几百 MB，整读会把 GUI 进程
// 直接 OOM 掉（用户只看到程序消失）。
func readTail(path string, n int64) string {
	if n <= 0 {
		return ""
	}
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return ""
	}
	off := st.Size() - n
	if off < 0 {
		off = 0
	}
	buf := make([]byte, st.Size()-off)
	// ReadAt 读满返回 nil，读到文件尾返回 io.EOF —— 那是正常情况
	got, err := f.ReadAt(buf, off)
	if err != nil && err != io.EOF {
		return ""
	}
	if got <= 0 {
		return ""
	}
	return string(buf[:got])
}

func clamp(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

// safeEnvEntry 挡住会把 run.bat 写坏的值：引号、百分号、换行都会让 bat
// 的解析跑偏；^ 在行尾能吃掉后面的引号，同样会把脚本弄坏。
// 宁可丢掉这个变量也不能生成一个坏脚本。（这个变量照样会通过进程环境
// 传下去，只是不进批处理。）
func safeEnvEntry(k, v string) bool {
	if k == "" || strings.ContainsAny(k, " =\"%^\r\n\t") {
		return false
	}
	if strings.ContainsAny(v, "\"%^\r\n") {
		return false
	}
	return true
}

// mergeEnv 把任务自带的变量合并进基础环境，同名以任务为准。
func mergeEnv(base []string, extra map[string]string) []string {
	if len(extra) == 0 {
		return base
	}
	m := make(map[string]string, len(base)+len(extra))
	for _, kv := range base {
		i := strings.Index(kv, "=")
		if i <= 0 {
			continue
		}
		m[strings.ToUpper(kv[:i])] = kv
	}
	for k, v := range extra {
		m[strings.ToUpper(k)] = k + "=" + v
	}
	out := make([]string, 0, len(m))
	for _, kv := range m {
		out = append(out, kv)
	}
	return out
}
