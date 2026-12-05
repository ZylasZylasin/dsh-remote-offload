# 变更记录

## 1.3.8 — 审批窗口架构性重写（强机 GUI）

v1.3.7 的"PostMessage 异步关窗"未能解决现象：点「允许执行」后倒计时停住、
白窗出现、审批窗口不消失。逐行追 walk 源码后确认三者同源——`showApproval`
用 `mw.Synchronize(闭包里 dlg.Run())` 起的是**嵌套 modal 循环**；关闭时无论
`Close(0)` 还是 PostMessage WM_CLOSE，最终都走 `FormBase.WndProc` 的 WM_CLOSE
分支：`SetWindowPos(owner, SWP_SHOWWINDOW)` 把空主窗口显示成白底（白窗），
再 `fb.close() → Dispose()` 递归销毁整棵子控件树，任一控件卡住都会让
`fb.hWnd` 归不了零 → `for fb.hWnd != 0` 永不退出 → 窗口不消失；而倒计时停
是 `closeWith` 里 `timer.Stop()` 早已生效。v1.3.7 只改了"关窗消息怎么送"，
没碰到这条链，所以现象完全不变。

本次从架构上消除该链（仅改 `approval.go` / `main.go`）：
- **去掉 modal 循环**：审批窗口改为非模态 `dlg.Show()`，由主消息循环
  `mw.Run()` 统一分发；不再调用 `dlg.Run()`。
- **结果走 channel**：`answer chan approvalDecision`（缓冲 1）交付答复，
  `settle` 用 `finished.Swap` 保证只生效一次。任务能否继续不再依赖窗口销毁。
- **关闭只做 Hide**：`hideApproval` 用 `SetVisible(false)`（ShowWindow SW_HIDE），
  不发 WM_CLOSE、不 Dispose —— 既无白窗，也不会卡在销毁子控件。右上角 X /
  Alt+F4 经 `Closing()` 事件取消默认关闭并转成"拒绝"，走同一路径。
- **双层兜底**：UI 线程异常时 `select + 超时` 仍让任务以 rejected 返回，不永久卡住。
- **打开工作区 / 任务记录**：`openPath` 去掉 `HideWindow`（explorer 被
  CREATE_NO_WINDOW 隐藏导致"点了没反应"），启动失败改为 `notifyError` 可见反馈。

验证：gofmt 干净、`GOOS=windows go vet`/交叉编译通过、强机断言 103 项全过；
新增"审批架构断言"，锁定 showApproval 不得回潮到 `dlg.Run()` modal 循环。

## 1.3.7 — 审批弹窗卡死修复（强机 GUI）

修复点"允许执行"后审批窗口不消失、倒计时停住、背后残留白色主窗口的问题。
插件侧本次无代码改动，版本号随主程序对齐；HMAC 域分隔前缀与 1.3.6 一致，仍须配套升级。

- **点允许后弹窗卡死、任务不执行（高）**：`approval.go` 的 `closeWith` 原来调用
  `dlg.Close(0)`，walk 内部是 `SendMessage(WM_CLOSE)` **同步**执行。而"允许执行"
  的 `OnClicked` 正跑在按钮的 `BN_CLICKED` 消息栈里，在其中同步销毁对话框会让
  `Dispose()` 递归销毁"当前正被点击的按钮"，modal 循环卡死、`dlg.Run()` 不返回，
  `showApproval` 的 `<-done` 永久阻塞——这次任务实际不会执行，还会堵住后续审批。
  修复：新增 `postClose()` 用 `PostMessageW` 异步投递 `WM_CLOSE`，按钮回调先返回，
  关闭在下一轮消息循环执行，不在自己的消息栈里销毁窗口。
- **背后白色区域**：walk 关闭模态框时会用 `SWP_SHOWWINDOW` 把 owner（被 `Hide()`
  藏起来的空主窗口）重新显示，留下一片白底。修复：`dlg.Run()` 返回后在主窗口
  线程上 `mainWindow.Hide()` 藏回去。
- **兜底加固**：关闭后 `finished.Store(true)`，让队列中残留的倒计时 tick 立即退出，
  不再对已销毁的控件 `SetText`。

验证：gofmt 干净、windows vet 通过、交叉编译成功、强机断言 103 项全过。
说明：这是 GUI 消息时序问题，已在源码层按 walk 的 `SendMessage`/`Dispose` 语义修复，
但无法在 Linux 沙箱实机点按，需真机确认。

## 1.3.6 — 第三方静态审查复核（双向信任链 + 凭据）

两个独立 AI 对源码做了静态审查，逐条回源码核实后修掉以下确定成立的问题。
与上一版一样，每条都写触发条件和后果；不成立或属于设计权衡的见文末说明。

### 发现与配对：一条完整的令牌泄露链

- **`/api/verify` 是广播签名预言机（严重）**：它无鉴权，对任意 nonce 返回
  `HMAC(token, nonce)[:32]`；而广播签名恰好是 `HMAC(token, host|port|ts)[:32]`。
  两者共用消息空间、无域分隔，攻击者把 nonce 填成 `"host|port|ts"` 就能换出
  一条能过弱机验签的广播，全程不必持有令牌。修复：两类签名各加固定域前缀
  `dsh-beacon-v2|` / `dsh-verify-v2|`（`discovery.go` 的 `sigDomain*` 与弱机
  `lib/discovery.js` 一一对应），签出来的值无法互相冒充。
- **404 降级自动置 verified（严重）**：`verifyPeer` 收到 404 时，只要广播签名
  通过就把地址标成已验证。但广播签名不含来源地址，可抓包重放、伪造源 IP 打到
  攻击者自己的假服务上；它对 `/api/verify` 回 404 即骗到 verified，随后 `pick()`
  把 Bearer 令牌发过去。修复：挑战应答是唯一的地址绑定手段，缺端点一律不验证，
  移除该降级（旧版强机需升级）。
- **单机兜底无视 verified（严重）**：`resolvePeer` 在"网段里只有一台"时无条件
  取 `list[0]`，`pairedAddr` 兜底也不看 verified；伪造的扫描记录（`/api/pair/info`
  无鉴权，回个 `app:"dsh-remote"` 即可）就能凑成"唯一那台"。修复：有令牌时两个
  兜底都要求 `verified`。
