package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// signingMeta 是弱机同步时放进 .dsh-signing/signing.json 的内容。
type signingMeta struct {
	Keystore      string `json:"keystore"`
	Alias         string `json:"alias"`
	StorePassword string `json:"storePassword"`
	KeyPassword   string `json:"keyPassword"`
	StoreType     string `json:"storeType"`
}

// escapePropsPath 把 Windows 路径转成 Java properties 的值。
// properties 里反斜杠是转义符，冒号在 key 位置要转义，值里也按惯例转义。
//
// 这里刻意不依赖 filepath.ToSlash：它只在 Windows 上把 \ 转成 /，
// 换个平台行为就变了。手动统一处理两种分隔符，结果才稳定。
func escapePropsPath(p string) string {
	p = strings.ReplaceAll(p, `\`, "/")
	drive := ""
	if len(p) >= 2 && p[1] == ':' {
		drive = p[:1]
		p = p[2:]
	}
	p = strings.ReplaceAll(p, "/", `\\`)
	if drive != "" {
		return drive + `\:` + p
	}
	return p
}

// escapePropsValue 把任意字符串转成 Java properties 里安全的值。
// signing.json 由弱机同步过来，storePassword/keyPassword/storeType/alias
// 如果原样拼进去，其中的换行就能注入额外属性行（例如覆盖 sdk.dir 或塞进
// 一段构建配置）。逐字符转义，风格与 escapePropsPath 保持一致。
func escapePropsValue(s string) string {
	var b strings.Builder
	first := true
	for _, r := range s {
		switch r {
		case '\\':
			b.WriteString(`\\`)
		case '\r':
			b.WriteString(`\r`)
		case '\n':
			b.WriteString(`\n`)
		case ':':
			b.WriteString(`\:`)
		case '=':
			b.WriteString(`\=`)
		case ' ', '\t', '\f':
			// 值开头的空白会被 Java 吃掉，进而改变后续内容的含义。
			if first {
				b.WriteString(fmt.Sprintf(`\u%04x`, r))
			} else {
				b.WriteRune(r)
			}
		default:
			// UTF-8 BOM 和其余控制字符统一写成 \uXXXX。
			if r == '\ufeff' || r < 0x20 {
				b.WriteString(fmt.Sprintf(`\u%04x`, r))
			} else {
				b.WriteRune(r)
			}
		}
		first = false
	}
	return b.String()
}

// writeLocalProperties 让 Gradle 找到 Android SDK。
// 工程的 local.properties 里 sdk.dir 是绝对路径，弱机上同步过来的那份
// 在强机上必然指错，所以每次构建前重写一次。
func writeLocalProperties(root, sdkDir string) error {
	if sdkDir == "" {
		return fmt.Errorf("强机上没有找到 Android SDK")
	}
	body := "sdk.dir=" + escapePropsPath(sdkDir) + "\n"
	return os.WriteFile(filepath.Join(root, "local.properties"), []byte(body), 0o644)
}

// prepareBuild 在任务真正执行前做几件必须在强机侧做的事：
// 补 local.properties、按签名材料生成 keystore.properties。
//
// 返回的字符串会作为 warning 记进任务里；第二个返回值是收尾清理函数，
// 调用方必须在任务结束后执行（可以为 nil）。
func prepareBuild(j *Job) ([]string, func()) {
	if j.Kind != "build" {
		return nil, nil
	}
	var warnings []string
	cleanups := make([]func(), 0, 2)
	cleanup := func() {
		for _, fn := range cleanups {
			fn()
		}
	}
	root := j.WorkDir

	isAndroid := j.Target == "android" || j.Target == "flutter"
	if !isAndroid {
		return nil, nil
	}

	// 1) SDK 路径
	rep := getToolchain(false)
	if rep.AndroidSDK != "" {
		if err := writeLocalProperties(root, rep.AndroidSDK); err != nil {
			warnings = append(warnings, "写 local.properties 失败："+err.Error())
		}
		// Flutter 工程真正的 Gradle 根在 android/，根目录那份它不读
		if j.Target == "flutter" {
			androidDir := filepath.Join(root, "android")
			if st, err := os.Stat(androidDir); err == nil && st.IsDir() {
				if err := writeLocalProperties(androidDir, rep.AndroidSDK); err != nil {
					warnings = append(warnings, "写 android/local.properties 失败："+err.Error())
				}
			}
		}
	} else {
		warnings = append(warnings, "强机上找不到 Android SDK，Gradle 会报 SDK location not found。先跑 remote_provision 装 android-sdk")
	}

	// 2) 签名材料
	stage := filepath.Join(root, ".dsh-signing")
	raw, err := os.ReadFile(filepath.Join(stage, "signing.json"))
	if err != nil {
		if j.Mode == "release" {
			warnings = append(warnings, "release 构建但没有提供签名材料，产物会是 unsigned，不能直接安装")
		}
		return warnings, cleanup
	}

	var meta signingMeta
	if err := json.Unmarshal(raw, &meta); err != nil || meta.Keystore == "" {
		warnings = append(warnings, "signing.json 内容不完整，跳过签名配置")
		return warnings, cleanup
	}

	ksPath := filepath.Join(stage, meta.Keystore)
	if !withinRoot(stage, ksPath) {
		warnings = append(warnings, "signing.json 里的 keystore 路径越界，已忽略")
		return warnings, cleanup
	}
	if _, err := os.Stat(ksPath); err != nil {
		warnings = append(warnings, "signing.json 指向的 keystore 文件不存在："+meta.Keystore)
		return warnings, cleanup
	}

	// Gradle 模板几乎都读工程根目录的 keystore.properties，这里按标准四行生成。
	// 如果工程的 build.gradle 里压根没读这个文件，那只能靠用户自己改。
	var b strings.Builder
	b.WriteString("storeFile=" + escapePropsPath(ksPath) + "\n")
	if meta.StoreType != "" {
		b.WriteString("storeType=" + escapePropsValue(meta.StoreType) + "\n")
	}
	b.WriteString("storePassword=" + escapePropsValue(meta.StorePassword) + "\n")
	if meta.Alias != "" {
		b.WriteString("keyAlias=" + escapePropsValue(meta.Alias) + "\n")
	}
	b.WriteString("keyPassword=" + escapePropsValue(meta.KeyPassword) + "\n")

	propsPath := filepath.Join(root, "keystore.properties")
	// 工程里原本就有这个文件的，先备份，任务结束后还原：
	// 用户自己的签名配置不能被我们悄悄覆盖掉。
	backup := ""
	if old, err := os.ReadFile(propsPath); err == nil {
		backup = string(old)
	}
	if err := os.WriteFile(propsPath, []byte(b.String()), 0o600); err != nil {
		warnings = append(warnings, "写 keystore.properties 失败："+err.Error())
		return warnings, cleanup
	}
	cleanups = append(cleanups, func() {
		if backup != "" {
			_ = os.WriteFile(propsPath, []byte(backup), 0o600)
			return
		}
		// 里面是明文密码，任务跑完就删掉，不留在这台机器的磁盘上
		_ = os.Remove(propsPath)
	})

	// signing.json 里是明文密码，keystore.properties 已经写好，它没有留在
	// 强机磁盘上的必要。keystore 本身要留着，properties 会引用它。
	_ = os.Remove(filepath.Join(stage, "signing.json"))

	warnings = append(warnings,
		"已按 .dsh-signing 里的材料生成 keystore.properties；如果工程的 build.gradle 没有读这个文件，签名不会生效")
	return warnings, cleanup
}
