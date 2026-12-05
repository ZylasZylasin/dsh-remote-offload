package main

import (
	"archive/zip"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

var statsCache struct {
	mu         sync.Mutex
	at         time.Time
	v          Stats
	collecting bool // 是否有协程正在跑 collectStats（锁外执行）
}

func getStats() Stats {
	// 采集要起 4 个 PowerShell，最长可达一分钟。以前这里全程持锁，
	// 而审批弹窗前会同步调用它——状态采集一慢，用户点「允许」的窗口
	// 就跟着晚弹一分钟。改成：缓存新鲜就立刻返回；过期时只占一个
	// "正在采集"标志，把真正的采集放到锁外，其它调用方用旧值顶住，
	// 谁都不在 PowerShell 上阻塞。
	statsCache.mu.Lock()
	if time.Since(statsCache.at) < 15*time.Second || statsCache.collecting {
		v := statsCache.v
		statsCache.mu.Unlock()
		return v
	}
	statsCache.collecting = true
	statsCache.mu.Unlock()

	// 即使 collectStats 内部 panic，也必须把标志清掉，否则后续所有调用
	// 都以为"有人在采集"而永远返回空缓存。
	var v Stats
	func() {
		defer func() {
			if r := recover(); r != nil {
				logf("状态采集异常：%v", r)
			}
			statsCache.mu.Lock()
			statsCache.collecting = false
			statsCache.mu.Unlock()
		}()
		v = collectStats(jobManager)
		statsCache.mu.Lock()
		statsCache.at = time.Now()
		statsCache.v = v
		statsCache.mu.Unlock()
	}()
	return v
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

func authRequired(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		hdr := strings.TrimSpace(r.Header.Get("Authorization"))
		tok := hdr
		if len(hdr) > 7 && strings.EqualFold(hdr[:7], "Bearer ") {
			tok = strings.TrimSpace(hdr[7:])
		}
		expected := cfgSnapshot().Token
		if tok == "" || subtle.ConstantTimeCompare([]byte(tok), []byte(expected)) != 1 {
			writeErr(w, http.StatusUnauthorized, "令牌无效")
			return
		}
		h(w, r)
	}
}

// ---- pairing ----

var pairState struct {
	mu   sync.Mutex
	code string
	exp  time.Time
}

// pairGuard 拦住连续猜码。配对码只有 6 位，不设限的话几分钟就能穷举。
//
// 按来源 IP 分别计数。以前是单一全局计数：同网段任何一台设备连发 5 个错码
// 就能让这台机器 60 秒内对所有来源（包括主人自己正在配对的那台）返回 429，
// 而配对码本身只有 5 分钟有效期，正好卡在窗口里让人配不上。分 IP 之后恶意
// 来源只锁它自己，不影响别的机器正常配对。
var pairGuard struct {
	mu    sync.Mutex
	peers map[string]*pairFailState
}

type pairFailState struct {
	fails  int
	lockTo time.Time
}

// clientIP 取请求的来源 IP（去掉端口）。取不到时用一个固定占位键——
// 所有"无来源"的请求仍共享一份计数，但这种情况正常发生在同一台本机。
func clientIP(remoteAddr string) string {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		return remoteAddr
	}
	return host
}

func pairBlocked(ip string) bool {
	pairGuard.mu.Lock()
	defer pairGuard.mu.Unlock()
	st := pairGuard.peers[ip]
	return st != nil && time.Now().Before(st.lockTo)
}

func pairFailed(ip string) {
	pairGuard.mu.Lock()
	defer pairGuard.mu.Unlock()
	if pairGuard.peers == nil {
		pairGuard.peers = map[string]*pairFailState{}
	}
	st := pairGuard.peers[ip]
	if st == nil {
		st = &pairFailState{}
		pairGuard.peers[ip] = st
	}
	st.fails++
	if st.fails >= 5 {
		st.lockTo = time.Now().Add(60 * time.Second)
		st.fails = 0
		// 不作废当前配对码：错码锁定只挡尝试，码本身仍按 5 分钟有效期算。
		// 作废会变成"任何人连发 5 个错码就毁掉主人刚生成的码"的拒绝服务。
		logf("来源 %s 配对码连续输错 5 次，已锁定该来源 60 秒（配对码保持有效）", ip)
	}
	// 顺手清掉早已过期的条目，避免长时间运行的机器内存里堆满来源记录。
	for k, v := range pairGuard.peers {
		if v.fails == 0 && time.Now().After(v.lockTo) && k != ip {
			delete(pairGuard.peers, k)
		}
	}
}

