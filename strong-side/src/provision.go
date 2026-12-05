package main

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// ProvisionComponent 描述一个可以自动安装的组件。
type ProvisionComponent struct {
	Key       string `json:"key"`
	Label     string `json:"label"`
	WingetID  string `json:"wingetId,omitempty"`
	SizeMB    int    `json:"sizeMb"`
	Custom    bool   `json:"custom"` // 不走 winget，用专用流程
	NeedsNet  bool   `json:"needsNet"`
	Provides  string `json:"provides"` // 装完能干什么
	ManualURL string `json:"manualUrl,omitempty"`
}

var provisionCatalog = []ProvisionComponent{
	{Key: "go", Label: "Go", WingetID: "GoLang.Go", SizeMB: 150, NeedsNet: true, Provides: "编出 .exe（Go）"},
	{Key: "dotnet", Label: ".NET SDK 8", WingetID: "Microsoft.DotNet.SDK.8", SizeMB: 250, NeedsNet: true, Provides: "编出 .exe（C#）"},
	{Key: "node", Label: "Node.js LTS", WingetID: "OpenJS.NodeJS.LTS", SizeMB: 100, NeedsNet: true, Provides: "前端 / Electron 打包"},
	{Key: "java", Label: "Microsoft OpenJDK 21", WingetID: "Microsoft.OpenJDK.21", SizeMB: 180, NeedsNet: true, Provides: "Android 构建必需"},
	{Key: "rust", Label: "Rust（rustup）", WingetID: "Rustlang.Rustup", SizeMB: 800, NeedsNet: true, Provides: "编出 .exe（Rust）"},
	{Key: "cmake", Label: "CMake", WingetID: "Kitware.CMake", SizeMB: 50, NeedsNet: true, Provides: "C++ 构建"},
	{Key: "ninja", Label: "Ninja", WingetID: "Ninja-build.Ninja", SizeMB: 5, NeedsNet: true, Provides: "C++ 快速构建"},
	{Key: "vcbuildtools", Label: "VS 生成工具（MSVC）", WingetID: "Microsoft.VisualStudio.2022.BuildTools", SizeMB: 2500, NeedsNet: true, Provides: "C++ / Rust 的链接器"},
	{Key: "gradle", Label: "Gradle", WingetID: "Gradle.Gradle", SizeMB: 150, NeedsNet: true, Provides: "没有 gradlew 的 Android 工程"},
	{Key: "android-sdk", Label: "Android SDK（命令行工具）", Custom: true, SizeMB: 1200, NeedsNet: true, Provides: "编出 .apk / .aab",
		ManualURL: "https://developer.android.com/studio#command-line-tools-only"},
	{Key: "flutter", Label: "Flutter", WingetID: "Google.Flutter", SizeMB: 1200, NeedsNet: true, Provides: "Flutter 跨平台包",
		ManualURL: "https://docs.flutter.dev/get-started/install/windows"},
}

func findComponent(key string) *ProvisionComponent {
	for i := range provisionCatalog {
		if provisionCatalog[i].Key == key {
			return &provisionCatalog[i]
		}
	}
	return nil
}

// inferComponents 按构建目标推出需要哪些组件。
func inferComponents(target string) []string {
	switch target {
	case "go":
		return []string{"go"}
	case "rust":
		return []string{"rust", "vcbuildtools"}
	case "dotnet":
		return []string{"dotnet"}
	case "cpp":
		return []string{"cmake", "ninja", "vcbuildtools"}
	case "node":
		return []string{"node"}
	case "android":
		return []string{"java", "android-sdk"}
	case "flutter":
		return []string{"flutter", "java", "android-sdk"}
	}
	return nil
}

// ProvisionStep 是计划里的一步，用来先给用户看清楚再动手。
type ProvisionStep struct {
	Key       string `json:"key"`
	Label     string `json:"label"`
	SizeMB    int    `json:"sizeMb"`
	Action    string `json:"action"` // install | skip
	Reason    string `json:"reason,omitempty"`
	ManualURL string `json:"manualUrl,omitempty"`
}

