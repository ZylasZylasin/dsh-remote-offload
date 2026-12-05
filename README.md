> 作者：Zylas ｜ GitHub：https://github.com/ZylasZylasin ｜ 个人站：https://www.zzoppi.top

# dsh-remote-offload


把 DeepSeek Harness（dsh）里的重负载任务，交给局域网里另一台性能更强的 Windows 电脑执行。**渲染和编译都支持，但每一次提交，都必须由人在那台电脑上点「允许」才开始跑。**

- 弱机：dsh 跑在这里，会话、上下文、定时任务都不动，只把「执行」这一步送出去
- 强机：一个绿色单文件 exe，双击即用，带托盘图标，不装任何运行时
- 通道：局域网 HTTP + UDP 广播自动发现，不需要 SSH、不需要配 IP
- 能干的活：Blender / ffmpeg 渲染，Go / Rust / C# / C++ 编 .exe，Android 出 .apk/.aab，前端 / Electron 打包

---

## 它解决什么问题

dsh 的会话在一台常开的机器上，但渲染、编译这类活需要另一台机器的算力。直接在两台机器之间同步工作区很麻烦，把任务丢过去又怕打扰正在使用强机的人。

这个插件只做四件事：**判断该不该用强机、把工程同步过去、等人在强机上点头、把产物拉回来**。渲染是 Blender 自己的命令行，编译是 gradle / cargo / go 自己的命令行，插件不插手具体怎么编。

强机如果连编译器都没装，插件还能帮你把环境装上（winget 或官方安装包），装完再编。

---

## 架构

```
弱机（常开，dsh 在这里）                强机（性能强，可能有人在用）
┌──────────────────────────┐          ┌──────────────────────────┐
│ dsh-plugin-remote-offload│          │ dsh-remote.exe           │
│  ├ 10 个模型可调用工具     │  HTTP    │  ├ 托盘图标               │
│  ├ UDP 监听发现强机        │ ───────> │  ├ 确认窗口（权限下拉）    │
│  ├ 工程打包 / 产物拉取     │ <─────── │  ├ 任务队列 + 进程树管理   │
│  └ 项目识别 / 构建规划     │   UDP    │  ├ 工具链探测 + 环境安装   │
└──────────────────────────┘  广播 <────│  └ 每 3 秒广播一次         │
                              ──────────└──────────────────────────┘
```

**关键设计**：强机每 3 秒向局域网广播一次自己，弱机收到就记住地址。笔记本换 WiFi、IP 变了，广播包里的地址跟着变，不需要你改任何配置。

---

## 强机部署（两种方式任选）

### 方式一：安装程序（推荐）