func pairSucceeded(ip string) {
	pairGuard.mu.Lock()
	defer pairGuard.mu.Unlock()
	if st := pairGuard.peers[ip]; st != nil {
		st.fails = 0
	}
}

func newPairCode() string {
	pairState.mu.Lock()
	defer pairState.mu.Unlock()
	// 配对码是"知道就能拿令牌"的凭据，必须用密码学随机源。
	// 以前用时间纳秒取模，同秒内生成的码是可预测的。
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		// 随机源坏了就退到一个不可预测性更差但至少不会重复的方案，
		// 并把配对窗口压到最短，别让它长期可用。
		code := fmt.Sprintf("%06d", time.Now().UnixNano()%1000000)
		pairState.code = code
		pairState.exp = time.Now().Add(30 * time.Second)
		return code
	}
	code := fmt.Sprintf("%06d", binary.BigEndian.Uint32(b[:])%1000000)
	pairState.code = code
	pairState.exp = time.Now().Add(5 * time.Minute)
	return code
}

func matchPairCode(c string) bool {
	pairState.mu.Lock()
	defer pairState.mu.Unlock()
	if pairState.code == "" || time.Now().After(pairState.exp) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(c), []byte(pairState.code)) == 1
}

// ---- handlers ----

func handlePairInfo(w http.ResponseWriter, r *http.Request) {
	c := cfgSnapshot()
	writeJSON(w, 200, map[string]any{
		"app":     "dsh-remote",
		"host":    c.HostName,
		"port":    c.Port,
		"version": Version,
		"paired":  false,
	})
}

func handlePair(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, 405, "method not allowed")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	var body struct {
		Code string `json:"code"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, 400, "请求格式错误")
		return
	}
	ip := clientIP(r.RemoteAddr)
	if pairBlocked(ip) {
		writeErr(w, 429, "配对尝试过于频繁，请等一分钟，或重新生成配对码")
		return
	}
	if !matchPairCode(strings.TrimSpace(body.Code)) {
		pairFailed(ip)
		writeErr(w, 403, "配对码错误或已过期，请在强机托盘菜单重新生成")
		return
	}
	pairSucceeded(ip)
	pairState.mu.Lock()
	pairState.code = ""
	pairState.mu.Unlock()
	c := cfgSnapshot()
	writeJSON(w, 200, map[string]any{
		"token":   c.Token,
		"host":    c.HostName,
		"port":    c.Port,
		"version": Version,
	})
}

func handleHealth(w http.ResponseWriter, r *http.Request) {
	c := cfgSnapshot()
	writeJSON(w, 200, map[string]any{
		"app":     "dsh-remote",
		"version": Version,
		"host":    c.HostName,
		"ok":      true,
	})
}

// handleVerify 是发现链路的挑战应答端点：弱机发现一台"看起来是强机"的
// 地址后，发一个随机 nonce 过来，本机用访问令牌算 HMAC 回去。令牌本身
// 永远不出机，但只有真正拿着令牌的强机才能给出正确应答。
//
// 为什么需要它：UDP 广播的签名覆盖的是 host|port|ts，不含来源地址——
// 同网段的人抓一条合法广播、伪造源 IP 重放，弱机就会为攻击者的地址建一条
// "已验证"记录。有挑战应答之后，伪造者拿不到令牌就过不了这一关。
//
// 它故意不要求 Bearer：带着令牌去验证一个未确认的地址，等于把要保护
// 的东西先交出去。开放这个端点是安全的，有两个前提：① HMAC 对高熵令牌
// 无法离线爆破；② 签名消息必须和广播签名处于**不同的域**（各自带固定
// 前缀），否则这里会被当成广播签名预言机——nonce 填成 "host|port|ts"
// 就能换出一条能过弱机验签的广播。域前缀见 discovery.go 的 sigDomain*。
func handleVerify(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, 405, "method not allowed")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4<<10)
	var body struct {
		Nonce string `json:"nonce"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, 400, "请求格式错误")
		return
	}
	nonce := strings.TrimSpace(body.Nonce)
	// 长度约束：太短的 nonce 会让重放窗口变大，太长的纯粹是浪费
	if len(nonce) < 16 || len(nonce) > 128 {
		writeErr(w, 400, "nonce 长度必须在 16-128 之间")
		return
	}
	mac := hmac.New(sha256.New, []byte(cfgSnapshot().Token))
	mac.Write([]byte(sigDomainVerify + nonce))
	writeJSON(w, 200, map[string]string{
		"sig": hex.EncodeToString(mac.Sum(nil))[:32],
	})
}