- **配对失败锁定不区分来源**：单一全局计数下，任意来源连发 5 个错码就让所有人
  60 秒内配不上，而配对码有效期只有 5 分钟，正好卡在窗口里。改为按来源 IP 分别计数。

### 审批与凭据

- **弹窗不显示环境变量**：Env 会被写进 run.bat 并注入进程，却能改变 PATH /
  COMSPEC 决定真正执行哪个程序，用户点"允许"时对此一无所知。修复：弹窗增加只读
  环境变量展示，敏感键（password/secret/token/key）值显示为 `***`。
- **信任勾选默认开启**：改为默认不勾选，需用户显式勾选才开免问窗口。
- **`/api/settings` GET 返回明文令牌**：改用脱敏快照（Token 置空），令牌只通过
  一次性配对接口给出。
- **配置损坏备份含明文令牌且无人清理**：`.bad-*` 备份写原始字节（含 token），
  改为写脱敏内容，并清理 7 天前的旧备份。
- **keystore.properties 属性注入**：signing.json 里的密码等字段未转义直拼，换行可
  注入额外属性行。新增 `escapePropsValue`，四个字段全部转义。
- **裸 `..` 路径穿越**：`cd .. & cd .. & cd ..` 不含 `..\` 片段，原 dotDotRe 不命中。
  新增 `bareDotDotRe` 识别独立 token 的 `..`。
- **工作区根目录运行期不校验**：配置是明文文件，改成任意路径（如 `C:\`）会让隔离
  归零。新增 `validWorkspaceRoot`，拒绝非绝对、盘符根、与数据目录双向嵌套的值。
- **zip 条目的设备名 / ADS 注入**：条目名 `CON`、`a.txt:evil` 可写到设备或 NTFS
  数据流，`files` 列表里看不到。新增 `badZipEntry` 逐段拦截。
- **任务 ID 直接拼文件路径**：`Get(id)` 的 map 查找事实上挡住了穿越，但 `/log` 分支
  把 id 拼进路径，属于脆弱的间接依赖。新增 `validJobID` 在入口显式校验。
- **下载产物无体积上限**：弱机 `download` 只有 120 秒 idle 超时，没有累计字节上限。
  加 8GB 上限，超限即中止并删除半成品。
- **临时 zip 权限**：同步包落到 `%TEMP%` 用默认 ACL，写完后 chmod 0600。
- **cwd 供应链风险**：`dshTools.js` 从 `process.cwd()` 逐级向上找同名包并 import 执行，
  在不受信任的仓库里启动就会执行仓库自带的包。改为仅当 cwd 路径含 dsh 标记时才爬升。
- **unlink 未 await**：同步临时 zip 的清理是 fire-and-forget，失败会永久残留，改为 await。
- **sanitize 映射冲突弱机不校验**：服务端把归一化后的工程名放在响应里，弱机原先不核对，
  可能"以为同步新工程、实际换掉旧工程"。加一致性告警。
- **状态采集推迟弹窗**：`getStats` 持锁跑 4 个 PowerShell（最长一分钟），而弹窗前同步
  调用它。改为缓存新鲜直接返回、过期时锁外采集，其他调用方用旧值顶住。
- **文件权限**：run.bat、日志由 0644 改为 0600。
- **危险命令黑名单补充**：加入 certutil / rundll32 / wmic / regsvr32 / mshta。

### 判定为不成立 / 设计权衡、未改动的条目

- "registered.push 无条件"（工具注册假象）——不成立：push 位于 try 内、`register()`
  之后，register 抛错时不会执行，与注释一致。
- "静态地址永远 verified=false"——不成立：是否转为 verified 取决于配对后是否收到广播
  或扫段命中，属运行时流程，非代码事实。
- "危险命令命中只撤销信任不直接拒绝"——代码注释明确设计为"只影响是否免问，最终由人
  在弹窗决定"，属于策略而非 bug；本轮仅补充黑名单覆盖。
- "信任窗口在任务写工作区后不撤销"——信任窗口绑定的三要素含命令原文，script 任务与
  build 命令指纹不同，不会命中同一条目；构建任务本身必然写 output，若一写就撤销则
  窗口形同虚设。属于设计权衡，未改。
- "globToRegexp 按字节写正则致中文路径失配"——不成立：逐字节保留原始 UTF-8 序列，
  Go regexp 按 UTF-8 编译，中文可正常匹配。
- 各类"攻击者可窃取令牌 / 写满磁盘"等表述属于攻击链推演，本轮按可确认的代码事实修到
  对应的那一层为止。

### 验证

- 强机断言从 65 项扩到 103 项（新增域分隔、validJobID、clientIP、badZipEntry、
  属性转义、裸 `..`、工作区校验等），`strong-side/verify/run.sh` 全绿。
- Windows 交叉编译 `GOOS=windows GOARCH=amd64 go build`、交叉 `go vet` 均通过。
- 插件 9 个 JS 文件 `node --check` 全过；真实 Cordis 风格 apply/dispose 集成测试确认
  apply 无返回值、10 个工具注册、effect 登记、返回值无 undefined（lossless）。

## 1.3.2 — 强机侧静态检查

上一轮的自查只覆盖了插件（JS）。这一轮把强机程序（Go）逐文件过了一遍，
并加了一个会从源码原文抽取函数来跑断言的回归脚本（`strong-side/verify/`），
避免"测试副本和实际代码不是同一份"。

### 安全边界

- **工作区里放个 junction 就能读全盘**：`withinRoot` 只做字符串前缀比较。
  在工作区里 `mklink /J link C:\` 之后，`/api/jobs/<id>/file?path=link/Windows/...`
  能读到任意文件；`C:\WINDOWS~1` 这类 8.3 短名也能绕过前缀比较。
  现在先比字符串，再比 `EvalSymlinks` 之后的真实路径（含不存在路径的最长前缀解析），
  两者都通过才算在范围内。产物收集的热循环改用纯字符串版本 `withinRootFast`。
- **远程请求可以自己把权限提到 full**：`Submit` 原来直接用请求里的 `permission`，
  配置里的档位只是个默认值。于是任何拿到令牌的人都能跳过强机上的设置。
  现在配置是"本机允许的最高档"，请求超过它直接 400 并说明去哪里改。
- **`/api/settings` 可以远程放宽权限**：令牌泄漏后第一件事就是把档位调到 full。
  现在远程只能收紧，放宽必须由人在强机上用托盘菜单操作。
- **信任窗口只绑目录不绑命令**：用户为 `gradlew assembleDebug` 打开的 120 分钟窗口，
  等于允许弱机在同一目录里跑任意命令。现在条目里带命令指纹，改一个字就重新弹窗。
  危险命令清单也补了 `Remove-Item -Recurse`、`mklink`、`diskpart`、`cacls` 等。
- **zip 条目带 `..`**：路径前缀判断能拦住绝大多数穿越，但条目名里的 `..` 会让
  解出来的位置和 zip 里写的对不上。现在显式拒绝。

### 会让任务永久卡住

- **任务没有整体超时**：`cmd.Wait()` 在没有超时的情况下可能永远不返回——等输入的子进程、
  死锁的构建、自己 fork 出去还占着句柄的脚本都会这样。`running` 计数不归还，
  之后所有任务都被判"队列已满"，弱机只能无限轮询。
  新增 `jobTimeoutMin`（托盘菜单「单任务超时」，默认 6 小时，可设为不限制，上限 24 小时），
  超时后 `taskkill /T /F` 并写明原因。
- **待确认任务没有上限**：弱机可以连发几十个，强机屏幕上叠满弹窗，用户没法操作。
  现在上限 6 个，超出直接拒绝并说明。
- **多个弹窗互相叠**：两个任务同时到会各起一个窗口，用户在下面那个点"允许"时
  上面那个还挡着。现在弹窗串行化，同一时刻只有一个。
- **审批有两个各自独立的计时器**：弹窗自己的倒计时和 `awaitApproval` 的
  `time.After` 同时到点，谁先谁后不确定，会出现"任务已作废但窗口还开着"。
  外层的计时现在比弹窗多留 15 秒，只兜住"UI 线程忙到窗口没弹出来"。
- **`-headless` 下所有任务都被判"用户拒绝"**：没有界面就没人能点确认，
  但错误信息写的是"用户在强机上拒绝了这个任务"，完全误导。现在明确告诉用户
  需要托盘模式，并且状态里带解释。
- **UDP 广播永久沉默**：开机早于 Wi-Fi 就绪时 `openBeaconConns` 返回空，
  函数直接 return，之后插上网线也不会自己恢复。现在每隔 3 秒检查连接是否还活着，
  端口改了或每 60 秒复核网卡清单时重建。

### 磁盘与凭据

- **明文签名密码留在工程根目录**：`keystore.properties` 写完就不管了，
  这台机器的磁盘上会长期躺着一个含 storePassword 的文件。现在任务结束就删掉；
  工程原本就有这个文件的，先备份再还原。
- **`.dsh-provision` 里的 .ps1 越积越多**：每次 provision 生成一个，被拒绝执行或
  中途退出的都没人删。现在任务结束删本次的，另外每次生成前清掉 6 小时前的。
- **产物复制失败留下半截文件**：`copyFile` 出错时不删 dst，弱机可能拉到一个
  被截断的 exe。现在失败即删除，并计入失败数触发告警。
- **配置文件读不出来时被默认值覆盖**：磁盘上明明有 config.json（被占用/权限问题），
  读失败后按默认值重建，用户的令牌被换掉，弱机那边全部 401。
  现在读失败不写回；解析失败先备份成 `config.json.bad-<时间戳>` 再重建。
- **`job.json` 落盘顺序倒挂**：两个协程交错成"进度 marshal(旧) → 收尾 marshal(新)
  → 收尾写盘(新) → 进度写盘(旧)"，磁盘上退回 running。现在序列化和落盘都在锁内。
- **日志文件无限增长**：常驻几个月的程序，只要有一个错误反复刷就能把系统盘写满。
  启动时超过 4MB 轮转成 `.log.1` 只护住了"上次运行"，这次运行里刷屏照样涨——
  现在运行途中也按累计写入量轮转，超过 4MB 就把当前文件挪走、重新开一份。

### 子 Agent 双侧审查（Go 10 条 + JS 8 条）

**强机侧：**

- **审批弹窗从未真正生效（严重）**：walk 的 `Synchronize` 是"排进队列就返回"
  （已对照 walk 源码核实），`showApproval` 在窗口弹出来之前就带着初始值
  `rejected` 返回了——所有任务都会被秒拒，用户点什么都没用。现在用 done
  通道阻塞到 UI 线程真正跑完弹窗（用户作答或倒计时作废）。
- **同工程防并发可被大小写绕过**：`C:\WS\Proj` 和 `c:\ws\proj` 被当成两个
  目录，两个任务并发跑进同一工程互相覆盖产物。新增 `sameDir`（Clean +
  大小写不敏感）统一给防并发判断用。
- **同步换掉工程内容后信任窗口还在**：用户批准的是当时那批文件里的构建
  脚本；弱机随后用 `/api/sync` 换掉整个工程再重放同一命令，就跳过了人工
  确认。现在 sync 成功落地即 `TrustRevoke`，下次编译重新弹窗。
- **信任窗口对带环境变量的任务不命中**：信任指纹只看命令文本，PATH 里
  插个同步进工作区的目录就能换掉真正执行的程序。带 Env 的任务一律弹窗。
- **job.json 和接口里躺着明文密码**：签名密码走环境变量注入，但持久化把
  Env 原样写进 `job.json`、`/api/jobs` 也原样读回。现在落盘时剥离 Env，
  接口返回对 password/secret/token 类键脱敏（值仍正常注入任务进程）。
- **任务记录目录永不回收**：run.log 可达几百 MB，常驻几个月能吃掉几十 GB。
  现在终态超过 7 天的任务目录自动删除（工作区里的工程和产物不动）。
- **工具探测与系统采集没有超时**：`flutter --version` 挂住时整个状态通道
  （/api/status、托盘、新任务准备）全部跟着挂死。探测/采集统一 15 秒超时。
- **重启回收可能误杀用户的 cmd**：只验镜像名挡不住 PID 复用。现在还要求
  进程命令行里带着本任务的 `run.cmd` 路径才动手。
- **拒绝带换行的命令**：换行被指纹折成空格，"看起来是同一条命令、实际执行
  两行"。这类命令直接不收，多行意图请拆成多次提交。
- **rejected/expired 补结束时间**：弱机以 FinishedAt 判终态，缺了会永远轮询。
- **新增 `/api/verify` 挑战应答端点**（配合插件侧的发现验证，见下）。

**插件侧：**

- **广播重放与伪造源地址**：签名只覆盖 host|port|ts，抓一条合法广播、伪造
  源 IP 重放就能让弱机把令牌发到攻击者机器。四层修复：缺签名的广播直接拒；
  时间戳超过 15 分钟拒收；每条发现记录（广播/扫描/静态）都向强机
  `/api/verify` 发起挑战应答（令牌不出双方机器）；已配对时 pick() 只把
  令牌发给挑战通过的地址。旧版强机没有该端点时回退到"必须广播签名通过"。
- **已验证记录可被未验证发现降级/改端口**：伪造数据顶着继承来的 verified
  整体覆盖 host/port，后续请求连着令牌打到攻击者端口。现在未验证的发现
  遇到已验证记录只刷新活跃时间，关键字段一律不动。
- **重 apply 后验签永久失效**：`getToken` 闭包捕获的是第一轮的 state，
  重新加载后改的是新 state 的令牌。现在每次重绑。
- **上传超时按体积估算**：8GB 工程在慢链路上固定 1 小时会被掐断。按
  5 秒/MB 估算并给 10 分钟基础开销。
- **Compress-Archive 回退丢隐藏文件**：`.env`、`.npmrc` 这类文件不会被打进
  包，且没有任何提示。现在 warning 里写明。

### 其它修正

- **`.bat` 工具探测永远拿不到版本**：`npm`/`gradle`/`flutter` 在 Windows 上都是
  `.bat` 包装，`CreateProcess` 不能直接执行，报"%1 不是有效的 Win32 应用程序"。
  现在套一层 `cmd /d /c`。
- **任务 ID 可能碰撞**：Windows 的 `time.Now()` 精度只有 1-15ms，同一 tick 内提交的
  两个同名任务会拿到同一个 ID，互相覆盖 run.bat 和日志。ID 里加随机后缀。
- **失败路径整读日志**：`finish` 里为了抓错误行会读整个 run.log，几百 MB 时
  直接把 GUI 进程 OOM 掉（用户只看到程序消失）。改成 `readTail`。
- **产物部分失败仍报完成**：只要有文件复制成功就判定有产物，上一版完整的产物已被删。
  现在返回失败数，失败时保留上一版并写告警。
- **队列满时没有结束时间**：弱机看到"失败但永远没有 finishedAt"，会一直轮询。
- **`text(undefined)` / 通知里的半个 emoji**：（插件侧）已在 1.3.1 修，这里一并记录。
- **同名 keystore 被静默覆盖后删掉**（插件侧）：用户自己往 `.dsh-signing/` 存过一个
  和本次 keystore 同名的文件时，`copyFile` 直接覆盖、清理时再删掉，原文件不可恢复。
  现在覆盖前先备份内容，清理（或失败回滚）时原样还原；`signing.json` 原有的备份
  机制统一进同一个数组。
- **改插件配置不生效**（插件侧）：Discovery 是进程级单例，端口和静态地址只在第一次
  创建时读配置，用户改完配置重载插件看到的还是旧配置。现在配置不一致时停掉旧实例
  重建，重载即生效。
- **静态地址粘贴完整 URL 连不上**（插件侧）：从浏览器地址栏复制的
  `http://192.168.1.5:45717` 会被整串当主机名。现在剥掉协议头和结尾斜杠。