1. 把 `dsh-remote-setup-v1.3.8.exe` 拷到强机，双击。安装器会**先扫描全机已有的安装**（卸载注册表 + 各盘常见路径），扫到就自动进入升级模式：保留配置和访问令牌，弱机不用重新配对。
2. 三条路径都可以改盘符和文件夹。嫌一个个填麻烦，选好盘符后点 **「一键排列三个目录」**，会自动填成 `<盘符>\dsh-remote\` 下的 **程序 / 数据 / 工作** 三个平级文件夹——这是推荐布局：
   - **程序安装位置**：盘符下拉框切换盘符，或点「浏览…」选任意文件夹（默认 `C:\dsh-remote`，普通权限即可；选 Program Files 需管理员运行）
   - **数据目录**：配置、访问令牌、任务记录、日志放这里（默认 `%LOCALAPPDATA%\dsh-remote`；改到别的盘时安装器会写 `data-dir.txt` 标记，程序照着标记走）
   - **工作区根目录**：弱机工程同步进来、任务唯一能读写的地方
   - 这三个框如果填成同一个或互相嵌套，**安装器会自动拆成三个平级子目录**（程序 / 数据 / 工作）再装，并把结果写回输入框让你看到——不用自己去改。这是刻意的安全边界：任务在工作区里能读写任意文件，程序和令牌不能和它放一起。
3. 可选开始菜单/桌面快捷方式、开机自启；装完点「安装」后程序直接启动。
4. 右键托盘图标 → **「生成配对码」**，记下弹出的 6 位数字。

安装会写 HKCU 卸载注册表项——「设置 → 应用」里能看到 **DSH Remote Helper**，卸载时会询问是否连数据目录一起删（工作区里的工程永远不动）。

### 方式二：绿色单文件（原方式不变）

1. 把 `dsh-remote-v1.3.8.exe` 拷到任意目录，比如 `C:\Tools\dsh-remote\`
2. 双击运行。右下角出现托盘图标。
3. 右键托盘图标 → **「生成配对码」**。

首次运行 Windows 可能提示「未知发布者」，点「更多信息 → 仍要运行」。因为这个 exe 没有代码签名证书，不是病毒。

**可选**：托盘右键菜单里可以切换默认权限档、打开工作区、复制访问令牌、退出。

> 强机不需要装 Node、Python、SSH，也不修改任何系统设置。

---

## 弱机部署（3 步）

1. 把插件压缩包解压出的 `dsh-plugin-remote-offload` 文件夹拷到：
   ```
   %USERPROFILE%\.dsh\profiles\desktop\node_modules\
   ```
   最终路径形如：
   ```
   C:\Users\你的用户名\.dsh\profiles\desktop\node_modules\dsh-plugin-remote-offload\
   ```

2. 打开 dsh → 设置 → 插件 → 添加插件 → 粘贴上面这个文件夹的**绝对路径** → 安装

3. **完全退出 dsh 再重新打开**（不是关窗口，是托盘右键退出）

重启后在会话里问一句「强机在线吗」，它应该会调用 `remote_status`。

---

## 第一次配对

弱机上的 dsh 发现强机后，会告诉你「发现了强机但还没配对」。这时：

1. 看强机托盘弹出的 6 位配对码
2. 告诉 dsh：「配对码是 123456」
3. 它会调用 `remote_pair`，把令牌存到 `%USERPROFILE%\.dsh\remote-offload.json`

配对码 5 分钟有效，用一次就作废。

---

## 日常怎么用

直接说人话就行：

> 「这个场景要渲 1 到 96 帧，扔给强机跑。」

agent 会：

1. 调 `remote_status` → 把强机的 CPU、显卡、忙闲、睡眠设置报给你
2. 问你「现在可以用强机吗」
3. 你说「可以」
4. 调 `remote_sync` 把工程推过去（如果是第一次）
5. 调 `remote_submit` 提交
6. **强机弹窗，你去那台电脑上点「允许」**
7. 点了才开始渲染；没人点就超时作废
8. 跑完自动拉回 `renders/<任务名>/`，弱机弹通知 + 提示音
9. agent 在会话里汇报用时、退出码、产物路径

### 插件提供的 10 个工具

| 工具 | 作用 | 需要你确认 |
|---|---|---|
| `remote_status` | 强机在线/忙闲/显卡/睡眠策略/工具链摘要 | 否 |
| `remote_link` | 发现、扫描、配对、断开、忘记令牌 | 否 |
| `remote_toolchain` | 强机装了哪些编译器，能不能编某类产物 | 否 |
| `remote_sync` | 单独把工程推过去（`remote_build` 会自动做） | 否 |
| `remote_build` | 识别项目 → 同步 → 编译 → 收产物 | **是（强机弹窗）** |
| `remote_provision` | 装编译环境（winget / 官方包） | **是（强机弹窗）** |
| `remote_submit` | 提交任意命令（渲染、脚本、自定义构建） | **是（强机弹窗）** |
| `remote_job` | 查状态、进度、日志、错误诊断 | 否 |
| `remote_fetch` | 拉产物到 `renders/` 或 `builds/` | 否 |
| `remote_cancel` | 按进程树终止任务 | 否 |

---

## 编译与打包（.exe / .apk / 安装包）

不用自己拼构建命令。`remote_build` 会看工程里的标志文件判断类型，挑对应的命令，跑完按规则把产物收进 `output/`。

| 工程里有 | 判定 | 执行的命令 | 产物 |
|---|---|---|---|
| `go.mod` | Go | `go build -trimpath -ldflags "-s -w" -o build\ .`（根目录没有 `package main` 时自动改 `./cmd/...`） | `build/**` |
| `Cargo.toml` | Rust | `cargo build --release` | `target/release/*.exe` |
| `*.csproj` / `*.sln` | .NET | `dotnet publish -c Release -r win-x64 -o build` | `build/*.exe` |
| `CMakeLists.txt` | C++ | `cmake -S . -B build` + `cmake --build build` | `build/**/*.exe` |
| `package.json` | 前端 / Electron | `npm ci` + `npm run build`（Electron release 用 `npm run dist`） | `dist/**` |
| `settings.gradle` | Android | `gradlew.bat assembleRelease --no-daemon` | `app/build/outputs/apk/**/*.apk` |
| `pubspec.yaml` | Flutter | `flutter build apk --release` | `build/app/outputs/flutter-apk/*.apk` |

**识别优先级是 Flutter → Android → Go → Rust → .NET → C++ → Node**，因为 Flutter 工程里也有 `android/` 和 gradle 文件，不先认 Flutter 会判断错。`.sln` 会看里面是 `.csproj` 还是 `.vcxproj` 再决定按 .NET 还是 C++ 编；只有 `pubspec.yaml`、没有 `android/` 的纯 Dart 包不算 Flutter。

### 怎么用

```
「把这个 Go 工程编成 exe，扔强机跑」
```

agent 的流程：

1. `remote_toolchain` 确认强机装了 Go（没装会直接告诉你缺什么）
2. `remote_build(userApproved=false)` 给你一份预演：识别到什么类型、会跑什么命令、产物是什么
3. 你同意后 `remote_build(userApproved=true)`：打包同步 → 强机出计划 → 提交
4. 强机弹窗，你点「允许」，开始编译
5. `remote_job` 看进度（编译类不报百分比，报的是「正在执行 :app:compileReleaseKotlin」这种当前步骤）
6. 编完自动把 `.exe` / `.apk` 拉回 `builds/<任务名>/`

**编译失败时**，插件会从日志里挑出关键错误行（`error:`、`FAILURE: Build failed`、`LNK2019`、`error[E0308]` 之类）并给一句结论，你不用自己去翻两万行日志。

### 同步会自动排除什么

`.git`、`.idea`、`.vs`、`.gradle`、`.dart_tool`、`node_modules`、`build`、`dist`、`target`、`obj`、`bin`、`__pycache__`、`.venv`、`.next`、`out`，以及 `*.apk` / `*.aab` / `*.msi` 这些上一次的产物。

Android 工程的 `local.properties` 里 `sdk.dir` 是绝对路径，同步到强机后必然指错。插件在每次构建前会按强机上真实的 SDK 位置重写这个文件。

### Android release 签名

要出能直接安装的 release 包，需要把 keystore 一起带过去。在说的时候给上路径就行：

> 「打 release 包，keystore 在 `D:\keys\release.jks`，别名 mykey，密码 xxx」

插件会把 keystore 放进工程的 `.dsh-signing/`（**同步完成后立刻从本地删掉**），强机侧据此生成标准的 `keystore.properties`（`storeFile` / `storePassword` / `keyAlias` / `keyPassword` 四行）。

> 注意：这要求工程的 `app/build.gradle` 里确实是读 `keystore.properties` 的（Android 官方模板默认就是这么写的）。如果你的工程用的是别的读法，插件发的包会是 unsigned，构建计划里会提前警告你。

### 用 `remote_submit` 完全自定义

不想用内置命令模板时，`remote_submit` 可以传任意命令，把 `kind` 设成 `build`、`artifacts` 给产物 glob 即可：

```json
{
  "name": "my-build",
  "kind": "build",
  "command": "msbuild MyApp.sln /p:Configuration=Release /m",
  "artifacts": ["bin/Release/**/*.exe"],
  "userApproved": true
}
```

---

## 强机没装编译环境怎么办

新装的 Windows 大概率什么都没有。`remote_provision` 负责自动装：

```
「强机没装 Go，帮我装一下」
```

agent 会先报清单（装哪些、多大、大概多久），你同意后走后台任务队列，装的过程中弱机可以一直查进度。

| 组件 | 来源 | 下载量 |
|---|---|---|
| Go | `GoLang.Go` | 150 MB |
| .NET SDK 8 | `Microsoft.DotNet.SDK.8` | 250 MB |
| Node.js LTS | `OpenJS.NodeJS.LTS` | 100 MB |
| Microsoft OpenJDK 21 | `Microsoft.OpenJDK.21` | 180 MB |
| Rust（rustup） | `Rustlang.Rustup` | 800 MB |
| CMake / Ninja | `Kitware.CMake` / `Ninja-build.Ninja` | 55 MB |
| VS 生成工具（MSVC） | `Microsoft.VisualStudio.2022.BuildTools` | 2.5 GB |
| Android SDK | 官方 commandline-tools + sdkmanager | 1.2 GB |
| Flutter | `Google.Flutter` | 1.2 GB |

**磁盘要留 30 GB**：Android 全套装完 8-12 GB（还要给 Gradle 依赖留空间），MSVC 4-6 GB，其余加起来 4 GB 左右。

几个必须知道的点：

- 需要 **winget**（Win10 1809 以后自带）。没有的话插件会直接告诉你装不了，不会瞎试
- 装 machine 级的包会弹 **UAC 授权窗口**，得在强机上点「是」，不然会一直卡着
- Android SDK 装完会自动写 `ANDROID_HOME` / `ANDROID_SDK_ROOT` 用户环境变量
- 装完建议 `remote_toolchain(refresh=true)` 复核一遍，避免"装了一半"的情况

---

## 编译类任务的确认频率（信任窗口）

渲染是投一次跑两小时，每次确认很合理。但编译是「改一行、编一次、看报错、再改」，来回十几趟，每次都弹窗就没法用了。

所以编译类任务默认这样：

| 任务类型 | 确认方式 |
|---|---|
| 渲染（`kind=render`） | 每次弹窗 |
| 编译（`kind=build`） | **首次确认 + 2 小时信任窗口** |
| 装环境（`kind=provision`） | 每次弹窗 |
| 其他脚本（`kind=script`） | 每次弹窗 |

信任窗口绑定的是 **工程路径 + 权限档 + 命令指纹**（命令原文归一化后的摘要）。换工程、改权限档、或者下一条命令和上一条不是同一条，都不会命中窗口——「编一次」和「删一次」不会被当成同一件事。窗口内只要命令里出现这些东西，信任**立即作废**，重新弹窗：

> `del /s`、`rmdir /s`、`format X:`、`reg delete`、`shutdown`、`bcdedit`、`vssadmin delete`、`cipher /w`、`powershell -enc`、`iwr ... | iex`、`schtasks /create`、`sc create`、`takeown`

窗口时长可以在强机托盘菜单里改，也可以随时点「清除编译信任」全部作废。默认 120 分钟。

---

## 强机托盘菜单一览

右键点托盘里的 `dsh-remote` 图标，这些设置都在里面，改完立刻生效、自动存进 `config.json`：

| 菜单项 | 作用 | 可选值 |
|---|---|---|
| 打开工作区 | 用资源管理器打开强机上的工作区根目录 | — |
| 打开任务记录 | 每个任务一个文件夹：`run.bat` / `run.log` / `job.json` / `output/` | — |
| 生成配对码（给弱机用） | 生成 6 位码，5 分钟内有效，一次性 | — |
| 复制访问令牌 | 令牌进剪贴板。**拿到令牌就等于拿到派任务的权限**，别贴在聊天群里 | — |
| 查看开发环境 | 扫一遍编译器，报告装了什么、能编什么、缺什么 | — |
| 清除编译信任窗口 | 立即作废所有工程的信任，下次编译重新弹窗 | — |
| 默认权限 | 本机允许的**最高**档位，远端只能收紧不能放宽 | 只读 / 工作区内 / 完全放开 |
| 单任务超时 | 超过这个时间还没结束就整棵进程树强杀，日志里写明是超时 | 不限制 / 1 / 2 / 4 / 8 小时（默认 6 小时） |
| 编译信任窗口 | 同一条命令批准后多久内不再弹窗 | 每次问 / 30 / 60 / 120 / 240 分钟（默认 120） |
| 退出 | 取消所有任务并退出 | — |

> 「单任务超时」是必须存在的：一个卡在等输入的构建会永久占着运行位，之后所有提交都被判「队列已满」，弱机那边只会看到无限轮询。默认 6 小时是给大场景渲染留的余量；纯编译环境可以调小到 1 小时。

---

## Blender 专用：贴图不会丢

Blender 工程里的贴图通常是外部文件引用，换台机器就找不到。插件包里的 `blender/dsh_pack.py` 把所有资源**打包进 .blend 本身**，同步时只传一个文件。

**预检（只报告不改）：**

```
blender -b scene.blend --python dsh_pack.py -- --check
```

退出码 `2` 表示有缺失资源，此时不要提交渲染。

**打包并另存：**

```
blender -b scene.blend --python dsh_pack.py -- --out scene_packed.blend
```

**打包后渲染（提交给强机的命令）：**

```
blender -b scene_packed.blend -o //output/f_#### -F PNG -a
```

配合 `remote_submit` 的 `frameStart` / `frameEnd`，插件能算出渲染进度百分比。

> Blender 必须在强机的 PATH 里，或者把可执行文件的全路径写进命令。`remote_status` 会告诉你找没找到。

---

## 安全边界（请务必读）

**这是给可信局域网用的工具，不是给公网用的。**

| 事项 | 现状 |
|---|---|
| 传输加密 | 没有。明文 HTTP，同网段的人抓包能看到命令和文件 |
| 鉴权 | 一个 48 位随机令牌，放在 `Authorization` 头里 |
| 执行隔离 | 「工作区内」档位会拦截命令里指向工作区外的绝对路径，但**挡不住刻意调用的系统命令** |
| 令牌存储 | 弱机明文存在 `%USERPROFILE%\.dsh\remote-offload.json` |
| 强机侧 | 每次执行都要人点「允许」，这是最有效的一道闸 |

**「工作区内」能做到什么**：进程的工作目录被锁在工程目录，命令里出现的绝对路径会被逐个检查，指向外部**目录**或不存在的路径直接拒绝提交。它能挡住 99% 的误操作（比如 agent 想删 C 盘某个文件）。

引用工作区之外**已存在的文件**是放行的 —— 否则 `"C:\Program Files\Blender\blender.exe" -b scene.blend` 这种正常渲染命令都跑不了。这是刻意的取舍：拦"往外写"，不拦"调外面的程序"。

**「工作区内」做不到什么**：Windows 没有容器级隔离。一个刻意构造的、通过环境变量或管道间接访问外部路径的命令，仍然可能绕过去。如果你需要真正的硬隔离，得用专用低权限账户 + ACL，这不在本插件范围内。

**信任窗口是软约束**。编译类任务有 2 小时免确认窗口，靠的是「命令里没有危险模式」这个判断。它认的是常见破坏性动词，认不出一个精心伪装的命令。信任窗口换工程即失效，也可以用托盘菜单一键清空。

**装环境会改系统状态**。`remote_provision` 走 winget 装 machine 级包，会写注册表和 Program Files。这个动作每次都要你点确认，并且有 UAC 兜底。不想让它动系统的，就别用这个工具，自己在强机上手工装。

---

## 故障排查

**profile 里看得到插件（已注册），但 10 个 `remote_*` 工具一个都不出现**

1.3.3 起先打开状态快照：`%USERPROFILE%\.dsh\remote-offload-status.json`（设了 `DSH_HOME` 就在对应目录）。
它只有一个文件、始终是最新的，`stage` 字段直接告诉你卡在哪一步：

| `stage` | 含义 | 下一步 |
|---|---|---|
| 文件不存在 / `module-loaded` | 模块没被挂载，或 40 秒内 `apply` 都没跑 | 到下面第 2 步查组合层；确认装完已**重启 dsh**（bundle 不热生效） |
| `pending-suspected` | `apply` 一直没执行——Cordis 里 `inject: ['tools']` 是硬依赖，tools 服务没就绪时插件停在 PENDING | 当前 profile 缺提供 tools 服务的基础 bundle；换回 web/desktop 默认 profile，或把 `dsh-base` 加进该 profile 的 bundles |
| `failed` | 加载失败 | 看 `error` 字段；`找不到 @deepseek-ai/dsh-tools` 时用 `dsh plugin --profile <名字> add <目录>` 重装，让 pnpm 处理依赖链接 |
| `registered-with-errors` | 部分工具被宿主拒绝 | 看 `errors` 数组，把具体 schema 错误发出来 |
| `registered` 且 `tools: 10` | 工具已经进了宿主注册表 | 重启 dsh web；若仍看不到，检查当前会话的预设是否启用了该插件 |

2. 查组合层是否真的有这一行：`dsh web --dump-config | grep -i remote-offload`。
   没有 `# == dsh-plugin-remote-offload` 层，说明 bundle 没被 profile 引用——`dsh plugin add` 只加依赖，
   必须重启后才挂载；patch 里的 `name` 必须和包名一致，写错会被 Loader 静默跳过。