func handleStatus(w http.ResponseWriter, r *http.Request) {
	st := getStats()
	// 顺带把工具链摘要塞进去，弱机一次请求就能判断"这台机器能不能干这活"
	rep := getToolchain(false)
	st.ToolSummary = summarizeTools(rep)
	writeJSON(w, 200, st)
}

// summarizeTools 把工具链压成几行字，避免 status 响应膨胀。
func summarizeTools(rep *ToolchainReport) []string {
	if rep == nil {
		return nil
	}
	var out []string
	for _, t := range rep.Tools {
		if !t.Found || t.Key == "winget" {
			continue
		}
		v := t.Version
		if v == "" {
			v = "已装"
		}
		out = append(out, t.Label+" "+v)
	}
	if rep.AndroidOK {
		out = append(out, "Android SDK "+rep.AndroidSDK)
	}
	return out
}

func handleToolchain(w http.ResponseWriter, r *http.Request) {
	force := r.URL.Query().Get("refresh") == "1"
	writeJSON(w, 200, getToolchain(force))
}

// handleBuildPlan 只做识别和规划，不执行任何东西。
func handleBuildPlan(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, 405, "method not allowed")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	var body struct {
		Dir    string `json:"dir"`
		Target string `json:"target"`
		Mode   string `json:"mode"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, 400, "请求格式错误: "+err.Error())
		return
	}
	rep := getToolchain(false)
	root := cfgSnapshot().WorkspaceRoot
	dir := body.Dir
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(root, dir)
	}
	// 只允许对工作区内的目录做识别：否则等于给了一个探测任意路径的接口
	if !withinRoot(root, dir) {
		writeErr(w, 403, "只能对强机工作区里的工程做构建规划")
		return
	}
	plan, err := planBuild(dir, body.Target, body.Mode, rep)
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	// 缺环境时把该装什么一并算出来，弱机可以直接拿去问用户
	if len(plan.Blockers) > 0 {
		comps := inferComponents(plan.Target)
		steps, mb, _ := PlanProvision(comps, rep)
		plan.Provision = &ProvisionSuggestion{Components: steps, TotalMB: mb}
	}
	writeJSON(w, 200, plan)
}

// handleProvisionPlan 只算"要装什么、多大"，不产生任何任务。
// 弱机在征求用户同意之前用它把体积和耗时说清楚。
func handleProvisionPlan(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, 405, "method not allowed")
		return
	}
	var comps []string
	for _, p := range strings.Split(r.URL.Query().Get("components"), ",") {
		if p = strings.TrimSpace(p); p != "" {
			comps = append(comps, p)
		}
	}
	if len(comps) == 0 {
		comps = inferComponents(strings.TrimSpace(r.URL.Query().Get("target")))
	}
	rep := getToolchain(false)
	steps, mb, unknown := PlanProvision(comps, rep)
	writeJSON(w, 200, map[string]any{
		"steps":    steps,
		"totalMb":  mb,
		"unknown":  unknown,
		"wingetOk": rep.WingetOK,
	})
}

// handleProvision 生成安装脚本并投递成 provision 任务。
func handleProvision(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, 405, "method not allowed")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	var body struct {
		Components []string `json:"components"`
		Target     string   `json:"target"`
		Permission string   `json:"permission"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, 400, "请求格式错误: "+err.Error())
		return
	}
	comps := body.Components
	if len(comps) == 0 && body.Target != "" {
		comps = inferComponents(body.Target)
	}
	if len(comps) == 0 {
		writeErr(w, 400, "要指定 components 或 target")
		return
	}
	rep := getToolchain(false)
	steps, _, unknown := PlanProvision(comps, rep)
	if len(unknown) > 0 {
		writeErr(w, 400, "不认识的组件："+strings.Join(unknown, "、")+
			"。可用组件：go / dotnet / node / java / rust / cmake / ninja / vcbuildtools / gradle / android-sdk / flutter")
		return
	}
	var pending []string
	for _, s := range steps {
		if s.Action == "install" {
			pending = append(pending, s.Key)
		}
	}
	if len(pending) == 0 {
		writeJSON(w, 200, map[string]any{
			"ok": true, "skipped": true,
			"message": "要装的组件都已经装好了，不需要再跑一遍",
		})
		return
	}

	script, err := writeProvisionScript(pending, rep)
	if err != nil {
		writeErr(w, 500, "无法生成安装脚本: "+err.Error())
		return
	}

	j, err := jobManager.Submit(SubmitRequest{
		Name:       "provision-" + strings.Join(pending, "-"),
		Kind:       "provision",
		Command:    `powershell -NoProfile -ExecutionPolicy Bypass -File "` + script + `"`,
		WorkDir:    cfgSnapshot().WorkspaceRoot,
		Permission: body.Permission,
	})
	if err != nil {
		// 脚本已经落到工作区了，提交失败就没人会用它，别留着
		_ = os.Remove(script)
		writeErr(w, 400, err.Error())
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{
		"job":        j,
		"installing": pending,
		"script":     script,
	})
}

