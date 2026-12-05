package main

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"
)

// ToolStatus describes one compiler / build tool on the strong machine.
// Found 只说明 PATH 里能找到，Version 为空说明版本号没解析出来（不影响使用）。
type ToolStatus struct {
	Key     string `json:"key"`
	Label   string `json:"label"`
	Found   bool   `json:"found"`
	Path    string `json:"path,omitempty"`
	Version string `json:"version,omitempty"`
	Note    string `json:"note,omitempty"`
	For     string `json:"for,omitempty"` // 这个工具是用来产出什么的
}

// ToolchainReport is what GET /api/toolchain returns.
type ToolchainReport struct {
	Host       string          `json:"host"`
	CheckedAt  int64           `json:"checkedAt"`
	WingetOK   bool            `json:"wingetOk"`
	Tools      []*ToolStatus   `json:"tools"`
	AndroidSDK string          `json:"androidSdk,omitempty"`
	AndroidOK  bool            `json:"androidOk"`
	JavaHome   string          `json:"javaHome,omitempty"`
	Ready      map[string]bool `json:"ready"`   // target -> 能不能编
	Missing    []string        `json:"missing"` // 影响哪些能力缺失
}

var toolchainCache struct {
	mu  sync.Mutex
	at  time.Time
	rep *ToolchainReport
}

// toolSpec 描述如何探测一个工具。verArgs 是打印版本号的参数。
type toolSpec struct {
	key     string
	label   string
	bin     string
	extra   []string // 备选可执行文件名
	verArgs []string
	forWhat string
}

var toolSpecs = []toolSpec{
	{key: "go", label: "Go", bin: "go", verArgs: []string{"version"}, forWhat: "Windows exe（Go）"},
	{key: "rustc", label: "Rust 编译器", bin: "rustc", verArgs: []string{"--version"}, forWhat: "Windows exe（Rust）"},
	{key: "cargo", label: "Cargo", bin: "cargo", verArgs: []string{"--version"}, forWhat: "Windows exe（Rust）"},
	{key: "dotnet", label: ".NET SDK", bin: "dotnet", verArgs: []string{"--version"}, forWhat: "Windows exe（C#）"},
	{key: "msbuild", label: "MSBuild", bin: "msbuild", verArgs: []string{"-version", "-nologo"}, forWhat: "Windows exe（C++/C#）"},
	{key: "cl", label: "MSVC cl.exe", bin: "cl", verArgs: []string{}, forWhat: "Windows exe（C++）"},
	{key: "clang", label: "Clang", bin: "clang++", extra: []string{"clang"}, verArgs: []string{"--version"}, forWhat: "Windows exe（C++）"},
	{key: "gpp", label: "MinGW g++", bin: "g++", verArgs: []string{"--version"}, forWhat: "Windows exe（C++）"},
	{key: "cmake", label: "CMake", bin: "cmake", verArgs: []string{"--version"}, forWhat: "C++ 构建"},
	{key: "ninja", label: "Ninja", bin: "ninja", verArgs: []string{"--version"}, forWhat: "C++ 构建"},
	{key: "node", label: "Node.js", bin: "node", verArgs: []string{"--version"}, forWhat: "前端 / Electron"},
	{key: "npm", label: "npm", bin: "npm", verArgs: []string{"--version"}, forWhat: "前端 / Electron"},
	{key: "java", label: "JDK", bin: "java", verArgs: []string{"-version"}, forWhat: "Android / Java"},
	{key: "gradle", label: "Gradle", bin: "gradle", verArgs: []string{"--version"}, forWhat: "Android"},
	{key: "adb", label: "adb", bin: "adb", verArgs: []string{"version"}, forWhat: "Android 调试"},
	{key: "flutter", label: "Flutter", bin: "flutter", verArgs: []string{"--version"}, forWhat: "Android / 跨平台"},
	{key: "python", label: "Python", bin: "python", verArgs: []string{"--version"}, forWhat: "脚本 / 打包"},
	{key: "winget", label: "winget", bin: "winget", verArgs: []string{"--version"}, forWhat: "装环境用"},
}

var verNumRe = regexp.MustCompile(`(\d+\.\d+(?:\.\d+)?(?:[-._][0-9A-Za-z]+)?)`)