3. 要逐条过程就打开完整日志：`%USERPROFILE%\.dsh\remote-offload-boot.log`
   （`apply 开始`、每个工具注册成功/被拒的原因、40 秒 PENDING 探针都在里面）。

1.3.x 起插件不再"静默降级"：依赖定位不到、注册表不可用、10 个工具全部注册失败，
都会显式失败并写进状态文件和日志，而不是装成"成功"却什么都用不了。

**双击 exe 完全没反应（没有图标、没有窗口、没有报错）**

按这个顺序判断，三步就能定位：

1. **看 exe 同目录有没有 `dsh-remote.log`**
   - 有，打开它，最后几行会写明卡在哪一步（`gui: 创建主窗口` / `创建托盘图标失败` 等）。
   - 没有，说明进程根本没跑起来 —— 跳到第 3 步。
2. **在 cmd 里跑一次自检**（不是双击，是打开 cmd 再输入）：
   ```
   dsh-remote.exe -diag
   ```
   它会依次检查：系统版本、日志能不能写、45717/45718 端口是否被占、工作区能否写，
   最后真的创建一次托盘图标（4 秒后自动退出）。哪一行显示 `失败`，问题就在那。
3. **连自检窗口都不弹出**
   说明 exe 没有真正执行，只剩两种可能：
   - **安全软件拦截**：360 / 火绒 / Defender 对"未签名 + 监听端口 + 局域网广播"的 exe 很容易直接拦掉，
     而且不弹提示。看安全软件的拦截记录，把 `dsh-remote.exe` 加进白名单。
     这也是为什么本程序没有代码签名证书时，宁可让你手动加白名单。
   - **系统版本过低**：Go 1.21 编出来的程序要求 **Windows 10 1809 或更高**（Server 2016+）。
     Win7 / Win8 上表现就是双击毫无反应。用 `winver` 确认。