func handleTrust(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, 200, map[string]any{
			"entries":        TrustList(),
			"defaultMinutes": cfgSnapshot().TrustWindowMin,
		})
	case http.MethodDelete:
		root := r.URL.Query().Get("root")
		if root == "" {
			TrustClear()
			writeJSON(w, 200, map[string]string{"state": "cleared"})
			return
		}
		TrustRevoke(root)
		writeJSON(w, 200, map[string]string{"state": "revoked", "root": root})
	default:
		writeErr(w, 405, "method not allowed")
	}
}

func handleJobs(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, 200, jobManager.List())
	case http.MethodPost:
		r.Body = http.MaxBytesReader(w, r.Body, 4<<20)
		var req SubmitRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeErr(w, 400, "请求格式错误: "+err.Error())
			return
		}
		j, err := jobManager.Submit(req)
		if err != nil {
			writeErr(w, 400, err.Error())
			return
		}
		// 返回 202：任务已登记，正在等强机上的人点确认
		writeJSON(w, http.StatusAccepted, j)
	default:
		writeErr(w, 405, "method not allowed")
	}
}

// validJobID 只放行我们生成的任务 id 形态（sanitizeSegment 的产物 + 随机后缀）。
// Get(id) 的 map 精确查找事实上已经挡住了 ../ 之类的穿越，但 /log、/files
// 等分支会把 id 拼进文件路径；在入口处显式校验，避免"靠间接条件保安全"这种
// 脆弱依赖——哪天 Get 改成模糊匹配，这里就成了目录穿越。
func validJobID(id string) bool {
	if id == "" || len(id) > 128 {
		return false
	}
	for _, r := range id {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			continue
		}
		return false
	}
	return true
}

func handleJobByID(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/api/jobs/")
	parts := strings.SplitN(rest, "/", 2)
	id := parts[0]
	sub := ""
	if len(parts) > 1 {
		sub = parts[1]
	}
	if !validJobID(id) {
		writeErr(w, 404, "任务不存在")
		return
	}
	j := jobManager.Get(id)
	if j == nil {
		writeErr(w, 404, "任务不存在")
		return
	}

	switch {
	case sub == "" && r.Method == http.MethodGet:
		writeJSON(w, 200, j)

	case sub == "" && r.Method == http.MethodDelete:
		if err := jobManager.Cancel(id); err != nil {
			writeErr(w, 400, err.Error())
			return
		}
		writeJSON(w, 200, map[string]string{"state": "canceled"})

	case sub == "log":
		tail := 120
		if v := r.URL.Query().Get("tail"); v != "" {
			if n, err := strconv.Atoi(v); err == nil && n > 0 {
				tail = n
			}
		}
		writeJSON(w, 200, map[string]string{
			"log": tailLines(filepath.Join(jobDir(id), "run.log"), tail),
		})

	case sub == "files":
		list := []map[string]any{}
		_ = filepath.Walk(j.OutputDir, func(p string, info os.FileInfo, err error) error {
			if err != nil || info == nil || info.IsDir() {
				return nil
			}
			rel, _ := filepath.Rel(j.OutputDir, p)
			list = append(list, map[string]any{
				"path": filepath.ToSlash(rel),
				"size": info.Size(),
				// mtime 让弱机能判断"同名同大小但内容变了"的重建产物：
				// 只比大小时，重新编译出的 exe/apk 会被当成已下载而跳过。
				"mtime": info.ModTime().Unix(),
			})
			return nil
		})
		writeJSON(w, 200, list)

	case sub == "file":
		rel := r.URL.Query().Get("path")
		if rel == "" {
			writeErr(w, 400, "缺少 path 参数")
			return
		}
		full := filepath.Join(j.OutputDir, filepath.FromSlash(rel))
		if !withinRoot(j.OutputDir, full) {
			writeErr(w, 403, "路径越界")
			return
		}
		f, err := os.Open(full)
		if err != nil {
			writeErr(w, 404, "文件不存在")
			return
		}
		defer f.Close()
		w.Header().Set("Content-Type", "application/octet-stream")
		http.ServeContent(w, r, filepath.Base(full), time.Now(), f)

	default:
		writeErr(w, 404, "未知端点")
	}
}

