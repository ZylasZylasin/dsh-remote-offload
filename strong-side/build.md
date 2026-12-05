# 从源码编译

源码仓库**不含编译产物**（exe / syso），需要自己构建。

## 环境

- Go 1.21 或更高
- rsrc：生成 Win32 清单资源（`.syso`），安装命令 `go install github.com/akavel/rsrc@latest`
- 不需要 Windows 机器：可以从 Linux/macOS 交叉编译

## 一键构建安装器（内含主程序）

```bash
# 先用 rsrc 生成清单 .syso，再编主程序塞进 payload/，最后编安装器本体
cd strong-side/installer && ./build.sh ../dsh-remote-setup.exe
```

## 单独构建绿色版主程序

```bash
cd strong-side/src

# 生成 Win32 清单资源（.syso 是构建产物，不随仓库提交；必须有它，
# 否则编译出的程序缺少 DPI 感知与 common controls v6，托盘/窗口行为会异常）
rsrc -manifest app.manifest -o rsrc_windows_amd64.syso

# 依赖已锁在 go.mod 里（lxn/walk 的传递依赖 golang.org/x/sys 必须锁在 0.20.0，
# 新版本要求 Go 1.26+，会编译失败）
GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -H=windowsgui" -o ../dsh-remote.exe .
```

`-ldflags="-s -w"` 去掉符号表和调试信息，体积从 13MB 降到约 9MB。
`-H=windowsgui` 把子系统设成 GUI：双击托盘程序不再弹黑色控制台窗口。
代价是调试参数看不到输出，所以源码里对 `-token` / `-perf` / `-headless` 做了
`AttachConsole`，从 cmd 里启动时输出照常可见。

## 调试

```bash
# 不开托盘，只起服务（看日志方便；从 cmd 启动才有输出）
dsh-remote.exe -headless

# 打印访问令牌
dsh-remote.exe -token

# 打印一次系统状态采集结果（排查 GPU/睡眠检测）
dsh-remote.exe -perf
```

## 代码结构

| 文件 | 职责 |
|---|---|
| `main.go` | 入口、托盘菜单、生命周期 |
| `config.go` | 配置读写、令牌、路径越界判断 |
| `api.go` | HTTP 路由、鉴权、配对、文件收发、工具链与构建接口 |
| `jobs.go` | 任务状态机、进程启动与追踪、进度解析、产物归档 |
| `approval.go` | 确认窗口（自绘，带权限下拉与信任勾选）、托盘图标绘制 |
| `stats.go` | CPU / 内存 / GPU / 会话 / 睡眠设置采集 |
| `discovery.go` | UDP 广播 |
| `toolchain.go` | 编译器探测（go/rustc/cargo/dotnet/msvc/cmake/node/java/gradle/adb/flutter/winget） |
| `build.go` | 项目类型识别、构建命令生成、产物 glob 收集 |
| `build_prepare.go` | 构建前补 `local.properties`、生成 `keystore.properties` |
| `provision.go` | 环境安装脚本生成（winget 包表 + Android SDK 专用流程） |
| `diagnostics.go` | 从构建日志提取关键错误行 |
| `trust.go` | 编译类任务的信任窗口与危险命令识别 |

## 数据位置

- 配置：`%LOCALAPPDATA%\dsh-remote\config.json`
- 任务：`%LOCALAPPDATA%\dsh-remote\jobs\<id>\`
  - `job.json` 状态
  - `run.cmd` ASCII 启动器（先 `chcp 65001`，再 call `run.bat`）
  - `run.bat` 实际执行的脚本（UTF-8，命令里带中文也不会乱码）
  - `run.log` 全部输出
- 工程：默认 `%USERPROFILE%\dsh-remote-workspace\projects\<项目名>\`
- 工具链探测缓存：`%LOCALAPPDATA%\dsh-remote\toolchain.json`
- 信任窗口：`%LOCALAPPDATA%\dsh-remote\trust.json`

**数据目录可以重定向**（安装器就是这么做的）：按优先级依次尝试

1. 环境变量 `DSH_REMOTE_DATA`（绝对路径且目录存在）
2. exe 同目录的 `data-dir.txt`（安装器写的一行路径；数据目录等于默认位置时不写，保持绿色单文件行为）
3. `%LOCALAPPDATA%\dsh-remote`
- 安装脚本：`<工作区>\.dsh-provision\provision-<时间戳>.ps1`

## 改了端口要注意

`config.json` 里的 `port` / `udpPort` 改了之后，弱机插件的 `cordis.patch.yml`
里 `httpPort` / `udpPort` 必须同步改，否则发现不到。