**进程在跑，但找不到托盘图标**

Windows 11 默认把新图标折叠进任务栏的「^」里。点开「^」拖到任务栏上即可。
如果再双击一次 exe，1.2.0 之后会弹窗提示「已经在运行」，而不是静默退出 —— 看到这个提示就说明它其实活着。

**弱机说找不到强机**

1. 确认强机上的 `dsh-remote.exe` 还在托盘里（可能被误关了）
2. 两台机器在同一个网段吗？（`ipconfig` 看前三段是否一致）
3. 公司 WiFi 可能开了 AP 隔离，广播过不去。让 agent 调 `remote_link(action="scan")` 主动扫网段
4. 还是不行就在 `cordis.patch.yml` 的 `peers` 里手填 `"192.168.1.10:45717"`

**强机端口被占用**

托盘菜单退出后重新启动。默认端口 45717（HTTP）/ 45718（UDP），改动需要同时改 `%LOCALAPPDATA%\dsh-remote\config.json` 和插件的 `cordis.patch.yml`。

**弹窗一直不出现**

任务提交后强机只在托盘弹气泡。如果 Windows 的「专注助手」开着，通知会被静音。直接看托盘的 `dsh-remote` 图标有没有变成「等待确认」。

**任务一直停在「等待确认」**

强机上同时最多挂 6 个待确认任务——每个都是一个真窗口，堆多了用户没法正常用电脑。超过上限时提交会直接被拒并告诉你原因。去强机把弹出的窗口处理掉（允许或拒绝），或者让 agent 调 `remote_cancel` 撤掉不要的。

