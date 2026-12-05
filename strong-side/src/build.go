package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// BuildPlan is what the strong machine works out before running anything.
// 它只是"打算怎么编"，不产生任何副作用；写 local.properties 之类的动作
// 放在真正提交时做。
type BuildPlan struct {
	Target     string            `json:"target"`
	Detected   string            `json:"detected"`
	Mode       string            `json:"mode"` // debug | release
	Command    string            `json:"command"`
	WorkDir    string            `json:"workDir"`
	Artifacts  []string          `json:"artifacts"`
	Env        map[string]string `json:"env,omitempty"`
	Notes      []string          `json:"notes,omitempty"`
	Blockers   []string          `json:"blockers,omitempty"`
	EstimateMB int               `json:"estimateMb"`
	NeedsNet   bool              `json:"needsNetwork"`
	NeedsSign  bool              `json:"needsSigning"`
	SignHint   string            `json:"signHint,omitempty"`
	// 缺环境时附带"该装什么"，弱机可以直接拿去问用户
	Provision *ProvisionSuggestion `json:"provision,omitempty"`
}

// ProvisionSuggestion 是给弱机看的安装建议。
type ProvisionSuggestion struct {
	Components []ProvisionStep `json:"components"`
	TotalMB    int             `json:"totalMb"`
}

// 同步时应该排除的目录：这些东西传到强机既费时间又可能覆盖强机自己的缓存。
var syncExcludes = []string{
	".git", ".idea", ".vs", ".gradle", ".dart_tool",
	"node_modules", "build", "dist", "target", "obj", "bin",
	"__pycache__", ".venv", "venv", ".next", ".nuxt", "out",
}

// detectProject 按标志文件判断项目类型。顺序有讲究：
// Flutter 项目里也有 android/ 和 gradle 文件，必须先认 Flutter。
func detectProject(root string) (kind string, evidence string) {
	has := func(rel string) bool {
		_, err := os.Stat(filepath.Join(root, rel))
		return err == nil
	}
	globHas := func(pattern string) (string, bool) {
		ms, _ := filepath.Glob(filepath.Join(root, pattern))
		if len(ms) > 0 {
			return filepath.Base(ms[0]), true
		}
		return "", false
	}

	if has("pubspec.yaml") && has("android") {
		// 纯 Dart 包也有 pubspec.yaml，但没有 android/，编不出 apk，
		// 不能一律当成 Flutter 应用。
		return "flutter", "pubspec.yaml + android/"
	}
	if has("settings.gradle") || has("settings.gradle.kts") {
		if has(filepath.Join("app", "build.gradle")) || has(filepath.Join("app", "build.gradle.kts")) {
			return "android", "settings.gradle + app/build.gradle"
		}
		return "android", "settings.gradle"
	}
	if has("go.mod") {
		return "go", "go.mod"
	}
	if has("Cargo.toml") {
		return "rust", "Cargo.toml"
	}
	// .sln 既可能是 C# 也可能是 C++（.vcxproj）。先看里面有没有 csproj，
	// 否则会把一个 C++ 解决方案当成 .NET 去 dotnet publish。
	if f, ok := globHas("*.sln"); ok {
		if _, cs := globHas("*.csproj"); cs {
			return "dotnet", f
		}
		if _, vc := globHas("*.vcxproj"); vc {
			return "cpp", f
		}
	}
	if f, ok := globHas("*.csproj"); ok {
		return "dotnet", f
	}
	if has("CMakeLists.txt") {
		return "cpp", "CMakeLists.txt"
	}
	if _, ok := globHas("*.vcxproj"); ok {
		return "cpp", "*.vcxproj"
	}
	if has("package.json") {
		return "node", "package.json"
	}
	return "unknown", ""
}

// moduleName 从 go.mod 里取 module 的最后一段，用来给产物起名。
func moduleName(root string) string {
	raw, err := os.ReadFile(filepath.Join(root, "go.mod"))
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "module ") {
			m := strings.TrimSpace(strings.TrimPrefix(line, "module "))
			m = strings.Trim(m, `"`)
			parts := strings.Split(m, "/")
			return parts[len(parts)-1]
		}
	}
	return ""
}