// handleSync accepts a zip of the project and unpacks it into the workspace.
//
// 解压先落到同级的临时目录，全部成功后才和正式目录换名。这样传了个坏包
// 也不会把上一次同步好的工程删掉——以前是先 RemoveAll 再解压，
// 一个损坏的 zip 就能让目标目录变成空的。
// syncLocks 按工程目录串行化同步。
//
// 两个同名 sync 并发时：A 把旧目录改名、新目录就位、删掉旧目录；
// B 随后又把 A 刚放进来的目录改名、换成自己的。A 已经收到 200，
// 它的文件却在几秒后被人静默删掉。没有工程级互斥时这类事故无法察觉。
var syncLocks sync.Map // lower(root) -> *sync.Mutex

func syncLockFor(root string) *sync.Mutex {
	v, _ := syncLocks.LoadOrStore(strings.ToLower(root), &sync.Mutex{})
	return v.(*sync.Mutex)
}

func handleSync(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, 405, "method not allowed")
		return
	}
	const maxUpload = int64(8) << 30
	// 上限必须在解析 multipart 之前套上：ParseMultipartForm 会把文件部分
	// 无上限地落到 %TEMP%，一个超大 body 能在被拒绝之前先把系统盘写满。
	r.Body = http.MaxBytesReader(w, r.Body, maxUpload+(32<<20))
	if err := r.ParseMultipartForm(64 << 20); err != nil {
		writeErr(w, 400, "解析上传失败: "+err.Error())
		return
	}
	if r.MultipartForm != nil {
		defer r.MultipartForm.RemoveAll()
	}
	rawName := strings.TrimSpace(r.FormValue("name"))
	if rawName == "" {
		writeErr(w, 400, "缺少项目名")
		return
	}
	name := sanitizeSegment(rawName)

	file, hdr, err := r.FormFile("archive")
	if err != nil {
		writeErr(w, 400, "缺少 archive 文件")
		return
	}
	defer file.Close()

	if hdr.Size > maxUpload {
		writeErr(w, 413, "压缩包超过 8GB，拒绝接收")
		return
	}

	root := filepath.Join(cfgSnapshot().WorkspaceRoot, "projects", name)
	lock := syncLockFor(root)
	if !lock.TryLock() {
		// 不排队：排队会让第二个请求等上几分钟，弱机那边的 HTTP 超时先到，
		// 结果两边都以为失败。直接告诉它"正在传"更清楚。
		writeErr(w, http.StatusConflict, "这个工程正在同步中，等上一次传完再试")
		return
	}
	defer lock.Unlock()
	pruneIncoming(root)

	stage := fmt.Sprintf("%s.incoming-%d", root, time.Now().UnixNano())
	if err := os.MkdirAll(stage, 0o755); err != nil {
		writeErr(w, 500, "无法创建临时目录")
		return
	}

	// 上传包先落在系统临时目录，不要写进 exe 所在目录：
	// exe 可能被放在 Program Files 这种普通用户没有写权限的地方，
	// 而一个 8GB 的临时文件也不该出现在用户双击的那个文件夹里。
	// 崩溃时残留的 upload-*.zip 由 pruneIncoming 之外的另一条路径处理不了，
	// 所以这里用进程 pid 命名，便于人工辨认。
	tmp := filepath.Join(os.TempDir(), fmt.Sprintf("dsh-remote-upload-%d.zip", time.Now().UnixNano()))
	out, err := os.Create(tmp)
	if err != nil {
		_ = os.RemoveAll(stage)
		writeErr(w, 500, "无法写临时文件")
		return
	}
	defer os.Remove(tmp)

	written, err := io.Copy(out, io.LimitReader(file, maxUpload+1))
	if err != nil {
		out.Close()
		_ = os.RemoveAll(stage)
		writeErr(w, 500, "写入失败: "+err.Error())
		return
	}
	out.Close()
	// hdr.Size 在分块上传时可能拿不到，这里按实际写入字节再判一次
	if written > maxUpload {
		_ = os.RemoveAll(stage)
		writeErr(w, 413, "压缩包超过 8GB，拒绝接收")
		return
	}

	zr, err := zip.OpenReader(tmp)
	if err != nil {
		_ = os.RemoveAll(stage)
		writeErr(w, 400, "压缩包无效: "+err.Error())
		return
	}
	defer zr.Close()

	var count int
	var total, declared int64
	var failed int
	var entries int
	for _, f := range zr.File {
		// 有些工具写出来的是反斜杠路径，统一成正斜杠再判断
		inner := strings.ReplaceAll(f.Name, `\`, "/")
		// Windows 上 CON/NUL/COM1 这类是设备名：以它为名创建"文件"要么失败，
		// 要么写入控制台，磁盘上根本没有文件；a.txt:evil 则是 NTFS 备用数据流，
		// 内容会藏进 ADS、普通目录列举里看不到。两者都能让"解出来的工程"和
		// 弱机以为的不一致，属于 zip 条目名的注入面，逐段挡掉。
		if badZipEntry(inner) {
			_ = os.RemoveAll(stage)
			writeErr(w, 400, "压缩包含非法文件名（Windows 保留设备名或 NTFS 数据流），拒绝接收")
			return
		}
		dest := filepath.Join(stage, filepath.FromSlash(inner))
		// stage 是我们刚 mkdir 出来的临时目录，里面不可能有 junction，
		// 所以这里用纯字符串判断就够了（20 万个条目逐个解析真实路径太慢）。
		if !withinRootFast(stage, dest) || hasDotDot(inner) {
			continue // zip slip guard
		}
		entries++
		if entries > 200000 {
			_ = os.RemoveAll(stage)
			writeErr(w, 413, "压缩包里文件数超过 20 万，拒绝接收")
			return
		}
		if f.FileInfo().IsDir() {
			_ = os.MkdirAll(dest, 0o755)
			continue
		}
		// 声明大小只能当"提前拒绝"的参考：zip 头里的 UncompressedSize64
		// 是攻击者写的，声明成 1KB、实际解出几百 GB 的压缩炸弹很常见。
		// 真正的上限按实际写盘字节算（见下面的 io.Copy）。
		declared += int64(f.UncompressedSize64)
		if declared > maxUpload {
			_ = os.RemoveAll(stage)
			writeErr(w, 413, "解压后体积超过 8GB，拒绝接收")
			return
		}
		if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
			failed++
			continue
		}
		rc, err := f.Open()
		if err != nil {
			failed++
			continue
		}
		dst, err := os.Create(dest)
		if err != nil {
			rc.Close()
			failed++
			continue
		}
		remaining := maxUpload - total
		if remaining <= 0 {
			dst.Close()
			rc.Close()
			_ = os.RemoveAll(stage)
			writeErr(w, 413, "解压后体积超过 8GB，拒绝接收")
			return
		}
		// 多读 1 字节用来判断"是否越界"，避免无限写盘
		written, copyErr := io.Copy(dst, io.LimitReader(rc, remaining+1))
		closeErr := dst.Close()
		rc.Close()
		if written > remaining {
			_ = os.RemoveAll(stage)
			writeErr(w, 413, "解压后体积超过 8GB，拒绝接收")
			return
		}
		total += written
		if copyErr != nil || closeErr != nil {
			// 磁盘满、无权限都会走到这里。绝不能当成成功继续换名，
			// 否则会用一个缺文件的目录替掉上一次同步好的工程。
			failed++
			continue
		}
		count++
	}
	if failed > 0 {
		_ = os.RemoveAll(stage)
		writeErr(w, 500, fmt.Sprintf("解压时有 %d 个文件写入失败（磁盘空间或权限问题），已保留原工程目录", failed))
		return
	}
	// 空包直接拒绝：换名会把上一次同步好的工程换成一个空目录，
	// 弱机那边的打包流程一旦出岔子就能把工程"同步"没。
	if count == 0 {
		_ = os.RemoveAll(stage)
		writeErr(w, 400, "压缩包里没有任何文件，已保留原工程目录。检查打包含的排除规则是否把文件全排掉了")
		return
	}

	// 换名：旧目录先挪开，新目录就位后再删掉旧的；失败就搬回去
	old := ""
	if _, statErr := os.Stat(root); statErr == nil {
		old = fmt.Sprintf("%s.old-%d", root, time.Now().UnixNano())
		if err := os.Rename(root, old); err != nil {
			_ = os.RemoveAll(stage)
			writeErr(w, 409, "旧工程目录正在被占用，换名失败："+err.Error())
			return
		}
	}
	if err := os.Rename(stage, root); err != nil {
		if old != "" {
			_ = os.Rename(old, root)
		}
		_ = os.RemoveAll(stage)
		writeErr(w, 500, "替换工程目录失败："+err.Error())
		return
	}
	if old != "" {
		_ = os.RemoveAll(old)
	}

	// 工程内容被换掉了，之前批准过的信任窗口不能再信：用户点「允许」时
	// 批的是当时那批文件里的构建脚本，现在同一目录里躺着的可能是另一批。
	// 不撤销的话，"一次审批 → 2 小时内任意代码执行"就是一条现成的通路。
	TrustRevoke(root)

	writeJSON(w, 200, map[string]any{
		"projectRoot": root,
		// sanitizeSegment 会把 a/b、a:b、ab 都映射成 ab，PROJ. 和 PROJ 也一样。
		// 把映射结果明确回给弱机，避免"以为在同步新工程、实际把旧工程换掉了"。
		"project": name,
		"files":   count,
		"bytes":   hdr.Size,
	})
}

// settingsForClient 返回给弱机看的设置快照。访问令牌是Bearer 凭据本身，
// 绝不出现在读取接口里——一旦进了代理日志、抓包记录或模型上下文就等于泄露；
// 需要令牌的只有配对接口（一次性、当场生成）。其余字段原样回给弱机判断状态。
func settingsForClient() Config {
	c := cfgSnapshot()
	c.Token = ""
	return c
}

func handleSettings(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		writeJSON(w, 200, settingsForClient())
		return
	}
	// 以前只对 GET 短路，PUT / DELETE 带个 body 也会被当成"改配置"执行。
	if r.Method != http.MethodPost {
		writeErr(w, 405, "method not allowed")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	var body struct {
		Permission    string `json:"permission"`
		ApprovalSec   int    `json:"approvalTimeoutSec"`
		MaxConcurrent int    `json:"maxConcurrent"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, 400, "请求格式错误")
		return
	}
	// 传了但不认识就报错，别静默忽略——弱机会以为切换成功了
	if body.Permission != "" {
		switch body.Permission {
		case "readonly", "workspace", "full":
		default:
			writeErr(w, 400, "permission 只能是 readonly / workspace / full")
			return
		}
		// 权限只能从远端收紧，不能放宽。
		// 令牌一旦泄漏，攻击者最想要的就是先把档位调到 full 再为所欲为；
		// 放宽必须由人坐在强机前、从托盘菜单里点，那条路上有本机确认。
		if cur := cfgSnapshot().Permission; permRank(body.Permission) > permRank(cur) {
			writeErr(w, 403, fmt.Sprintf(
				"强机当前是 %s 档，远程只能收紧不能放宽。"+
					"要提升到 %s 请在强机的托盘菜单里改", cur, body.Permission))
			return
		}
	}
	cur := cfgUpdate(func(c *Config) {
		switch body.Permission {
		case "readonly", "workspace", "full":
			c.Permission = body.Permission
		}
		if body.ApprovalSec > 30 && body.ApprovalSec <= 24*3600 {
			c.ApprovalTimeoutSec = body.ApprovalSec
		}
		if body.MaxConcurrent > 0 && body.MaxConcurrent <= 4 {
			c.MaxConcurrent = body.MaxConcurrent
		}
	})
	writeJSON(w, 200, cur)
}