审批窗口默认 10 分钟没人点就作废（`approvalTimeoutSec`，可从 `/api/settings` 收紧但不能放宽）。**注意**：作废后任务状态是 `expired` 而不是 `failed`，日志里会写明「审批超时」。重启 `dsh-remote.exe` 也会把还在等确认的任务全部判作废——弹窗跟着进程一起没了，没人会再点它。

**任务一直是 running，日志不再增长**

先看 `remote_job` 返回的 `logSize` 两次是不是一样：一样就是真卡了。卡住的进程会永久占住运行位，所以强机侧有「单任务超时」（默认 6 小时）兜底，到点整棵进程树强杀并在 `error` 里写明是超时。等不及就直接 `remote_cancel`，它是 `taskkill /T /F`，会把 gradle / npm / rustc 这些子进程一起收掉。

如果进程卡在等你输入（比如某个脚本弹了 `pause` 或要密码），表现也是这样：日志停住、没有任何报错。这种情况只能取消。

**提示「这个工作目录下已经有任务在跑」**

同一个工程目录同时只允许一个任务。`output/`、`local.properties`、`keystore.properties` 都是按工作目录共用的，两个任务一起跑会互相覆盖产物、互相删签名文件。等前一个结束，或者先取消它。

**发现不了强机，但 IP 明明是对的**