- **下载超时改成按"多久没收到数据"算**：原来固定 30 分钟总时长，大文件传到一半
  被掐断；对端掉电时又要等满 30 分钟。现在 120 秒没有新数据就失败，并说明原因。

### 1.3.5 · 修复工具返回值 undefined（lossless JSON）

- **`remote_link(action="list")` 报 "tool returned invalid output: value is not lossless JSON"**：
  返回值里 `beaconRejected: rejectionNote() || undefined` 在无被拒广播时留下 undefined 字段，
  宿主在 render 之前做无损 JSON 校验，遇到 undefined 直接整条拒绝（工具其实执行成功了）。
  同样的写法散落在 7 处（status/list 的 beaconRejected、sync 的 warning、build 的
  excludedNote/signHint、provision 的 unknownComponents、fetch 的 unsafeSkipped）。
  两道修复：① 注册前统一包一层 execute，返回前递归 stripUndefined（覆盖所有工具所有路径，
  含以后新增的字段）；② 7 处 `|| undefined` 改成条件展开，无值就不放这个键。
- **测试补上 lossless 校验**：此前 15 条调用路径只测"不抛错"，没模拟宿主的 undefined 校验，
  才让这个 bug 漏到实测。现在深度扫描返回值树，确认 15 条路径零 undefined。