// pruneIncoming 清理上次同步中断留下的临时目录（<root>.incoming-*）。
// 进程被强杀或断电时解压到一半的目录会一直留在工作区里，占空间也碍事。
func pruneIncoming(root string) {
	cutoff := time.Now().Add(-1 * time.Hour)
	ms, err := filepath.Glob(root + ".incoming-*")
	if err != nil {
		return
	}
	for _, p := range ms {
		if st, err := os.Stat(p); err == nil && st.ModTime().After(cutoff) {
			continue
		}
		_ = os.RemoveAll(p)
	}

	// <root>.old-* 是"换名到一半"留下的上一版工程。正常情况下会被删掉，
	// 但如果 rename(stage, root) 失败、而回滚的 rename 也失败（比如目录被
	// 占用），它就会一直躺在那里，每同步一次多一份完整工程。
	//
	// 只在 root 确实存在时才删：root 不存在意味着这份 old 就是唯一的副本，
	// 删掉等于把用户的工程弄丢。
	if _, err := os.Stat(root); err != nil {
		return
	}
	olds, err := filepath.Glob(root + ".old-*")
	if err != nil {
		return
	}
	for _, p := range olds {
		if st, err := os.Stat(p); err == nil && st.ModTime().After(cutoff) {
			continue
		}
		_ = os.RemoveAll(p)
	}
}