1.3.0 起，强机的广播带了用配对令牌算的 HMAC 签名。弱机上已经存过令牌时，签名对不上的广播会被**直接丢弃**（防止同网段有人冒充你那台强机骗走令牌）。所以：

- 强机重装过、或删过 `config.json`（令牌换了）→ 弱机这边必须重新配对
- 只改了强机的 IP 不影响签名（签名不绑 IP），不用重新配对

诊断日志（`%USERPROFILE%\.dsh\remote-offload-boot.log`）里也会记一笔。不过更方便的是看返回值：`remote_link(action="list")` 和 `remote_status` 都会带 `beaconRejected` 字段，写明收到过几条、最后一条来自哪个地址——只报地址和时间，不带令牌内容。

**渲染跑到一半断了**

多半是强机睡眠了。插件**不会**修改你的电源设置，但 `remote_status` 会显示「插电后多少分钟无操作睡眠」。如果这个时间比预估渲染时长短，强机会在弹窗里红字警告。

**产物拉回来是空的**

检查强机上的 `outputDir`（`remote_job` 会返回）。如果 Blender 的输出路径写的是绝对路径，产物会落在工作区外面，插件拉不到。命令里请用 `//output/` 这种相对路径。

**编译说缺环境，但明明装了**

多半是装完没刷新 PATH。Windows 上装完新软件，已经运行的进程读不到新 PATH。做法：退出 `dsh-remote.exe` 再启动一次，然后 `remote_toolchain(refresh=true)`。如果还认不到，说明它装到了用户级 PATH，需要重新登录 Windows。