// rustCrateName 从 Cargo.toml 的 [package] name 取名字。
func rustCrateName(root string) string {
	raw, err := os.ReadFile(filepath.Join(root, "Cargo.toml"))
	if err != nil {
		return ""
	}
	inPkg := false
	for _, line := range strings.Split(string(raw), "\n") {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "[") {
			inPkg = t == "[package]"
			continue
		}
		if inPkg && strings.HasPrefix(t, "name") {
			if i := strings.Index(t, "="); i > 0 {
				return strings.Trim(strings.TrimSpace(t[i+1:]), `"'`)
			}
		}
	}
	return ""
}

// hasElectron 看 package.json 里有没有 electron / electron-builder 依赖。
func hasElectron(root string) bool {
	raw, err := os.ReadFile(filepath.Join(root, "package.json"))
	if err != nil {
		return false
	}
	s := string(raw)
	return strings.Contains(s, `"electron"`) || strings.Contains(s, `"electron-builder"`)
}

// dirHasPackageMain 判断目录里有没有 package main 的 .go 文件。
func dirHasPackageMain(dir string) bool {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, e := range ents {
		if e.IsDir() || !strings.HasSuffix(strings.ToLower(e.Name()), ".go") {
			continue
		}
		if strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			continue
		}
		for _, line := range strings.Split(string(raw), "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), "package main") {
				return true
			}
		}
	}
	return false
}

// goMainTarget 猜主包在哪：根目录有 package main 就是 "."，
// 否则看 cmd/ 下有没有子目录（Go 社区最常见的 cmd/xxx 布局）。
// 都猜不到就退回 "."，让 go 自己报错，比指一个不存在的路径好。
func goMainTarget(root string) (string, string) {
	if dirHasPackageMain(root) {
		return ".", ""
	}
	cmdDir := filepath.Join(root, "cmd")
	if st, err := os.Stat(cmdDir); err == nil && st.IsDir() {
		if ents, err := os.ReadDir(cmdDir); err == nil {
			for _, e := range ents {
				if e.IsDir() && dirHasPackageMain(filepath.Join(cmdDir, e.Name())) {
					return "./cmd/...", "根目录没有 main 包，已改用 cmd/ 下的主包"
				}
			}
		}
	}
	return ".", ""
}

var gradleStoreFileRe = regexp.MustCompile(`(?m)storeFile\s*=?\s*file\s*\(`)
var keystorePropsRe = regexp.MustCompile(`keystore\.properties`)

// detectAndroidSigning 粗判工程有没有配 release 签名。
// 只做正则扫描，不解析 Gradle DSL —— 解析 Gradle 是另一个量级的工作。
func detectAndroidSigning(root string) (configured bool, usesProps bool) {
	for _, rel := range []string{
		filepath.Join("app", "build.gradle"),
		filepath.Join("app", "build.gradle.kts"),
		"build.gradle",
	} {
		raw, err := os.ReadFile(filepath.Join(root, rel))
		if err != nil {
			continue
		}
		s := string(raw)
		if gradleStoreFileRe.MatchString(s) {
			configured = true
		}
		if keystorePropsRe.MatchString(s) {
			usesProps = true
		}
	}
	return
}