// PlanProvision 根据当前环境算出该装什么、能跳过什么。
func PlanProvision(keys []string, rep *ToolchainReport) ([]ProvisionStep, int, []string) {
	if len(keys) == 0 {
		return nil, 0, []string{"没有指定要装的组件"}
	}
	have := map[string]*ToolStatus{}
	if rep != nil {
		for _, t := range rep.Tools {
			have[t.Key] = t
		}
	}

	installed := func(k string) bool {
		switch k {
		case "android-sdk":
			return rep != nil && rep.AndroidOK
		case "vcbuildtools":
			return have["cl"] != nil && have["cl"].Found
		case "rust":
			// rustc 和 cargo 缺一不可，只有 cargo 也编不了
			return have["cargo"] != nil && have["cargo"].Found &&
				have["rustc"] != nil && have["rustc"].Found
		case "node":
			// npm 是 Node 安装包自带的，但被单独删掉时前端构建同样跑不了
			return have["node"] != nil && have["node"].Found &&
				have["npm"] != nil && have["npm"].Found
		default:
			return have[k] != nil && have[k].Found
		}
	}

	seen := map[string]bool{}
	var steps []ProvisionStep
	var unknown []string
	totalMB := 0

	for _, k := range keys {
		k = strings.ToLower(strings.TrimSpace(k))
		if k == "" || seen[k] {
			continue
		}
		seen[k] = true
		c := findComponent(k)
		if c == nil {
			unknown = append(unknown, k)
			continue
		}
		if installed(k) {
			steps = append(steps, ProvisionStep{
				Key: c.Key, Label: c.Label, Action: "skip", Reason: "已经装好了",
			})
			continue
		}
		steps = append(steps, ProvisionStep{
			Key: c.Key, Label: c.Label, SizeMB: c.SizeMB, Action: "install",
			Reason: c.Provides, ManualURL: c.ManualURL,
		})
		totalMB += c.SizeMB
	}
	sort.SliceStable(steps, func(i, j int) bool {
		// 跳过的排后面；要装的按体积从小到大，先完成小的，早点看到进展
		if (steps[i].Action == "skip") != (steps[j].Action == "skip") {
			return steps[i].Action != "skip"
		}
		return steps[i].SizeMB < steps[j].SizeMB
	})
	return steps, totalMB, unknown
}

// psQuote 生成 PowerShell 单引号字符串。单引号里不做变量展开，
// 路径带 $ 也不会被吃掉；内部的单引号按 PowerShell 规则写成两个。
func psQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

func nowMillis() int64 { return time.Now().UnixNano() / 1e6 }