**Android 构建报 `SDK location not found`**

强机上没有 Android SDK，或者 `local.properties` 里的路径不对。插件每次构建前会重写这个文件，前提是 `remote_toolchain` 能报出 `androidSdk`。报不出来就先跑 `remote_provision(components=["android-sdk"])`。

**Android release 出来的包装不上**

看构建计划的 `needSigning`。如果工程没配 `signingConfigs`，或者你没有提供 keystore，产物是 unsigned。`remote_job` 的 `warnings` 里会有说明。

**Gradle 跑到一半卡住不动**

首次构建要下载 Gradle 发行包和依赖，几百 MB，网络差的时候看起来就像卡死。用 `remote_job` 对比 `logSize` 有没有在涨——涨了就是在下，没涨才是真卡。卡住就 `remote_cancel`。

**编译报「不是内部或外部命令」**

那个工具不在 PATH 里。`remote_toolchain` 会告诉你哪个没找到，装完记得重启 exe。

**`tar` 打包失败，或者同步特别慢**

Windows 10 1803 之前没有自带 `tar.exe`，会退回 `Compress-Archive`——它**不支持排除目录**，`node_modules` 会被整个打进去。看 `remote_build` 返回里的 `synced.method`，如果是 `compressed-archive` 就是这种情况。升级系统，或者手动把无关目录挪走。

---

## 已知限制