// planBuild 生成构建计划。target 为空时自动识别。
func planBuild(root, target, mode string, rep *ToolchainReport) (*BuildPlan, error) {
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	st, err := os.Stat(abs)
	if err != nil || !st.IsDir() {
		return nil, fmt.Errorf("工程目录不存在：%s", abs)
	}
	if mode != "release" {
		mode = "debug"
	}

	detected, evidence := detectProject(abs)
	if target == "" || target == "auto" {
		target = detected
	}
	if target == "unknown" || target == "" {
		return nil, errors.New("识别不出这是什么项目。可以在目录里找 go.mod / Cargo.toml / *.csproj / CMakeLists.txt / package.json / settings.gradle / pubspec.yaml，或者直接用 remote_submit 传完整命令")
	}

	p := &BuildPlan{
		Target:   target,
		Detected: evidence,
		Mode:     mode,
		WorkDir:  abs,
		Env:      map[string]string{},
	}

	ready := func(k string) bool { return rep != nil && rep.Ready[k] }

	switch target {
	case "go":
		if !ready("go") {
			p.Blockers = append(p.Blockers, "强机没装 Go，先跑 remote_provision 装 go")
		}
		name := moduleName(abs)
		if name == "" {
			name = filepath.Base(abs)
		}
		flags := ""
		if mode == "release" {
			flags = `-trimpath -ldflags "-s -w" `
		}
		goTarget, goNote := goMainTarget(abs)
		if goNote != "" {
			p.Notes = append(p.Notes, goNote)
		}
		// 这里必须用 & 而不是 &&：cmd 会把 "if not exist build mkdir build && ..."
		// 里的 && 当成 if 分支的一部分，build 目录已存在时构建命令压根不执行，
		// 而且整条命令的退出码是 0 —— 看起来"编译成功"，产物却一个都没有。
		p.Command = fmt.Sprintf(`if not exist build mkdir build & go build %s-o build\ %s`, flags, goTarget)
		p.Artifacts = []string{"build/**"}
		p.EstimateMB = 15
		p.NeedsNet = true
		if _, err := os.Stat(filepath.Join(abs, "vendor")); err == nil {
			p.NeedsNet = false
			p.Notes = append(p.Notes, "检测到 vendor 目录，可以离线构建")
		}
		p.Notes = append(p.Notes, "产物名由 Go 按包名决定，一般是 "+name+".exe，统一收在 build/ 下")

	case "rust":
		if !ready("rust") {
			p.Blockers = append(p.Blockers, "强机没装 Rust（需要 cargo + rustc）")
		}
		crate := rustCrateName(abs)
		if mode == "release" {
			p.Command = "cargo build --release"
			p.Artifacts = []string{"target/release/*.exe"}
			p.EstimateMB = 20
		} else {
			p.Command = "cargo build"
			p.Artifacts = []string{"target/debug/*.exe"}
			p.EstimateMB = 40
		}
		p.NeedsNet = true
		p.Notes = append(p.Notes, "首次编译会拉 crates.io 依赖，慢是正常的；之后有缓存会快很多")
		if crate != "" {
			p.Notes = append(p.Notes, "可执行文件通常叫 "+crate+".exe（Cargo.toml 的 package.name）")
		}
		if rep != nil && !rep.Ready["rust"] {
			p.Notes = append(p.Notes, "注意：Windows 上 Rust 链接需要 MSVC 的 link.exe")
		}

	case "dotnet":
		if !ready("dotnet") {
			p.Blockers = append(p.Blockers, "强机没装 .NET SDK")
		}
		extra := ""
		cfg := "Debug"
		if mode == "release" {
			cfg = "Release"
			extra = "-p:PublishSingleFile=true -p:IncludeNativeLibrariesForSelfExtract=true "
		}
		p.Command = "dotnet publish -c " + cfg + " -r win-x64 --self-contained false " + extra + "-o build"
		p.Artifacts = []string{"build/*.exe", "build/*.dll"}
		p.EstimateMB = 30
		p.NeedsNet = true
		p.Notes = append(p.Notes, "self-contained=false 表示依赖强机上的 .NET 运行时；如果要在别的机器裸跑，改成 true（体积会大 60MB 左右）")

	case "cpp":
		if !ready("cpp") {
			p.Blockers = append(p.Blockers, "强机缺 CMake 或编译器（需要 cmake + MSVC cl 或 ninja）")
		}
		cfg := "Debug"
		if mode == "release" {
			cfg = "Release"
		}
		p.Command = fmt.Sprintf(`cmake -S . -B build -DCMAKE_BUILD_TYPE=%s && cmake --build build --config %s`, cfg, cfg)
		p.Artifacts = []string{"build/*.exe", "build/**/*.exe", "build/*.dll"}
		p.EstimateMB = 10
		p.Notes = append(p.Notes, "CMake 会自动挑生成器；如果强机没装 Ninja 会用 Visual Studio 生成器，速度慢一些")

	case "node":
		if !ready("node") {
			p.Blockers = append(p.Blockers, "强机没装 Node.js")
		}
		steps := []string{}
		if _, err := os.Stat(filepath.Join(abs, "package-lock.json")); err == nil {
			steps = append(steps, "npm ci")
		} else if _, err := os.Stat(filepath.Join(abs, "pnpm-lock.yaml")); err == nil {
			steps = append(steps, "pnpm install --frozen-lockfile")
		} else if _, err := os.Stat(filepath.Join(abs, "yarn.lock")); err == nil {
			steps = append(steps, "yarn install --frozen-lockfile")
		} else {
			steps = append(steps, "npm install")
			p.Notes = append(p.Notes, "没有 lock 文件，依赖版本可能和弱机上不一致")
		}
		if hasElectron(abs) {
			if mode == "release" {
				steps = append(steps, "npm run dist")
				p.Artifacts = []string{"dist/*.exe", "dist/*.msi", "release/*.exe", "release/*.msi"}
				p.EstimateMB = 120
			} else {
				steps = append(steps, "npm run build")
				p.Artifacts = []string{"dist/**"}
				p.EstimateMB = 30
			}
			p.Notes = append(p.Notes, "检测到 Electron 工程；打包 Windows 安装包需要工程里有 electron-builder 的 dist 脚本")
		} else {
			steps = append(steps, "npm run build")
			p.Artifacts = []string{"dist/**", "build/**"}
			p.EstimateMB = 20
		}
		p.Command = strings.Join(steps, " && ")
		p.NeedsNet = true

	case "android":
		if !ready("android") {
			p.Blockers = append(p.Blockers, "强机的 Android 环境不完整（需要 JDK + Android SDK 的 platform-tools 和 platforms）")
		}
		gradlew := "gradlew.bat"
		if _, err := os.Stat(filepath.Join(abs, "gradlew.bat")); err != nil {
			if _, err := os.Stat(filepath.Join(abs, "gradlew")); err == nil {
				gradlew = "gradlew"
			} else {
				gradlew = "gradle"
				p.Notes = append(p.Notes, "工程里没有 gradlew 包装器，会用强机全局的 gradle；版本可能和项目要求的不一致")
			}
		}
		task := "assembleDebug"
		if mode == "release" {
			task = "assembleRelease"
		}
		p.Command = gradlew + " " + task + " --no-daemon"
		p.Artifacts = []string{
			"app/build/outputs/apk/**/*.apk",
			"app/build/outputs/bundle/**/*.aab",
			"*/build/outputs/apk/**/*.apk",
		}
		p.EstimateMB = 40
		p.NeedsNet = true
		p.Notes = append(p.Notes, "会用 --no-daemon：Gradle 常驻进程在远程执行时容易留下僵尸进程")

		signing, usesProps := detectAndroidSigning(abs)
		if mode == "release" {
			if !signing {
				p.NeedsSign = true
				p.SignHint = "工程里没找到 signingConfigs，assembleRelease 出来的包是 unsigned，不能直接安装。需要在 app/build.gradle 里配签名，或者改用 debug 模式"
				p.Notes = append(p.Notes, p.SignHint)
			} else if usesProps {
				p.NeedsSign = true
				p.SignHint = "工程用 keystore.properties 读签名信息；同步时要把 keystore 文件和 properties 一起带过来，密码走环境变量注入"
			}
		}
		p.Notes = append(p.Notes, "首次构建会下载 Gradle 发行包和 AndroidX 依赖，几百 MB，公司网慢的话要等很久")

	case "flutter":
		if !ready("flutter") {
			p.Blockers = append(p.Blockers, "强机没装 Flutter")
		}
		fl := "build apk --debug"
		if mode == "release" {
			fl = "build apk --release"
		}
		p.Command = "flutter " + fl
		p.Artifacts = []string{"build/app/outputs/flutter-apk/*.apk", "build/app/outputs/bundle/**/*.aab"}
		p.EstimateMB = 45
		p.NeedsNet = true
		p.Notes = append(p.Notes, "Flutter 首次构建要下载 Dart SDK 和 Gradle 依赖，比纯 Android 更久")

	default:
		return nil, fmt.Errorf("不支持的构建目标：%s（可选 go / rust / dotnet / cpp / node / android / flutter）", target)
	}

	// 顺带提一句工程里有没有该排除的大目录
	for _, d := range syncExcludes {
		full := filepath.Join(abs, d)
		if st, err := os.Stat(full); err == nil && st.IsDir() {
			if sz, ok := dirSizeQuick(full, 2000); ok && sz > 100*1024*1024 {
				p.Notes = append(p.Notes, fmt.Sprintf("工程里的 %s 目录有 %s，同步时会自动排除", d, humanMB(sz)))
			}
		}
	}

	return p, nil
}