// hasDotDot 检查 zip 条目名里有没有 ".." 这一级。
// 路径前缀判断本身能拦住绝大多数穿越，但条目名里如果带 ..，解出来的
// 位置和 zip 里写的就对不上了，这里显式拒掉。
func hasDotDot(name string) bool {
	for _, seg := range strings.Split(strings.ReplaceAll(name, `\`, "/"), "/") {
		if seg == ".." {
			return true
		}
	}
	return false
}

// badZipEntry 检查 zip 条目名里是否含 Windows 无法安全落盘的分段：
// 保留设备名（CON/NUL/COM1/AUX…，含带扩展名的 CON.txt）和 ADS 冒号
// （a.txt:stream）。复用 config.go 的 reservedNames 集合，避免两处规则不一致。
func badZipEntry(name string) bool {
	if strings.Contains(name, ":") {
		return true // NTFS 备用数据流
	}
	for _, seg := range strings.Split(name, "/") {
		if seg == "" || seg == "." || seg == ".." {
			continue
		}
		base := seg
		if i := strings.IndexByte(base, '.'); i > 0 {
			base = base[:i]
		}
		if reservedNames[strings.ToUpper(base)] {
			return true
		}
	}
	return false
}

// tailLines 只读文件尾部，日志到几百 MB 时也不会把内存吃光。
func tailLines(path string, n int) string {
	if n <= 0 {
		n = 120
	}
	const maxBytes = 4 << 20
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return ""
	}
	off := st.Size() - maxBytes
	if off < 0 {
		off = 0
	}
	buf := make([]byte, st.Size()-off)
	if _, err := f.ReadAt(buf, off); err != nil && err != io.EOF {
		return ""
	}
	s := string(buf)
	if off > 0 {
		// 第一行大概率被截断了，丢掉
		if i := strings.IndexByte(s, '\n'); i >= 0 {
			s = s[i+1:]
		}
	}
	lines := strings.Split(strings.ReplaceAll(s, "\r\n", "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

func startHTTP(stop <-chan struct{}, onReady func()) {
	c := cfgSnapshot()
	mux := http.NewServeMux()
	mux.HandleFunc("/api/health", authRequired(handleHealth))
	// 挑战应答：不要求 Bearer（见 handleVerify 注释），但只能证明"持有令牌"，
	// 证明不了别的 —— 它不返回令牌，也不接受任何会改变状态的东西。
	mux.HandleFunc("/api/verify", handleVerify)
	mux.HandleFunc("/api/status", authRequired(handleStatus))
	mux.HandleFunc("/api/jobs", authRequired(handleJobs))
	mux.HandleFunc("/api/jobs/", authRequired(handleJobByID))
	mux.HandleFunc("/api/sync", authRequired(handleSync))
	mux.HandleFunc("/api/settings", authRequired(handleSettings))
	mux.HandleFunc("/api/toolchain", authRequired(handleToolchain))
	mux.HandleFunc("/api/build/plan", authRequired(handleBuildPlan))
	mux.HandleFunc("/api/provision", authRequired(handleProvision))
	mux.HandleFunc("/api/provision/plan", authRequired(handleProvisionPlan))
	mux.HandleFunc("/api/trust", authRequired(handleTrust))
	// pairing endpoints are intentionally unauthenticated but rate-limited by
	// the 5 minute one-shot code
	mux.HandleFunc("/api/pair", handlePair)
	mux.HandleFunc("/api/pair/info", handlePairInfo)

	srv := &http.Server{
		Addr:              fmt.Sprintf("0.0.0.0:%d", c.Port),
		Handler:           mux,
		ReadHeaderTimeout: 15 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    64 << 10,
	}

	go func() {
		<-stop
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	}()

	// 先 Listen 再 Serve：只有绑定成功才算"服务起来了"，
	// 托盘上的启动提示才能反映真实状态。
	ln, err := net.Listen("tcp", srv.Addr)
	if err != nil {
		notifyError("HTTP 服务启动失败（端口 " + strconv.Itoa(c.Port) + "）：" + err.Error() +
			"\n\n端口可能被别的程序占用。用 -diag 可以看到具体是哪一步失败。")
		return
	}
	if onReady != nil {
		onReady()
	}
	if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
		notifyError("HTTP 服务异常退出：" + err.Error())
	}
}