### 1.3.4 · 修复 Invalid effect（apply 返回值）

- **插件被 Cordis 判加载失败，但 10 个工具其实都注册成功了**：`apply` 把注册到的工具数组
  作为返回值透传出去。Cordis 把插件 apply 的返回值当成 effect（清理钩子）处理——数组会被
  逐个当成 disposer 函数收集，工具对象是对象不是函数，于是抛 `TypeError: Invalid effect`。
  现象是宿主报插件加载失败，用户以为工具没装。已改为 apply 不返回任何值（清理早已由
  `ctx.effect` 登记）。这是 v1.1.2 以来一直藏着的问题：前面几版在更早步骤就挂了
  （schema / effect / defineTool），修到这一步它才暴露。
- **新增真实 Cordis 加载验证**：此前测试用的是 mock ctx（`effect(){}` 空实现），
  apply 的返回值根本没被校验，才让这个 bug 一路漏到线上。现在用真实的
  `Context + ctx.plugin()` 跑 apply/dispose，确认返回值被正确当作 nullable effect 处理。

### 1.3.3 · 插件注册排查

- **热重载后 10 个工具全被拒**：`dshTools.js` 里按包路径缓存的 `defineTool` 排在宿主直接提供的
  `ctx.tools.defineTool` 之前，重载后新 ctx 给的函数永远用不上。旧函数打的内部标记和新注册表
  对不上时，宿主会用 `unsupported JSON schema` 一次拒掉全部工具——现象正是 "profile 已注册、
  工具一个都没有"。现在宿主给的 defineTool 优先且不缓存，每次注册前显式清空包路径缓存。