// provisionScript 生成可直接用 powershell -File 执行的安装脚本。
// 每一步的结果都打到 stdout，弱机靠 run.log 看进度。
func provisionScript(keys []string, rep *ToolchainReport) string {
	// 只有走 winget 的组件才需要 winget；只装 Android SDK 时不该因为它退出。
	needsWinget := false
	for _, k := range keys {
		if c := findComponent(k); c != nil && c.WingetID != "" {
			needsWinget = true
			break
		}
	}

	var b strings.Builder

	b.WriteString(`$ErrorActionPreference = "Continue"
[Console]::OutputEncoding = [System.Text.Encoding]::UTF8
$OutputEncoding = [System.Text.Encoding]::UTF8
$ProgressPreference = "SilentlyContinue"
$global:FAILED = @()

function Say($msg) { Write-Host "[provision] $msg" }
function Step($idx, $total, $label) { Write-Host ""; Write-Host "[provision] ===== $idx/$total  $label =====" }

function Install-Winget {
  param([string]$id, [string]$label, [string]$extra)
  Say "开始安装 $label ($id)"
  $wargs = @("install","--id",$id,"-e","--accept-source-agreements","--accept-package-agreements","--silent","--disable-interactivity")
  if ($extra) { $wargs += "--override"; $wargs += $extra }
  & winget @wargs 2>&1 | ForEach-Object { Write-Host "  $_" }
  $code = $LASTEXITCODE
  if ($code -eq 0) { Say "完成 $label"; return $true }
  # -1978335189 = 已安装，视作成功；其他码一律当失败
  if ($code -eq -1978335189) { Say "跳过 $label（已安装）"; return $true }
  Say "失败 $label，退出码 $code"
  return $false
}
`)

	if needsWinget {
		b.WriteString(`
if (-not (Get-Command winget -ErrorAction SilentlyContinue)) {
  Say "ERROR 本机没有 winget，无法自动安装。请手动安装，或升级到 Win10 1809 以上。"
  exit 2
}
$wtver = (winget --version) 2>&1
Say "winget 版本：$wtver"
Say "提示：安装过程中如果弹出 UAC 授权窗口，请点“是”，否则会一直卡在这里。"
`)
	}

	// 只算真正需要装的，避免脚本里出现"装了个已经有的东西"
	total := 0
	for _, k := range keys {
		if c := findComponent(k); c != nil {
			total++
		}
	}
	b.WriteString(fmt.Sprintf("\r\n$TOTAL = %d\r\n$I = 0\r\n", total))

	for _, k := range keys {
		c := findComponent(k)
		if c == nil {
			continue
		}
		b.WriteString("\r\n$I++\r\n")
		b.WriteString(fmt.Sprintf("Step $I $TOTAL %s\r\n", psQuote(c.Label)))

		if c.Custom && c.Key == "android-sdk" {
			b.WriteString(androidSDKBlock(rep))
			continue
		}
		if c.WingetID == "" {
			continue
		}
		// VS Build Tools 默认只装最小集合，拿不到 cl.exe/link.exe，
		// 必须显式指定 VCTools 工作负载，否则 C++ 和 Rust 白装。
		extra := ""
		if c.Key == "vcbuildtools" {
			extra = "--wait --quiet --norestart --add Microsoft.VisualStudio.Workload.VCTools --includeRecommended"
		}
		b.WriteString(fmt.Sprintf(
			"if (-not (Install-Winget -id %s -label %s -extra %s)) { $global:FAILED += %s }\r\n",
			psQuote(c.WingetID), psQuote(c.Label), psQuote(extra), psQuote(c.Label)))
	}

	b.WriteString(`
Write-Host ""
if ($global:FAILED.Count -gt 0) {
  Say "以下组件安装失败，需要手动处理："
  $global:FAILED | ForEach-Object { Say "  - $_" }
  exit 1
}
Say "全部组件安装完成。"
exit 0
`)
	return b.String()
}

// androidSDKBlock 是 Android SDK 的专用流程。
// 它不能走 winget：官方只发 commandline-tools 的 zip，SDK 本身要用
// sdkmanager 拉，而且必须先接受许可。
func androidSDKBlock(rep *ToolchainReport) string {
	sdkExpr := `($env:LOCALAPPDATA + "\Android\Sdk")`
	if rep != nil && rep.AndroidSDK != "" {
		sdkExpr = psQuote(rep.AndroidSDK)
	}
	const url = "https://dl.google.com/android/repository/commandlinetools-win-11076708_latest.zip"

	return fmt.Sprintf(`
$sdkRoot = %s
Say "Android SDK 目标目录：$sdkRoot"
New-Item -ItemType Directory -Force -Path $sdkRoot | Out-Null

$zip = Join-Path $env:TEMP "cmdline-tools.zip"
if (-not (Test-Path $zip)) {
  Say "下载 commandline-tools（约 130MB）..."
  try {
    Invoke-WebRequest -Uri %s -OutFile $zip -UseBasicParsing
    Say "下载完成"
  } catch {
    Say "ERROR 下载失败：$_"
    Say "可以手动下载 %s 解压后放到 $sdkRoot\cmdline-tools\latest"
    exit 3
  }
}

$tmp = Join-Path $env:TEMP "cmdline-tools-extract"
if (Test-Path $tmp) { Remove-Item $tmp -Recurse -Force }
Say "解压..."
Expand-Archive -Path $zip -DestinationPath $tmp -Force

$latest = Join-Path $sdkRoot "cmdline-tools\latest"
$parent = Split-Path $latest
if (Test-Path $latest) { Remove-Item $latest -Recurse -Force }
New-Item -ItemType Directory -Force -Path $parent | Out-Null
$inner = Join-Path $tmp "cmdline-tools"
if (-not (Test-Path $inner)) {
  Say "ERROR 压缩包结构不是预期的 cmdline-tools/ 目录"
  exit 4
}
Move-Item -Path $inner -Destination $latest
Say "已就位：$latest"

$sdkmanager = Join-Path $latest "bin\sdkmanager.bat"
if (-not (Test-Path $sdkmanager)) {
  Say "ERROR 找不到 sdkmanager.bat"
  exit 4
}

Say "接受许可协议（自动输入 y）..."
$nl = [char]10
$yes = ("y" + $nl) * 40
$yes | & $sdkmanager "--sdk_root=$sdkRoot" --licenses 2>&1 | ForEach-Object { Write-Host "  $_" }

Say "安装 platform-tools / platforms;android-34 / build-tools;34.0.0 ..."
& $sdkmanager "--sdk_root=$sdkRoot" "platform-tools" "platforms;android-34" "build-tools;34.0.0" 2>&1 | ForEach-Object { Write-Host "  $_" }
if ($LASTEXITCODE -ne 0) {
  Say "WARN sdkmanager 返回 $LASTEXITCODE，可能只装了部分"
}

[Environment]::SetEnvironmentVariable("ANDROID_HOME", $sdkRoot, "User")
[Environment]::SetEnvironmentVariable("ANDROID_SDK_ROOT", $sdkRoot, "User")
Say "已写入用户环境变量 ANDROID_HOME=$sdkRoot"
Say "Android SDK 安装完成"
`, sdkExpr, psQuote(url), url)
}

