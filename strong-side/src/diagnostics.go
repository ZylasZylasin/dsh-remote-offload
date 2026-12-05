package main

import (
	"regexp"
	"strings"
)

// diagRule 是"这行说明出错了"的判定规则。命中就收进诊断列表，
// 省得模型去读两万行构建日志。
type diagRule struct {
	re   *regexp.Regexp
	kind string
}

var diagRules = []diagRule{
	// 通用编译器
	{regexp.MustCompile(`(?i)^\s*error\b`), "error"},
	{regexp.MustCompile(`(?i)\berror:\s`), "error"},
	{regexp.MustCompile(`(?i)^.*error\s+TS\d+`), "typescript"},
	{regexp.MustCompile(`(?i)\berror\s+C\d{4}\b`), "msvc"},
	{regexp.MustCompile(`(?i)\berror\s+LNK\d+\b`), "linker"},
	{regexp.MustCompile(`(?i)\berror\[E\d+\]`), "rust"},
	{regexp.MustCompile(`(?i)undefined reference to`), "linker"},
	{regexp.MustCompile(`(?i)cannot find (symbol|module|-l)`), "linker"},

	// 构建系统
	{regexp.MustCompile(`(?i)FAILURE:\s*Build failed`), "gradle"},
	{regexp.MustCompile(`(?i)^\s*BUILD FAILED`), "gradle"},
	{regexp.MustCompile(`(?i)Execution failed for task`), "gradle"},
	{regexp.MustCompile(`(?i)Could not (resolve|find) `), "dependency"},
	{regexp.MustCompile(`(?i)SDK location not found`), "android-sdk"},
	{regexp.MustCompile(`(?i)Failed to install the following Android SDK`), "android-sdk"},
	{regexp.MustCompile(`(?i)Keystore was tampered with`), "signing"},
	{regexp.MustCompile(`(?i)task ':.*' not found`), "gradle"},
	{regexp.MustCompile(`(?i)MSB\d{4}`), "msbuild"},
	{regexp.MustCompile(`(?i)CMake Error`), "cmake"},

	// 运行时 / 环境缺失
	{regexp.MustCompile(`(?i)ModuleNotFoundError|ImportError: No module`), "python"},
	{regexp.MustCompile(`(?i)npm ERR!`), "npm"},
	{regexp.MustCompile(`(?i)ELIFECYCLE`), "npm"},
	{regexp.MustCompile(`(?i)is not recognized as an internal or external command`), "path"},
	{regexp.MustCompile(`不是内部或外部命令`), "path"},
	{regexp.MustCompile(`系统找不到指定的路径|系统找不到指定的文件`), "path"},
	{regexp.MustCompile(`(?i)command not found`), "path"},
	{regexp.MustCompile(`(?i)拒绝访问|Access is denied`), "permission"},
	{regexp.MustCompile(`(?i)go: cannot find (main|module)`), "go"},
	{regexp.MustCompile(`(?i)linker .*not found|link\.exe.*not found`), "toolchain"},
	{regexp.MustCompile(`(?i)No such file or directory`), "path"},
}

// 这些行即使含 error 字样也是噪声，不该进诊断。
var diagNoise = []*regexp.Regexp{
	regexp.MustCompile(`(?i)0 errors?`),
	regexp.MustCompile(`(?i)no errors?`),
	regexp.MustCompile(`(?i)error[- ]free`),
	regexp.MustCompile(`(?i)--error-`),
	regexp.MustCompile(`(?i)errorlevel`),
}

// extractDiagnostics 从构建日志里挑出关键错误行，去重、截断、限量。
func extractDiagnostics(logText string, max int) []string {
	if max <= 0 {
		max = 20
	}
	lines := strings.Split(strings.ReplaceAll(logText, "\r\n", "\n"), "\n")
	// 只看最后 6000 行：构建早期的错误往往已经被后面的噪声淹没，
	// 但真正导致失败的通常是末尾那几条。
	if len(lines) > 6000 {
		lines = lines[len(lines)-6000:]
	}

	seen := map[string]bool{}
	var out []string
	for _, raw := range lines {
		line := strings.TrimSpace(raw)
		if line == "" || len(line) > 400 {
			continue
		}
		noisy := false
		for _, n := range diagNoise {
			if n.MatchString(line) {
				noisy = true
				break
			}
		}
		if noisy {
			continue
		}
		hit := false
		for _, r := range diagRules {
			if r.re.MatchString(line) {
				hit = true
				break
			}
		}
		if !hit {
			continue
		}
		key := strings.ToLower(line)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, line)
		if len(out) >= max {
			break
		}
	}
	return out
}

// classifyDiag 给诊断起一个人话结论，让模型不用自己归纳。
func classifyDiag(diags []string) string {
	if len(diags) == 0 {
		return ""
	}
	joined := strings.ToLower(strings.Join(diags, "\n"))
	switch {
	case strings.Contains(joined, "sdk location not found") || strings.Contains(joined, "android sdk"):
		return "Android SDK 路径没配好，检查强机的 ANDROID_HOME 和工程的 local.properties"
	case strings.Contains(joined, "keystore"):
		return "签名配置有问题：keystore 文件或密码不对"
	case strings.Contains(joined, "could not resolve"):
		return "依赖下载失败，多半是网络问题或仓库地址不通"
	case strings.Contains(joined, "error[e"):
		return "Rust 编译错误，看第一条 error[E....] 的详细信息"
	case strings.Contains(joined, "lnk") || strings.Contains(joined, "undefined reference"):
		return "链接阶段失败：通常是缺少库或符号，注意 x86/x64 是否一致"
	case strings.Contains(joined, "不是内部或外部命令") || strings.Contains(joined, "not recognized"):
		return "命令找不到：这个工具没装，或者不在 PATH 里"
	case strings.Contains(joined, "access is denied") || strings.Contains(joined, "拒绝访问"):
		return "权限不足：文件被占用，或者需要更高权限"
	case strings.Contains(joined, "npm err"):
		return "npm 阶段失败，先看 package.json 的 scripts 和依赖版本"
	}
	return "构建失败，按下面的错误行定位"
}