- **新增注册状态快照** `$DSH_HOME/remote-offload-status.json`：`module-loaded` /
  `pending-suspected` / `apply-started` / `registered` / `registered-with-errors` / `failed`
  六个阶段一目了然，附工具数、错误清单和时间；排查 "profile 已注册但工具没出现" 不再需要
  在追加日志里翻行。

### 1.3.2 · 安装程序

强机侧从"只能拷绿色单文件"升级为可安装：

- **安装器路径校验修了两处**：① `pathWithin` 的斜杠归一化顺序错了——先做 `\`→`/` 再 `filepath.Clean`，Windows 上 `Clean` 会把 `/` 又写回 `\`，导致真正的嵌套（工作区套住程序/数据目录）检测不到，安全边界形同虚设；改成先 Clean 再归一化。② 三个路径填成同一个时，原来一次甩四条几乎一样的"不能在工作区/安装目录/数据目录里"提示，用户看不出错在哪；现在识别为"三个路径填成了同一个文件夹"，直接给出 `<盘符>\dsh-remote\{程序,数据,工作}` 的推荐填法。
- **安装器自动纠正重叠路径**：点「一键排列」仍可能因为旧习惯把三个框填成同一个目录而卡在"无法安装"。现在安装前检测到三者相同或互相嵌套，直接自动拆成 `<base>\{程序,数据,工作}` 三个平级子目录、写回输入框并继续安装——不再要求用户理解安全边界、自己动手改。本来就合法的路径一字不动。

- **新增安装器 `dsh-remote-setup.exe`**（主程序 go:embed 内嵌其中，同一个文件既是安装器也是卸载器）：
  - 安装位置可选**盘符 + 文件夹**（盘符下拉 + 浏览对话框），显示目标磁盘剩余空间；装 Program Files 时给出需要管理员权限的明确提示
  - **数据目录**（配置 / 访问令牌 / 任务记录 / 日志）与**工作区根目录**都可自定义到任意盘符
  - **扫描已有安装**：查卸载注册表 + 各盘常见路径；扫到即进入升级模式——保留 config.json（弱机不用重新配对），只同步工作区路径变更
  - 可选开始菜单 / 桌面快捷方式、开机自启（HKCU Run 键）、装完自动启动
  - 写 HKCU 卸载注册表项，「设置 → 应用」可见；卸载前确认，可选保留数据目录，工作区里的工程永远不删
- **主程序支持数据目录重定向**：依次尝试环境变量 `DSH_REMOTE_DATA` → exe 旁的 `data-dir.txt`（安装器写入）→ 默认 `%LOCALAPPDATA%`。两个条件都要求目录真实存在，盘被拔掉时静默回退默认位置而不是起不来；日志也跟着数据目录走
- **安装前路径校验**：程序/数据目录不允许落进工作区（远端任务在工作区内能写任意文件，会危及程序和令牌），工作区不允许落进程序/数据目录（卸载会连工程一起删）；根目录、相对路径、剩余空间不足（64MB）都在动手前一次挑明

## 1.3.1 — 发布前自查

1.3.0 交付后把新写的四个文件逐行过了一遍，又修了一批。

### 会导致行为错误

- **点了名却连到别的机器**：`resolvePeer` 在 `host` 指定的机器找不到时会回退到"网段里唯一那台"或上次的配对地址，`remote_status` 随后又用 `after[0]` 顶替。结果是用户查 A 的状态却看到 B 的，多机同网段时工程还可能被传到没指定的那台。现在显式指定 `host` 时不做任何回退，直接回"没找到名叫 X 的强机，此刻有 A、B"。
- **重新加载后误报"工具没注册"**：`registrationErrors` 是模块级数组。Cordis 在依赖恢复后会重新 apply，上一轮的错误记录没清空，新一轮即使全部成功也会被报成 10 个未注册。现在每次注册前清空。
- **`DSH_HOME` 被忽略**：诊断日志和状态文件都写死 `~/.dsh`。用户改了 dsh 数据目录后，日志落在没人看的地方（按文档路径去找只会看到"文件不存在"），配对信息也读不到。现在统一走 `dshHome()`，并对旧路径做一次迁移读取。
- **配对信息可能被写成半截**：`savePersisted` 直接 `writeFileSync`，进程在写入瞬间被杀就留下坏 JSON，下次启动解析失败等于丢了令牌。改临时文件 + 改名。
- **`$DSH_HOME/node_modules` 永远扫不到**：`candidateDirs` 在 `profiles` 目录不存在时 `continue`，把同级的 `node_modules` 一起跳过了。
- **`text(undefined)` 生成非法渲染值**：`JSON.stringify(undefined)` 返回 `undefined` 而不是字符串，塞进 `{ type: 'text', text }` 会被宿主拒绝。
- **产物目录可能是 Windows 设备名**：任务名是 `CON` / `NUL` / `COM1` 时建目录会失败或落到设备上。`sanitize` 补上与强机侧一致的保留名规则，并去掉结尾的点和空格。

### 健壮性

- **诊断代码自己可能抛错**：`ctx.tools` / `ctx.effect` 的探测原来在 try 之外。Cordis 的反射代理在读未注入的服务时会抛，等于诊断把插件搞挂。现在每处单独兜住。
- **UDP socket 可能漏关**：先 `start()` 再注册 `ctx.effect`，两步之间出错就没人负责关闭。改成先登记清理、再启动。
- **日志截断会切出乱码**：按字节切 256KB 时可能落在多字节字符中间。改成按换行切。
- **日志写不进去时毫无提示**：现在会打一次 stderr。
- **`apply` 之前断了就完全没痕迹**：新增 `lib/entry.js`，比 `lib/plugin.js` 更早求值，能区分"模块求值失败"和"模块没被加载"。PENDING 探针从 20 秒放宽到 40 秒。
- **IPv6 地址拼 URL 是错的**：`http://fe80::1:45717` 会被解析成主机 `fe80`、端口 `::1:45717`，报错完全看不出原因。加方括号。
- **通知里的 emoji 会让 Toast 不显示**：`clean` 按 UTF-16 截断会把代理对切成半个，PowerShell 解析 XML 时抛错。改按码点截断。
- **同步临时包可能撞名**：`dsh-sync-<时间戳>.zip` 在同一毫秒并行同步两个工程时互相覆盖。加 pid 与随机后缀。
- **`Compress-Archive` 没有超时**：大工程卡住时调用方会永远等下去。加 30 分钟上限。