// probeOne 用最短路径判断一个工具在不在、版本多少。
// Windows 上部分工具（java/mvn）把版本写到 stderr，所以两路都读。
func probeOne(s toolSpec) *ToolStatus {
	st := &ToolStatus{Key: s.key, Label: s.label, For: s.forWhat}

	cands := append([]string{s.bin}, s.extra...)
	var found string
	for _, c := range cands {
		if p, err := exec.LookPath(c); err == nil {
			found = p
			break
		}
	}
	// 有些工具是 .bat 包装，LookPath 认不出来时补一次后缀尝试
	if found == "" {
		for _, ext := range []string{".bat", ".cmd", ".exe"} {
			if p, err := exec.LookPath(s.bin + ext); err == nil {
				found = p
				break
			}
		}
	}
	if found == "" {
		st.Found = false
		return st
	}
	st.Found = true
	st.Path = found
	if len(s.verArgs) == 0 {
		return st
	}

	// 探测必须带超时：collectToolchain 拿着 toolchainCache.mu 逐个起这些
	// 进程，flutter --version、gradle --version 这类命令网络不好时会挂很久，
	// 没有超时的话 /api/status、托盘菜单、新任务的准备阶段全部跟着挂死。
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, found, s.verArgs...)
	// Windows 上不能用 CreateProcess 直接跑 .bat/.cmd（npm、gradle、flutter
	// 都是 .bat 包装），会报 "%1 不是有效的 Win32 应用程序"。必须套一层 cmd。
	if ext := strings.ToLower(filepath.Ext(found)); ext == ".bat" || ext == ".cmd" {
		args := append([]string{"/d", "/c", found}, s.verArgs...)
		cmd = exec.CommandContext(ctx, "cmd", args...)
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	out, err := cmd.CombinedOutput()
	text := strings.TrimSpace(string(out))
	if err != nil && text == "" {
		return st
	}
	st.Version = parseVersion(text, s.key)
	return st
}

// parseVersion 从杂乱输出里挑出版本号。
// Go 输出 "go version go1.21.5 windows/amd64"，取 1.21.5；
// gradle 输出一大段，优先取 "Gradle 8.5" 那一行。
func parseVersion(text, key string) string {
	lines := strings.Split(text, "\n")
	pick := text
	switch key {
	case "gradle":
		for _, l := range lines {
			if strings.HasPrefix(strings.TrimSpace(l), "Gradle ") {
				pick = l
				break
			}
		}
	case "java":
		// java -version 输出：openjdk version "21.0.1" 2023-10-17
		pick = strings.SplitN(text, "\n", 2)[0]
	case "flutter":
		pick = strings.SplitN(text, "\n", 2)[0]
	case "go":
		pick = strings.SplitN(text, "\n", 2)[0]
		if m := regexp.MustCompile(`go(\d+\.\d+(?:\.\d+)?)`).FindStringSubmatch(pick); m != nil {
			return m[1]
		}
	}
	if m := verNumRe.FindStringSubmatch(pick); m != nil {
		return m[1]
	}
	return ""
}

// findAndroidSDK 依次看 ANDROID_HOME、ANDROID_SDK_ROOT、默认安装位置。
func findAndroidSDK() string {
	for _, k := range []string{"ANDROID_HOME", "ANDROID_SDK_ROOT"} {
		if v := strings.TrimSpace(os.Getenv(k)); v != "" {
			if st, err := os.Stat(v); err == nil && st.IsDir() {
				return v
			}
		}
	}
	base := os.Getenv("LOCALAPPDATA")
	if base == "" {
		return ""
	}
	p := filepath.Join(base, "Android", "Sdk")
	if st, err := os.Stat(p); err == nil && st.IsDir() {
		return p
	}
	return ""
}

// androidUsable 检查 SDK 里是否真的有 platform-tools 和至少一个 platforms 目录。
// 只有个空文件夹不算装好。
func androidUsable(root string) bool {
	if root == "" {
		return false
	}
	if st, err := os.Stat(filepath.Join(root, "platform-tools")); err != nil || !st.IsDir() {
		return false
	}
	entries, err := os.ReadDir(filepath.Join(root, "platforms"))
	if err != nil {
		return false
	}
	return len(entries) > 0
}

func javaHomeHasCompiler(home string) bool {
	if st, err := os.Stat(home); err != nil || !st.IsDir() {
		return false
	}
	for _, name := range []string{"javac.exe", "javac"} {
		if st, err := os.Stat(filepath.Join(home, "bin", name)); err == nil && !st.IsDir() {
			return true
		}
	}
	return false
}

