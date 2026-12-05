# dsh-plugin-remote-offload（弱机侧）

这是一个 DeepSeek Harness 插件，注册 10 个模型可调用工具，把重负载任务（渲染、编译、打包）交给局域网里的强机执行，每次提交都要人在强机上确认。

强机侧只需要一个 `dsh-remote.exe`（双击即用，不装任何运行时）。完整部署说明、安全边界、故障排查见同目录的 `GUIDE.md`，最短上手流程见 `QUICKSTART.md`。

## 注册的工具

| 工具 | 作用 |
|---|---|
| `remote_status` | 查强机在线 / 忙闲 / 显卡 / 睡眠设置 / 工具链摘要 |
| `remote_link` | 列出 / 扫描 / 配对 / 断开 / 遗忘 |
| `remote_toolchain` | 查强机装了哪些编译器，能编什么 |
| `remote_sync` | 打包工程并推到强机（自动排除 node_modules 等） |
| `remote_build` | 识别项目 → 同步 → 编译 → 收产物 |
| `remote_provision` | 在强机上装编译环境 |
| `remote_submit` | 提交任意命令（必须 `userApproved: true`） |
| `remote_job` | 查进度、日志、错误诊断 |
| `remote_fetch` | 增量拉回产物（渲染进 `renders/`，编译进 `builds/`） |
| `remote_cancel` | 按进程树取消 |

## 配置项

在 profile 的 `cordis.patch.yml` 里按 id 覆盖（patch 是整体替换 config，想保留的项要一起写）：

```yaml
- id: remote-offload
  config:
    udpPort: 45718        # 监听强机广播
    httpPort: 45717       # 强机 API 端口
    peers: []             # 手填地址，如 ["192.168.1.10:45717"]
    renderDir: renders    # 渲染产物落盘目录（相对工作区）
    buildDir: builds      # 编译产物落盘目录（相对工作区）
    workspace: ''         # 省略则用 dsh 进程的 cwd
```

## 状态文件

配对令牌和上次配对的主机存在 `%USERPROFILE%\.dsh\remote-offload.json`。
删掉这个文件等于「忘掉配对」。

## 插件激活了但工具没出现

先看 dsh 的日志里有没有这两行之一：

```
[remote-offload] 已注册 10 个工具
[remote-offload] 工具 xxx 注册失败：<原因>
```

- **一个都没有**：说明 `apply()` 阶段就抛错了（例如 `inject` 没匹配上，或宿主版本过旧）。
- **只有一部分**：现在会把失败的工具名和原因逐条列出来，剩下的一直可用；
  也可以在会话里让模型调 `remote_status`，返回里的 `registrationErrors` 就是这份清单。

1.2.0 起，参数 schema 已按 DSH 0.2.2-rc.3 的硬校验规则重写
（显式 `object` 必须声明 `additionalProperties`，可选参数不再写 `required: false`）。
如果你用的 dsh 比 0.2.2 更旧、反而报"不认识的 schema 键"，把日志发我，我按你的版本单独出一份。

## 装了但工具不出现

先打开 `%USERPROFILE%\.dsh\remote-offload-boot.log`。这是插件自己写的诊断日志，
看最后一行就能定位断点：

| 日志里看到 | 含义 | 下一步 |
|---|---|---|
| 文件不存在 | 模块没被加载 | 配置层没挂上。跑 `dsh --profile desktop --dump-config`，确认有 `# == dsh-plugin-remote-offload` 这一层 |
| 只有 `index.js 模块已加载` | `apply` 没执行 | 插件停在 PENDING：`inject` 的 `tools` 服务没就绪，或这一行被禁用 |
| 有 `apply 开始` + 10 行 `注册成功` | 工具已经进宿主了 | 重启 dsh；确认 dsh 版本 ≥ 0.2 |
| 有 `找不到 @deepseek-ai/dsh-tools` | 宿主依赖定位失败 | 见下一节 |
| 有 `ctx.tools.register 不可用` | 宿主没备好注册表 | 版本不匹配，把整段日志发出来 |

### 找不到 @deepseek-ai/dsh-tools

这个包由 dsh 宿主提供，插件不应自带副本。插件会依次尝试：宿主 `ctx` 上是否有、
常规 `import`、从 dsh 自身位置用 `createRequire` 解析、手工扫描
`$DSH_HOME/profiles/*/node_modules`（含 pnpm 的 `.pnpm` 布局）与 Electron 的
`resources/app.asar.unpacked`。

全都失败时日志里会列出试过的路径。按顺序处理：

1. 改用标准方式安装：`dsh plugin --profile desktop add <插件目录>`，
   让 pnpm 处理依赖链接，比手工目录联接可靠；
2. dsh 装在非默认位置时，设置环境变量 `DSH_HOME` 指向它的数据目录，重启 dsh；
3. 都不行的话，把日志里"已尝试的位置"整段发出来。