## 1.3.0 — 修掉"注册成功"的假象

1.2.0 修完 schema 后仍然一个工具都不出现，这一轮把排查方向从"schema 写错了"
换成了"注册这一步到底有没有真的发生"，找到了更靠前的病因。

### 根因：`defineTool` 定位失败被静默降级

`@deepseek-ai/dsh-tools` 由宿主提供。Node 解析这个包时，是从**模块的真实路径**
往上找 `node_modules`。插件放在 `D:\tools\dsh-plugin\`、再用目录联接挂进 profile 时，
真实路径在 E 盘，往上全是空目录，解析必然失败。

旧代码在这里写了 `catch { defineToolFn = (d) => d }` —— 把裸对象直接交给
`ctx.tools.register`。宿主拿到的不是 `defineTool` 编译过的定义，既不报错也不登记。
更糟的是 `register` 那一步当时是无条件 `registered.push(t)`，于是日志写着
"已注册 10 个工具"，模型侧一个都看不到。**这条降级把真正的错误整个藏了起来。**

### 修复

- **多根定位**（新增 `lib/dshTools.js`）：按 宿主 `ctx` → 常规 `import` →
  从 dsh 入口/可执行文件/`$DSH_HOME/profiles/*` 用 `createRequire` 解析 →
  手工扫描（含 pnpm `.pnpm` 布局与 Electron `resources/app.asar.unpacked`）逐级回退。
  全部失败时把试过的路径列进错误信息。
- **不再假装成功**：只有 `ctx.tools.register()` 正常返回才计入"已注册"。
- **`ctx.tools.register` 不可用直接抛错**，不再静默跳过（旧写法会得到"注册了 10 个"的假结论）。
- **10 个全失败 = 插件加载失败**，让 dsh 把它标成 FAILED，而不是安静地少 10 个工具。
- **工具定义阶段失败与依赖缺失区分开**：前者逐条隔离，后者整体失败。

### 可观测性

- 新增 `lib/boot.js`：诊断写 `%USERPROFILE%\.dsh\remote-offload-boot.log`，
  文件超过 256 KB 自动只留后半段。三处打点分别对应三个断点：
  `index.js 模块已加载` → `apply 开始` → `工具 xxx 注册成功`。
- `index.js` 增加 PENDING 探针：模块加载 20 秒后 `apply` 仍未执行就写一行警告，
  这是"插件像没装一样"最常见的原因，之前完全没有痕迹。
- `apply` 里的 `ctx` 探测包了 try/catch —— 诊断代码不能反过来把插件搞挂。

### 文档

- 插件 README 与主 README 的排查章节重写：按日志最后一行的内容查表定位，
  不再写"会自动降级、通常仍然可用"这种误导性描述。

## 1.2.0 — 适配 DSH 0.2.2-rc.3 的严格 schema 校验

**症状**：插件在 profile 里注册成功、目录联接也在，但 10 个 `remote_*` 工具一个都没出现。

**根因**：DSH 0.2.2-rc.3 把工具参数 DSL 的校验从"宽松"改成了"硬校验"，官方 README 原话是
`Every explicit DSL object declares additionalProperties: true | false`。旧写法有两处违规：

| 旧写法 | 现状 | 后果 |
|---|---|---|
| `objectOutput.schema = { type: 'object' }` | 显式 object 未声明 `additionalProperties` | 每个工具在 `defineTool()` 阶段就抛 `JsonSchemaError` |
| 参数里写 `required: false` | DSL 只接受 `required: true` 或缺省 | 同上 |
| `type: 'array'` 没有 `items` | 合法但类型推断退化成 `JsonValue[]` | 补上 `items: { type: 'string' }` 让模型知道元素类型 |

因为 `registerTools` 是顺序 `await`，**第一个工具抛错就中断后面全部** —— 这就是"一个都没注册上"的原因。

### 修复

- 删掉 29 处 `required: false`（`lib/tools.js`），可选参数只写 `type` + `description`。
- `objectOutput.schema` 改成 `{ type: 'object', additionalProperties: true }`。
- 两个数组参数补 `items: { type: 'string' }`。
- **注册逐个隔离**：`pushTool()` 与 `ctx.tools.register()` 各自 try/catch，坏掉的工具单独记录，其余照常可用；失败原因打到 stderr，并通过 `remote_status` 的返回值带出来。
- 插件版本 1.2.0，强机 exe 同步 1.2.0。

### 验证

用一份按 0.2.2-rc.3 规则写的严格校验器（`required` 只认 `true`、显式 object 必须写 `additionalProperties`、拒绝未知键）跑全部 10 个工具定义：**10/10 通过**；反向用例（旧写法）全部被拦住，说明校验器不是"永远通过"。另用 mock 让第 6 个工具在 `register()` 时抛错，其余 9 个仍然完成注册。

## 1.1.2 — 第二轮静态检查

第二轮把每个文件又逐行读了一遍，重点是"改了之后有没有引入新的边界问题"。
下面每条都写了触发条件和后果。

### 交付与使用方式

- **交付拆成两个文件**：`dsh-remote-v1.1.2.exe`（强机，双击即用）和 `dsh-remote-offload-plugin-v1.1.2.zip`（弱机插件，解压即一个目录）。不再需要在一个大包里找路径。
- **双击会弹黑色控制台窗口**：exe 之前是 console 子系统，双击后多一个黑框，误关黑框就等于退出程序、托盘消失。改用 `-H=windowsgui` 编译（`strong-side/build.md` 已同步参数）；同时给 `-token` / `-perf` / `-headless` 加了 `AttachConsole`，从 cmd 启动时仍能看到输出。（`main.go` 的 `attachParentConsole`）
- **插件包里自带文档**：`README.md`（工具与配置）、`GUIDE.md`（完整部署、安全边界、故障排查）、`QUICKSTART.md`（5 分钟上手），解压后不用再回头找别的文件。

### 会导致功能错误

- **Go 构建可能一次都没跑**：`if not exist build mkdir build && go build ...` 里的 `&&` 会被 cmd 当成 if 分支的一部分，`build/` 已存在时构建命令根本不执行，整条命令退出码还是 0 —— 表现为"编译成功但一个产物都没有"。改用 `&` 分隔。（`strong-side/src/build.go`）
- **主包在 cmd/ 下时 Go 构建直接失败**：原来固定 `go build -o build\ .`，根目录没有 `package main` 就报错。现在先看根目录有没有 `package main`，没有再看 `cmd/*/`，自动切成 `./cmd/...`。（`build.go`）
- **安装脚本里的中文全是乱码**：`.ps1` 写出时没有 BOM，Windows 自带 PowerShell 5.1 会按系统 ANSI 代码页解析，日志里的提示全成乱码。现在写 UTF-8 BOM。（`strong-side/src/provision.go`）
- **`workspace` 档把渲染拦死了**：命令里出现工作区之外的路径就拒绝，于是 `"C:\Program Files\Blender\blender.exe" -b scene.blend` 这种正常写法被拦；而且带空格的路径被正则切成 `C:\Program`，报错信息也看不懂。现在先看引号内的完整路径，并且允许引用工作区之外**已存在的文件**（调用装在外面的程序），仍然拦"指向外部目录"和"不存在的路径"。（`jobs.go` 的 `findEscapingPath`）
- **产物收集可能一个文件都收不到**：所有 glob 共用一个 12 万文件的扫描预算，而 map 遍历顺序随机 —— 全工程扫描先跑就把预算烧光，精确目录反而没扫到。现在每个起点各有一份预算，并按目录深度从深到浅扫。（`build.go` 的 `collectArtifacts`）
- **空压缩包会把工程同步没**：弱机打包流程出岔子产出空 zip 时，强机会用一个空目录替换掉上一次同步好的工程。现在解出 0 个文件直接拒绝。（`api.go` 的 `handleSync`）
- **重启后等待确认的任务永远 pending**：弹窗随进程消失，没人会再点它，弱机会一直轮询。现在启动时把它们标成 `expired`。（`jobs.go` 的 `loadAll`）
- **弱机侧项目识别与强机不一致**：纯 Dart 包被当成 Flutter、C++ 的 `.sln` 被当成 .NET，预演给出的结论和强机的判断对不上。两边现在用同一套优先级。（`lib/tools.js` 的 `detectLocal`）
- **`permission` 传错值静默生效**：设置接口收到不认识的值直接忽略，弱机以为切换成功了。现在返回 400。（`api.go` 的 `handleSettings`）

### 安全与稳定性

- **产物规则能读到工作区外面**：`artifacts` 里写 `../../**` 会把扫描起点指到工作区之外，匹配到的文件会被复制进 `output/` 再由弱机拉走 —— 等于一个读任意文件的接口（人工确认窗口里能看到规则，但 `workspace` 档本该自己挡住）。现在提交时校验 glob：不能有 `..` 段、不能是绝对路径，条数上限 64；收集时再校验一次起点在工作区内。（`jobs.go` 的 `badArtifactGlob`、`build.go` 的 `collectArtifacts`）
- **`job.json` 可能被写成半截**：进度协程和收尾流程会同时保存同一个任务，两次 `os.WriteFile` 互相截断，重启后这条任务记录读不出来。现在统一用"临时文件 + 改名"的原子写（Windows 上改名失败时退回直接覆盖）。（`config.go` 的 `writeFileAtomic`）
- **`trust.json` / `toolchain.json` / `config.json` 同样问题**：都改走原子写。
- **托盘菜单与设置接口竞争**：菜单回调和启动日志直接读全局 `cfg`，与 HTTP 写入并发时会读到撕裂的字符串。现在全部读快照。（`main.go`）
- **6 位配对码可预测**：原来用时间纳秒取模，同秒内生成的码能算出来。改用 `crypto/rand`，比较用 `subtle.ConstantTimeCompare`。（`api.go` 的 `newPairCode`）
- **环境变量能写坏执行脚本**：值里带 `^` 时行尾的 `^` 会吃掉后面的引号，`set "K=V"` 变成未闭合的引号。现在 `^` 也过滤掉（变量仍通过进程环境传递，只是不进批处理）。（`jobs.go` 的 `safeEnvEntry`）
- **上传大小只信了头部**：分块上传时 `hdr.Size` 可能为 0，8GB 上限形同虚设。现在按实际写入字节再判一次。（`api.go` 的 `handleSync`）
- **拉产物每次都弹通知**：全是已存在文件时也会弹"0 个新文件"。现在只有真的下载了新文件才提醒。（`lib/tools.js` 的 `remote_fetch`）

## 1.1.1 — 静态检查修复

这一版没有加新功能，只修 1.1.0 里查出来的问题。每条都标注了影响面。

### 会导致功能错误

- **睡眠超时解析取错字段**：`powercfg /q` 的输出里先出现「最小值 / 最大值 / 步长」三个 `0x` 值，原来取前两个，把 `0xffffffff` 当成了睡眠时间，长任务的红字警告永远不出现。改成优先匹配 `Current AC/DC Power Setting Index`，中文系统按「最后两个 0x 值」兜底。
- **中文工程名构建失败**：`run.bat` 原来是 UTF-8 + `chcp 65001` 放在同一文件，cmd 可能在切换代码页前就按 GBK 读了后面的行。改成 ASCII 的 `run.cmd` 先切代码页，再 `call` UTF-8 的 `run.bat`。
- **产物收集漏文件**：原来从工程根目录全量遍历，60000 个文件就放弃；Rust 的 `target/`、C++ 的 `build/` 很容易撞上限，导致"构建成功但没产物"。改成只遍历每个 glob 的固定前缀目录，上限提到 12 万。
- **`.sln` 误判成 .NET**：C++ 解决方案（`.sln` + `.vcxproj`）会被当成 dotnet 工程去 `dotnet publish`。现在要求同时存在 `.csproj` 才算 .NET，否则按 `.vcxproj` / CMake 判 C++。
- **纯 Dart 包误判成 Flutter**：只有 `pubspec.yaml`、没有 `android/` 的包会被拿去 `flutter build apk`。现在要求 `android/` 存在。
- **刚装完环境仍提示缺工具**：winget 只改注册表 PATH，运行中的进程看不到。每次探测前从注册表合并一次 PATH。
- **VS Build Tools 装了等于没装**：winget 默认只装最小集合，拿不到 `cl.exe`/`link.exe`。现在显式加 `Microsoft.VisualStudio.Workload.VCTools` 工作负载。
- **只装 Android SDK 时脚本直接退出**：安装脚本无条件要求 winget，即使只想装 SDK。现在只在有 winget 组件时才检查。
- **Flutter 的 `local.properties` 写错位置**：Flutter 的 Gradle 根在 `android/`，原来只写工程根目录。现在两处都写。
- **JAVA_HOME 指到 javapath 转发器**：反推出来的目录里没有 `javac`，Gradle 会报 "No Java compiler available"。现在要求目录里真有 `javac` 才采用。
- **MSVC 检测不到**：`cl.exe` 只在 Developer Command Prompt 的 PATH 里，普通双击运行看不到，C++/Rust 被误判成"不能编"。现在用 `vswhere` 探测已安装的 VC 工具链，并补一条工具记录。
- **构建产物被清空**：原来先删 `output/` 再收集，产物规则没命中时目录就空了。现在先把旧产物改名挪开，没收到新产物就恢复。
- **同步可能用坏包覆盖好工程**：原来先删目标目录再解压，一个损坏的 zip 就能让工程变空；解压时写盘失败也会照常换名。现在先解到同级临时目录，全部成功才换名，写失败就保留原目录。
- **大工程上传 OOM**：8GB 的 zip 会被整个读进内存。改用 `fs.openAsBlob` 流式上传，老 Node 才退回读内存。
- **产物下载可能留下残文件**：改成先写 `.part` 再改名，中断不会留下"大小看起来正常"的半截文件。
- **产物复制静默截断**：`copyFile` 读失败原来当成读完，留下被截断的 exe。现在读失败直接报错。
- **重复通知**：每轮 `remote_job` 轮询都会弹一次完成通知。现在同一任务的同一终态只提醒一次。
- **换过主机名就找不到强机**：配对时记的名字对不上时，现在会退回上次连上的地址；网段里只有一台时直接用它。
- **配对错误提示不明确**：令牌失效（强机重装过）现在直接提示重新配对；配对接口返回非 JSON 时给出可读原因。

### 安全与稳定性

- **PowerShell Toast 命令注入**：通知脚本用了双引号 here-string，任务名里的 `$(...)` 会被执行。改成单引号 here-string，并过滤控制字符。
- **Job 数据竞争**：HTTP 处理器原来直接序列化正在被进度协程修改的任务结构体。现在所有写入持锁，`Get`/`List` 返回深拷贝，写盘也在锁内取快照。
- **取消后仍执行**：任务在弹窗还开着时被取消，用户随后点"允许"仍会启动。现在批准时会复查状态；启动瞬间被取消也会补一刀结束进程。
- **已结束的任务被改成 canceled**：取消一个 `done`/`failed` 的任务现在会返回错误，而不是篡改状态。
- **配置读写竞争**：`permission` / `approvalTimeoutSec` / `maxConcurrent` 的读写统一走读写锁。
- **中文工程名被截断成半个字**：`sanitizeSegment` 改成按字符截断；同时拒绝 `CON`/`NUL` 这类 Windows 保留名，去掉结尾的点和空格。
- **`withinRoot` 与路径校验**：保持正反斜杠统一比较；客户端拉产物时的目录包含判断补上分隔符，避免 `renders/job` 误放行 `renders/job-evil`。
- **未签名 exe 的令牌可预测**：`crypto/rand` 失败时不再回退到固定字符串，直接拒绝启动。
- **请求体无上限**：JSON 接口加了 64KB–4MB 的读取上限，HTTP 服务加 `IdleTimeout` 和头部大小限制。
- **构建规划可探测任意目录**：`/api/build/plan` 现在只接受工作区内的目录。
- **签名材料残留**：`signing.json` 里有明文密码，生成 `keystore.properties` 后立即删除；keystore 路径越界直接忽略。
- **UDP 广播只走默认网卡**：笔记本同时插网线、连 WiFi 时，另一个网段收不到。现在按每个网卡的广播地址分别发送。
- **插件 socket 钉住进程**：UDP socket 加 `unref()`，dsh 退出时不会被它拖住。

## 1.1.0 — 编译与打包

- 新增 `remote_toolchain`、`remote_build`、`remote_provision`。
- 支持 Go / Rust / .NET / C++ / Node / Android / Flutter 七类工程。
- 编译类任务支持「信任窗口」：首次确认后 2 小时内同工程免问，出现危险命令立即撤销。
- 产物自动按 glob 归档，失败时从日志提取错误摘要。

## 1.0.0 — 首个版本

- 强机单文件 exe：托盘、UDP 广播、HTTP API、确认窗口、任务队列、进程树管理。
- 弱机 dsh 插件：发现、配对、同步、提交、查进度、拉产物、取消。
- Blender 工程贴图打包脚本。