// writeProvisionScript 把脚本落到工作区里。必须落在 WorkspaceRoot 内，
// 否则"工作区内"权限档会把它拦掉。
func writeProvisionScript(keys []string, rep *ToolchainReport) (string, error) {
	dir := filepath.Join(cfgSnapshot().WorkspaceRoot, ".dsh-provision")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	pruneProvisionDir(dir)
	name := fmt.Sprintf("provision-%d.ps1", nowMillis())
	path := filepath.Join(dir, name)
	// Windows 自带的 PowerShell 5.1 在没有 BOM 时按系统 ANSI 代码页读 .ps1，
	// 脚本里的中文（提示、组件名）会全变成乱码写进日志。加 BOM 才能按 UTF-8 解析。
	body := append([]byte{0xEF, 0xBB, 0xBF}, provisionScript(keys, rep)...)
	if err := writeFileAtomic(path, body, 0o644); err != nil {
		return "", err
	}
	return path, nil
}

// pruneProvisionDir 清掉以前留下的安装脚本。
//
// 每次 provision 都会生成一个新的 .ps1，而脚本一旦被拒绝执行或程序中途退出
// 就没人删它，.dsh-provision 会越积越多，里面的 SDK 路径、组件清单也会过期。
func pruneProvisionDir(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	cutoff := time.Now().Add(-6 * time.Hour)
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(strings.ToLower(e.Name()), ".ps1") {
			continue
		}
		info, err := e.Info()
		if err != nil || info.ModTime().After(cutoff) {
			continue
		}
		_ = os.Remove(filepath.Join(dir, e.Name()))
	}
}

// cleanupProvisionScript 在任务结束后删掉本次用到的安装脚本。
// cmd 里可能带引号，先剥掉再判断是不是落在 .dsh-provision 里。
func cleanupProvisionScript(cmd string) {
	lower := strings.ToLower(cmd)
	if !strings.Contains(lower, ".dsh-provision") {
		return
	}
	dir := filepath.Join(cfgSnapshot().WorkspaceRoot, ".dsh-provision")
	fields := strings.FieldsFunc(cmd, func(r rune) bool {
		return r == '"' || r == '\'' || r == ' ' || r == '\t'
	})
	for _, f := range fields {
		if !strings.HasSuffix(strings.ToLower(f), ".ps1") {
			continue
		}
		p := f
		if !filepath.IsAbs(p) {
			p = filepath.Join(dir, filepath.Base(p))
		}
		if withinRootFast(dir, p) {
			_ = os.Remove(p)
		}
	}
}