- **一次只跑一个任务**。强机默认单并发，避免两个渲染互抢显存、两个构建互抢 CPU。可以在强机托盘或 `/api/settings` 改成最多 4。
- **不做分帧并行**。想要两台机器同时渲不同帧，请用 BlendFarm / WeRender 这类专门的渲染农场，本插件不重复造这个轮子。
- **不做分布式编译**。整包丢到强机跑，不用 distcc / sccache 那种把编译单元拆开的方案——弱机性能弱，拆开反而更慢。
- **只支持 Windows 强机**。exe 是用 Win32 API 编的，Linux/macOS 跑不了。弱机可以是任何能跑 dsh 的系统。
- **大工程同步慢**。超过 8GB 会直接拒绝，建议把素材放网络盘。
- **编译进度不是真百分比**。除了 MSBuild 会给百分比，其他构建系统（Gradle / cargo / go）只报「当前在干什么」。不伪造进度条是刻意的选择。
- **Android release 签名依赖工程约定**。插件按 Android 官方模板的 `keystore.properties` 四行格式生成，工程用别的读法就不生效，构建计划里会提前警告。
- **dsh 仍在预览版**。插件强依赖 `@deepseek-ai/dsh-tools` 的 `defineTool`：找不到它时插件会**加载失败并写清试过哪些路径**，不再降级成裸对象注册（那条路只会让宿主报一堆看不懂的 schema 错误）。

---

## 交付物

只发三个文件，别拿错：

| 文件 | 用途 |
|---|---|
| `dsh-remote-setup-v1.3.8.exe` | 强机侧**安装程序**（选盘符/文件夹、自定义数据与工作区目录、扫描已有安装、带卸载） |
| `dsh-remote-v1.3.8.exe` | 强机侧，绿色单文件，双击即用（安装器内嵌同一份主程序） |
| `dsh-remote-offload-plugin-v1.3.8.zip` | 弱机侧插件，解压后是一个 `dsh-plugin-remote-offload` 文件夹 |

下面是源码仓库结构，只在你要自己重新编译时才有用。

---

## 目录结构

```
dsh-remote-offload/
├── README.md
├── QUICKSTART.md
├── CHANGELOG.md
├── LICENSE
├── .gitignore
├── weak-side/
│   └── dsh-plugin-remote-offload/     ← 拷到弱机 node_modules
│       ├── package.json
│       ├── cordis.patch.yml
│       ├── index.js
│       ├── lib/{plugin,tools,client,discovery,sync,notify,boot,dshTools}.js
│       └── blender/dsh_pack.py         ← 随插件一起发布，不用单独下载
└── strong-side/
    ├── build.md
    ├── installer/                     ← 安装程序源码（独立模块）
    │   ├── main.go / logic.go         UI 与安装/卸载/扫描逻辑
    │   ├── app.manifest               安装器清单（rsrc 打包为 .syso）
    │   ├── payload/                   go:embed 载荷目录，构建时放入主程序
    │   └── build.sh                   先编主程序再编安装器
    ├── verify/                        纯逻辑断言（run.sh 抽取源码函数运行）
    └── src/
        ├── app.manifest   Win32 清单（DPI / 控件 v6 / longPath）
        ├── main.go        托盘、菜单、模式分发
        ├── config.go      配置与路径工具
        ├── jobs.go        任务状态机、执行、进度
        ├── build.go       项目识别、命令生成、产物收集
        ├── build_prepare.go local.properties / keystore.properties
        ├── toolchain.go   编译器探测
        ├── provision.go   环境安装脚本生成
        ├── diagnostics.go 构建错误提取
        ├── trust.go       信任窗口与危险命令
        ├── approval.go    确认窗口
        ├── stats.go       CPU / GPU / 磁盘采集
        ├── discovery.go   UDP 广播
        └── api.go         HTTP 接口
```

---

## 许可

MIT，见 [LICENSE](LICENSE)。

Copyright (c) 2026 ZylasZylasin

---

## 关于作者

**Zylas**（GitHub: ZylasZylasin）

- GitHub：<https://github.com/ZylasZylasin>
- 个人站：<https://www.zzoppi.top>
- 联系邮箱：zylas.zzoppi@outlook.com

本项目以 MIT 许可开源，欢迎 issue 与 pull request。