// dirSizeQuick 最多数 n 个文件就放弃，避免在 node_modules 上卡住。
// 第二个返回值表示是否完整统计过；没数完就不要拿它当准确体积去提示用户。
func dirSizeQuick(root string, maxFiles int) (int64, bool) {
	var total int64
	var n int
	stopped := false
	_ = filepath.Walk(root, func(_ string, info os.FileInfo, err error) error {
		if err != nil || info == nil {
			return nil
		}
		if info.IsDir() {
			return nil
		}
		total += info.Size()
		n++
		if n >= maxFiles {
			stopped = true
			return errors.New("stop")
		}
		return nil
	})
	return total, !stopped
}

func humanMB(bytes int64) string {
	mb := float64(bytes) / 1024 / 1024
	if mb >= 1024 {
		return fmt.Sprintf("%.1f GB", mb/1024)
	}
	return fmt.Sprintf("%.0f MB", mb)
}

// ---- 产物归档 ----

// globToRegexp 把 ** / * / ? 形式的 glob 转成正则，用来匹配相对路径（用 / 分隔）。
func globToRegexp(pattern string) *regexp.Regexp {
	p := filepath.ToSlash(pattern)
	var b strings.Builder
	b.WriteString("^")
	for i := 0; i < len(p); i++ {
		c := p[i]
		switch c {
		case '*':
			if i+1 < len(p) && p[i+1] == '*' {
				i++
				if i+1 < len(p) && p[i+1] == '/' {
					i++
					b.WriteString("(?:.*/)?")
				} else {
					b.WriteString(".*")
				}
			} else {
				b.WriteString("[^/]*")
			}
		case '?':
			b.WriteString("[^/]")
		case '.', '+', '(', ')', '[', ']', '{', '}', '^', '$', '|', '\\':
			b.WriteByte('\\')
			b.WriteByte(c)
		default:
			b.WriteByte(c)
		}
	}
	b.WriteString("$")
	re, err := regexp.Compile(b.String())
	if err != nil {
		return regexp.MustCompile(`^$`)
	}
	return re
}