func findJavaHome() string {
	if v := strings.TrimSpace(os.Getenv("JAVA_HOME")); v != "" && javaHomeHasCompiler(v) {
		return v
	}
	// 从 java 的路径反推：C:\...\jdk-21\bin\java.exe -> C:\...\jdk-21
	// 有些机器上 java.exe 是 javapath 里的转发器，反推出来的目录里没有
	// javac，拿它当 JAVA_HOME 会让 Gradle 报 "No Java compiler available"。
	if p, err := exec.LookPath("java"); err == nil {
		home := filepath.Dir(filepath.Dir(p))
		if javaHomeHasCompiler(home) {
			return home
		}
	}
	return ""
}

// hasMSVC 用 vswhere 判断有没有装 VS 的 C++ 工具链。
// cl.exe 只有从 "Developer Command Prompt" 启动时才在 PATH 里，
// 普通双击运行的程序看不到它，光靠 LookPath 会误判成"没装 C++ 编译器"。
func hasMSVC() bool {
	pf := os.Getenv("ProgramFiles(x86)")
	if pf == "" {
		pf = os.Getenv("ProgramFiles")
	}
	if pf == "" {
		return false
	}
	vswhere := filepath.Join(pf, "Microsoft Visual Studio", "Installer", "vswhere.exe")
	if st, err := os.Stat(vswhere); err != nil || st.IsDir() {
		return false
	}
	cmd := exec.Command(vswhere,
		"-latest", "-products", "*",
		"-requires", "Microsoft.VisualStudio.Component.VC.Tools.x86.x64",
		"-property", "installationPath")
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	out, err := cmd.Output()
	if err != nil {
		return false
	}
	return strings.TrimSpace(string(out)) != ""
}

// refreshProcessPath 把注册表里的 PATH 合并进当前进程。
//
// winget 装完工具只改注册表/系统环境变量，已经在跑的 dsh-remote 仍拿着
// 启动那一刻的 PATH，于是"刚装完 Go 却还是提示缺 Go"，必须重启才认。
// 每次探测前合并一次，装完立刻就能用。
func refreshProcessPath() {
	script := `$m = [Environment]::GetEnvironmentVariable('Path','Machine'); ` +
		`$u = [Environment]::GetEnvironmentVariable('Path','User'); ` +
		`[Environment]::ExpandEnvironmentVariables(($m + ';' + $u))`
	extra := runPS(script)
	if extra == "" {
		return
	}
	cur := os.Getenv("PATH")
	seen := map[string]bool{}
	for _, p := range strings.Split(cur, ";") {
		p = strings.TrimSpace(p)
		if p != "" {
			seen[strings.ToLower(p)] = true
		}
	}
	merged := cur
	for _, p := range strings.Split(extra, ";") {
		p = strings.TrimSpace(p)
		if p == "" || seen[strings.ToLower(p)] {
			continue
		}
		seen[strings.ToLower(p)] = true
		if merged != "" && !strings.HasSuffix(merged, ";") {
			merged += ";"
		}
		merged += p
	}
	_ = os.Setenv("PATH", merged)
}