// collectArtifacts 按 glob 找出产物，复制到 dst，保持相对路径。
// 返回相对路径列表（用 / 分隔）和复制失败数，供弱机下载时对号入座。
//
// 只遍历每个 glob 的固定前缀目录（target/release、app/build/outputs/apk 之类），
// 不再从工程根目录全量遍历：Rust 的 target/ 和 C++ 的 build/ 动辄几万个中间文件，
// 全量遍历会撞上扫描上限，导致明明构建成功却收不到产物。
//
// 失败数必须传回去：以前失败只是不加入列表，只要有一个成功就判定"有产物"，
// 弱机拿到的是缺文件的半套产物，而上一版完整的产物已经被删了。
func collectArtifacts(root string, patterns []string, dst string) ([]string, int) {
	if len(patterns) == 0 {
		return nil, 0
	}
	res := make([]*regexp.Regexp, 0, len(patterns))
	bases := map[string]bool{}
	for _, p := range patterns {
		res = append(res, globToRegexp(p))
		bases[globBaseDir(p)] = true
	}

	seen := map[string]bool{}
	var copied []string
	failed := 0
	const maxScan = 120000

	// 具体的目录先扫（app/build/outputs/apk 这种），"." 放在最后。
	// 否则全工程扫描可能先把预算用光，精确目录反而一个文件都没扫到，
	// 而 map 的遍历顺序是随机的，结果会时好时坏。
	ordered := make([]string, 0, len(bases))
	for b := range bases {
		ordered = append(ordered, b)
	}
	sort.Slice(ordered, func(i, j int) bool {
		return strings.Count(ordered[i], "/") > strings.Count(ordered[j], "/")
	})

	for _, base := range ordered {
		start := root
		if base != "." && base != "" {
			start = filepath.Join(root, filepath.FromSlash(base))
		}
		// 双保险：万一规则绕过校验跑到外面，这里也不再往下走
		if !withinRoot(root, start) {
			continue
		}
		if st, err := os.Stat(start); err != nil || !st.IsDir() {
			continue
		}
		// 每个起点各有一份预算，互不影响
		scanned := 0
		visit := func(p string, info os.FileInfo, err error) error {
			if err != nil || info == nil {
				return nil
			}
			if info.IsDir() {
				// 跳过明显不该扫的目录，否则 node_modules 能扫几十万文件
				base := filepath.Base(p)
				if p != root {
					for _, x := range []string{"node_modules", ".git", ".gradle", ".dart_tool", "__pycache__"} {
						if base == x {
							return filepath.SkipDir
						}
					}
				}
				return nil
			}
			if !info.Mode().IsRegular() {
				return nil
			}
			scanned++
			if scanned > maxScan {
				return errors.New("scan limit")
			}
			rel, err := filepath.Rel(root, p)
			if err != nil {
				return nil
			}
			relSlash := filepath.ToSlash(rel)
			matched := false
			for _, re := range res {
				if re.MatchString(relSlash) {
					matched = true
					break
				}
			}
			if !matched || seen[relSlash] {
				return nil
			}
			seen[relSlash] = true
			// 产物目录本身可能就在 output 下，跳过自我复制。
			// 这里在遍历热路径上，用纯字符串版本（不碰文件系统）。
			target := filepath.Join(dst, filepath.FromSlash(relSlash))
			if withinRootFast(dst, target) && withinRootFast(dst, p) {
				return nil
			}
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				failed++
				return nil
			}
			if err := copyFile(p, target); err != nil {
				failed++
				return nil
			}
			copied = append(copied, relSlash)
			return nil
		}
		_ = filepath.Walk(start, visit)
	}

	sort.Strings(copied)
	return copied, failed
}