// collectToolchain 并发探测全部工具，几百毫秒量级。
func collectToolchain() *ToolchainReport {
	refreshProcessPath()
	var wg sync.WaitGroup
	results := make([]*ToolStatus, len(toolSpecs))
	for i, spec := range toolSpecs {
		wg.Add(1)
		go func(i int, s toolSpec) {
			defer wg.Done()
			results[i] = probeOne(s)
		}(i, spec)
	}
	wg.Wait()

	rep := &ToolchainReport{
		Host:      cfgSnapshot().HostName,
		CheckedAt: time.Now().Unix(),
		Tools:     results,
		Ready:     map[string]bool{},
	}
	byKey := map[string]*ToolStatus{}
	for _, t := range results {
		byKey[t.Key] = t
	}
	rep.WingetOK = byKey["winget"] != nil && byKey["winget"].Found

	has := func(k string) bool { return byKey[k] != nil && byKey[k].Found }

	// cl.exe 只有在 Developer Command Prompt 里才在 PATH 上。如果 VS 装了
	// C++ 工具链但 cl 没找到，补一条记录：CMake 和 rustc 都能自己找到它。
	if !has("cl") && hasMSVC() {
		cl := &ToolStatus{
			Key: "cl", Label: "MSVC cl.exe", Found: true,
			Note: "通过 Visual Studio 安装检测到（不在 PATH，CMake/Rust 会自动使用）",
			For:  "Windows exe（C++）",
		}
		results = append(results, cl)
		rep.Tools = results
		byKey["cl"] = cl
	}

	sdk := findAndroidSDK()
	rep.AndroidSDK = sdk
	rep.AndroidOK = androidUsable(sdk)
	rep.JavaHome = findJavaHome()

	// 每种目标能不能编：要求主工具在，缺的记进 Missing 里说明
	rep.Ready["go"] = has("go")
	rep.Ready["rust"] = has("cargo") && has("rustc")
	if rep.Ready["rust"] && !has("cl") {
		rep.Missing = append(rep.Missing, "Rust 缺少 MSVC 链接器（cl.exe），链接阶段会失败，建议装 VS Build Tools")
	}
	rep.Ready["dotnet"] = has("dotnet")
	rep.Ready["cpp"] = has("cmake") && (has("cl") || has("clang") || has("gpp"))
	rep.Ready["node"] = has("node") && has("npm")
	rep.Ready["android"] = rep.AndroidOK && has("java")
	rep.Ready["flutter"] = has("flutter")

	if !rep.WingetOK {
		rep.Missing = append(rep.Missing, "没有 winget，自动安装环境不可用；请手动装或升级到 Win10 1809+")
	}
	if !has("java") {
		rep.Missing = append(rep.Missing, "缺 JDK：Android 构建与部分 Java 工具需要")
	}
	if !rep.AndroidOK {
		rep.Missing = append(rep.Missing, "Android SDK 不完整（缺 platform-tools 或 platforms），apk 构建会失败")
	}
	if !has("node") {
		rep.Missing = append(rep.Missing, "缺 Node.js：前端与 Electron 打包需要")
	}
	if !has("go") {
		rep.Missing = append(rep.Missing, "缺 Go：.exe（Go）构建需要")
	}
	if !has("dotnet") {
		rep.Missing = append(rep.Missing, "缺 .NET SDK：C# 构建需要")
	}
	if !has("cmake") {
		rep.Missing = append(rep.Missing, "缺 CMake：C++ 构建需要")
	}
	if !has("cl") && !has("clang") && !has("gpp") {
		rep.Missing = append(rep.Missing, "缺 C++ 编译器（cl / clang / g++），C++ 与 Rust(MSVC) 都会受影响")
	}

	return rep
}

// getToolchain 带缓存返回，默认 10 分钟内不重复探测。
func getToolchain(force bool) *ToolchainReport {
	toolchainCache.mu.Lock()
	defer toolchainCache.mu.Unlock()
	if !force && toolchainCache.rep != nil && time.Since(toolchainCache.at) < 10*time.Minute {
		return toolchainCache.rep
	}
	rep := collectToolchain()
	toolchainCache.at = time.Now()
	toolchainCache.rep = rep
	// 顺手把结果落盘，重启后 -perf 也能看到上次的结论
	if raw, err := json.MarshalIndent(rep, "", "  "); err == nil {
		_ = writeFileAtomic(filepath.Join(appDir, "toolchain.json"), raw, 0o644)
	}
	return rep
}

// buildEnv 组装执行构建时的环境变量：把 SDK / JDK 路径补进 PATH，
// 避免因为用户环境变量没设导致 gradle 找不到 sdk.dir。
func buildEnv(rep *ToolchainReport) []string {
	env := os.Environ()
	add := []string{}
	if rep.AndroidSDK != "" {
		add = append(add,
			"ANDROID_HOME="+rep.AndroidSDK,
			"ANDROID_SDK_ROOT="+rep.AndroidSDK,
		)
	}
	if rep.JavaHome != "" {
		add = append(add, "JAVA_HOME="+rep.JavaHome)
	}
	if len(add) == 0 {
		return env
	}
	// 覆盖同名变量，而不是重复追加
	overridden := map[string]bool{}
	for _, kv := range add {
		overridden[strings.SplitN(kv, "=", 2)[0]] = true
	}
	out := make([]string, 0, len(env)+len(add))
	for _, kv := range env {
		k := strings.SplitN(kv, "=", 2)[0]
		if !overridden[strings.ToUpper(k)] && !overridden[k] {
			out = append(out, kv)
		}
	}
	return append(out, add...)
}