// globBaseDir 取 glob 里第一个通配符之前的目录。
// "target/release/*.exe" -> "target/release"，"build/**" -> "build"，"*.exe" -> "."。
func globBaseDir(pattern string) string {
	p := filepath.ToSlash(pattern)
	parts := strings.Split(p, "/")
	var keep []string
	for _, seg := range parts {
		if strings.ContainsAny(seg, "*?") {
			break
		}
		keep = append(keep, seg)
	}
	// 没命中通配符说明整条是个具体文件名，取它的目录
	if len(keep) == len(parts) && len(keep) > 0 {
		keep = keep[:len(keep)-1]
	}
	if len(keep) == 0 {
		return "."
	}
	return strings.Join(keep, "/")
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	// 失败时把半截文件删掉：留着的话 fetch 会把一个截断的产物交给弱机，
	// 而任务状态可能还是"有产物"。
	fail := func(e error) error {
		out.Close()
		_ = os.Remove(dst)
		return e
	}
	buf := make([]byte, 1<<20)
	for {
		n, rerr := in.Read(buf)
		if n > 0 {
			if _, werr := out.Write(buf[:n]); werr != nil {
				return fail(werr)
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			// 读失败时绝不能当成读完：那会留下一个被截断的产物，
			// 弱机拉到手里还以为编译成功了。
			return fail(rerr)
		}
	}
	if err := out.Sync(); err != nil {
		return fail(err)
	}
	return out.Close()
}
