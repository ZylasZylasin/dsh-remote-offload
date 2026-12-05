import fs from 'node:fs'
import os from 'node:os'
import path from 'node:path'
import { Discovery } from './discovery.js'
import { RemoteClient, requestPair } from './client.js'
import {
  packDirectory,
  dirSize,
  humanSize,
  stageSigningFiles,
  cleanupSigningFiles,
} from './sync.js'
import { notify } from './notify.js'
import { boot, bootError, dshHome } from './boot.js'
import { resolveDefineTool as locateDefineTool, resetDefineToolCache } from './dshTools.js'
import { execFileSync } from 'node:child_process'

// 跟随 DSH_HOME：状态文件里的令牌必须和 dsh 自己的数据目录在一起，
// 否则用户改了安装位置后会出现"配对了但下次启动又要重配"。
const STATE_FILE = path.join(dshHome(), 'remote-offload.json')

function loadPersisted() {
  const read = (p) => {
    let txt
    try {
      txt = fs.readFileSync(p, 'utf8')
    } catch {
      return null // 文件不存在是正常情况
    }
    try {
      return JSON.parse(txt)
    } catch (err) {
      // 文件在、内容坏了：如果静默返回 {}，用户会"莫名其妙变成未配对"，
      // 下一次配对还会直接把这个文件覆盖掉，彻底失去排查线索。
      const bak = `${p}.corrupt-${Date.now()}`
      try {
        fs.copyFileSync(p, bak)
      } catch {}
      bootError(
        `配对信息文件 ${p} 解析失败（${err && err.message ? err.message : err}），` +
          `已备份到 ${bak}，本次按未配对处理。`,
      )
      return null
    }
  }

  const cur = read(STATE_FILE)
  if (cur) return cur

  // 1.2.x 及更早版本固定写在 ~/.dsh 下。用户升级后不该被迫重新配对，
  // 所以新位置没文件时回老位置捞一次。
  const legacy = path.join(os.homedir(), '.dsh', 'remote-offload.json')
  if (path.resolve(legacy) !== path.resolve(STATE_FILE)) {
    const old = read(legacy)
    if (old) return old
  }
  return {}
}

// Windows 上 mode 0o600 是空操作：权限完全由目录继承的 ACL 决定。
// 这个文件里是明文访问令牌（拿到就能给强机派任意任务），所以显式收紧成
// "只有当前用户可读写"。icacls 不存在时不影响主流程。
function restrictToCurrentUser(p) {
  if (process.platform !== 'win32') return
  let user = ''
  try {
    user = os.userInfo().username
  } catch {
    user = process.env.USERNAME || ''
  }
  if (!user) return
  try {
    execFileSync('icacls', [p, '/inheritance:r', '/grant:r', `${user}:F`], {
      stdio: 'ignore',
      timeout: 5000,
      windowsHide: true,
    })
  } catch {
    // 收紧失败不该让配对失败：文件本身还是写成了
  }
}

let persistWarned = false

function savePersisted(obj) {
  const dir = path.dirname(STATE_FILE)
  const raw = JSON.stringify(obj, null, 2)
  const tmp = path.join(dir, `.remote-offload.json.tmp-${process.pid}`)
  try {
    fs.mkdirSync(dir, { recursive: true })
    // 先写临时文件再改名：直接覆盖时如果进程在这一刻被杀，文件会剩半截
    // JSON，下次启动解析失败，等于把配对信息弄丢了。
    // 这里存着访问令牌。mode 只在 POSIX 上有效，Windows 靠写完之后的 icacls。
    fs.writeFileSync(tmp, raw, { encoding: 'utf8', mode: 0o600 })
    try {
      fs.renameSync(tmp, STATE_FILE)
    } catch {
      // Windows 上目标被占用时改名会失败，退回直接覆盖
      fs.writeFileSync(STATE_FILE, raw, { encoding: 'utf8', mode: 0o600 })
    }
    fs.rmSync(tmp, { force: true })
    restrictToCurrentUser(STATE_FILE)
  } catch (err) {
    // 临时文件不能留：里面有明文令牌
    fs.rmSync(tmp, { force: true })
    if (!persistWarned) {
      persistWarned = true
      bootError(
        `配对信息写不进 ${STATE_FILE}（${err && err.message ? err.message : err}）。` +
          '本次运行仍可用，但重启 dsh 后需要重新配对。',
      )
    }
  }
}

/**
 * 本次任务该用哪个权限档。
 *
 * 用户可能在插件配置里写了 defaultPermission（README 里有这一项）。
 * 这个值以前从来没被读过，配了等于没配。空串表示"用强机自己的默认档"。
 */
function defaultPermissionOf(state) {
  const p = state && state.cfg ? state.cfg.defaultPermission : ''
  return p === 'workspace' || p === 'full' ? p : ''
}

/**
 * defineTool 必须来自 @deepseek-ai/dsh-tools：它负责把 parameters DSL 编译成
 * 宿主认识的 schema，并给定义打上内部标记。
 *
 * 这个包由 DSH 宿主提供。插件装在 E 盘再用目录联接挂进 profile 时，Node 从
 * 真实路径往上找不到它，所以定位逻辑放在 dshTools.js 里做多根回退。
 */
let hostCtx = null
let defineToolFn = null

async function ensureDefineTool() {
  if (defineToolFn) return defineToolFn
  const found = await locateDefineTool(hostCtx)
  defineToolFn = found.fn
  boot(`defineTool 来源：${found.via}`)
  return defineToolFn
}

async function defineTool(def) {
  const fn = await ensureDefineTool()
  return fn(def)
}

/**
 * 注册失败的记录。
 *
 * 早先是一个工具 schema 不合法就整串抛错，结果 10 个工具一个都没挂上，
 * 日志里只剩一句难以定位的报错。现在逐个注册：坏的那个单独记录，
 * 其余照常可用，错误原因通过 remote_status 也能看到。
 */
export const registrationErrors = []

async function pushTool(tools, def) {
  const name = (def && def.name) || 'unknown'
  try {
    // 宿主对工具返回值做 lossless JSON 校验，值树里只要有一个 undefined
    // 字段就整个拒绝（"value is not lossless JSON"），连 render 都进不去。
    // 在注册前包一层 execute，把所有工具所有路径的返回值统一洗干净——
    // 比逐个去改 `|| undefined` 可靠，也不会漏掉以后新增的字段。
    const rawExecute = def.execute
    def = {
      ...def,
      execute: async (...a) => stripUndefined(await rawExecute.apply(this, a)),
    }
    const t = await defineTool(def)
    if (!t) {
      // defineTool 返回空值（适配层返回 void、或解析到的是个空壳）时，
      // 以前会静默跳过：不记错、不计数，最后返回 0 个工具而 apply 成功。
      registrationErrors.push({ name, error: 'defineTool 返回了空值' })
      bootError(`工具 ${name} 定义失败：defineTool 返回了空值`)
      return null
    }
    tools.push(t)
    return t
  } catch (err) {
    const msg = String((err && err.message) || err)
    registrationErrors.push({ name, error: msg })
    bootError(`工具 ${name} 定义被拒绝：${msg}`)
    return null
  }
}

function registrationNotice() {
  if (!registrationErrors.length) return {}
  return {
    registrationErrors: registrationErrors.map((e) => `${e.name}: ${e.error}`),
    registrationHint: '这些工具没挂上，是宿主拒绝了它们的参数 schema；其余工具仍然可用。',
  }
}

// 递归去掉对象里的 undefined：宿主在 render 之前会对工具返回值做 lossless
// JSON 校验，值里只要有一个 undefined 字段就整个拒绝（"value is not lossless
// JSON"），连 render 都进不去。JSON.stringify 本身会静默丢弃 undefined，
// 但那已经太晚——校验在前面。这里在序列化前先洗干净，覆盖所有工具的所有
// 返回路径（含以后新增的），而不是逐处去堵 `|| undefined`。
// 数组里的 undefined 换成 null 以保持长度和位置（否则会移位）。
function stripUndefined(value) {
  if (value === undefined) return undefined
  if (Array.isArray(value)) return value.map((v) => (v === undefined ? null : stripUndefined(v)))
  if (value && typeof value === 'object' && !(value instanceof Date)) {
    const out = {}
    for (const k of Object.keys(value)) {
      const cleaned = stripUndefined(value[k])
      if (cleaned !== undefined) out[k] = cleaned
    }
    return out
  }
  return value
}

function text(value) {
  // JSON.stringify(undefined) 返回的是 undefined 而不是字符串，
  // 直接塞进 text 字段会让宿主的渲染校验失败。
  let s
  if (typeof value === 'string') s = value
  else if (value === undefined) s = 'null'
  else s = JSON.stringify(stripUndefined(value), null, 2)
  return [{ type: 'text', text: s }]
}

// dsh 的 schema DSL 要求「每个显式 object 节点」写明 additionalProperties，
// 漏掉会在注册时直接抛 JsonSchemaError（1.2.0 起是硬校验）。隐式的参数根对象例外。
const objectOutput = {
  schema: { type: 'object', additionalProperties: true },
  render: (_args, value) => text(value),
}

// 会话级状态。Cordis 在依赖消失再恢复时会用同一个模块重新 apply，
// 如果这些状态跟着 state 一起重建：用户手动断开的通道会自己恢复（相当于
// 绕过了他的意图），已提醒过的终态也会再弹一次通知。
const session = { disabled: false, lastJobId: '', notified: new Set() }

// Discovery 在同一个进程里只保留一个实例。
//
// 宿主在依赖恢复后会重新 apply，每次都 new 一个的话：老实例的 UDP socket
// 和 interval 没人关（端口被自己占住，下一次 bind 直接失败），自动发现
// 从此永久失效。单例是这里唯一安全的做法 —— start() 本身是幂等的。
let sharedDiscovery = null

export function createState(config = {}, ctx) {
  const persisted = loadPersisted()
  const st = {
    ctx,
    cfg: {
      udpPort: config.udpPort || 45718,
      httpPort: config.httpPort || 45717,
      peers: config.peers || [],
      renderDir: config.renderDir || 'renders',
      buildDir: config.buildDir || 'builds',
      workspace: config.workspace || process.cwd(),
      // 用户在插件配置里写的默认权限档。以前声明了却从没读过，
      // 用户以为设成 readonly 就收紧了，实际提交时传的还是空串。
      // 取值由 defaultPermissionOf() 收敛（只认 workspace / full）。
      defaultPermission: config.defaultPermission || '',
    },
    token: persisted.token || '',
    pairedHost: persisted.host || '',
    pairedAddr: persisted.addr || '',
    pairedPort: persisted.port || 0,
    // 用访问器接回模块级的 session：赋值照常写 state.disabled = true，
    // 实际落在 session 上，下一轮 apply 还能读到。
    get disabled() {
      return session.disabled
    },
    set disabled(v) {
      session.disabled = !!v
    },
    get lastJobId() {
      return session.lastJobId
    },
    set lastJobId(v) {
      session.lastJobId = String(v || '')
    },
    // 已经弹过通知的任务状态，避免每轮轮询都响一次
    notified: session.notified,
  }

  // 单例复用有前提：配置没变。用户改了端口或静态地址后插件重载时，
  // 还拿着旧配置的实例的话，新配置永远不生效（只能重启 dsh）。
  // 端口/静态地址不一致就停掉旧的重建；stop() 是幂等的，peers 列表由
  // 新实例在 start() 里重新填。
  const wantUdp = config.udpPort || 45718
  const wantHttp = config.httpPort || 45717
  const wantPeers = (config.peers || []).filter(Boolean)
  if (sharedDiscovery) {
    const samePorts =
      sharedDiscovery.udpPort === wantUdp && sharedDiscovery.httpPort === wantHttp
    const samePeers =
      JSON.stringify(sharedDiscovery.staticPeers) === JSON.stringify(wantPeers)
    if (!samePorts || !samePeers) {
      sharedDiscovery.stop()
      sharedDiscovery = null
    }
  }
  if (!sharedDiscovery) {
    sharedDiscovery = new Discovery({
      udpPort: wantUdp,
      httpPort: wantHttp,
      staticPeers: wantPeers,
      // 令牌要能"后到"：配对之后才有，而 Discovery 早就跑起来了
      getToken: () => st.token,
    })
  }
  st.discovery = sharedDiscovery
  // getToken 必须每次重绑到最新的 st：闭包捕获的是创建那次的 state，
  // 重 apply 后配对/forget 改的是新 st.token，旧闭包永远读不到，
  // 广播验签会全部失效且表现为"令牌变了，请重新配对"的误导性提示。
  sharedDiscovery.getToken = () => st.token
  return st
}

/**
 * 找对端。
 *
 * explicit 表示"用户真的点名了某台机器"。只有这种情况才禁用回退 —— 内部
 * 调用传的 state.pairedHost 不是用户意图，它可能和当前 beacon 的 host 对不上
 * （机器改过名、beacon 回退成 IP），拿它当"点名"会让 8 个工具同时报
 * "没发现强机"，而实际上机器就在。
 */
async function resolvePeer(state, hostName, explicit = false) {
  let list = state.discovery.list()
  // 只配了静态地址时也必须偶尔扫一次：静态地址写错、或者强机换了 IP 之后，
  // list() 里永远躺着那条 static 记录（static 不参与过期清理），扫描就再也
  // 不会触发，用户只能看到一个永远连不上的地址。
  const onlyStatic = list.length > 0 && list.every((p) => p.pinned || p.via === 'static')
  const staleScan = Date.now() - (state.discovery.lastScan || 0) > 5 * 60 * 1000
  if (!list.length || (onlyStatic && staleScan)) {
    await state.discovery.scan()
    list = state.discovery.list()
  }

  const want = hostName || state.pairedHost
  let peer = state.discovery.pick(want)

  if (!peer && !explicit) {
    // 主机名改过、或配对时记的名字对不上时，退回用上次成功连上的地址。
    // 有令牌（已配对）时只接受挑战应答通过的地址：pairedAddr 只是"上次连过"，
    // 伪造的扫描记录可以把 pairedAddr 顶成攻击者的机器，令牌绝不能发过去。
    const verifiedOnly = !!state.token
    if (state.pairedAddr) {
      const cand = list.find((p) => p.addr === state.pairedAddr)
      if (cand && (!verifiedOnly || cand.verified)) peer = cand
    }
    // 网段里只有一台也可能是攻击者用假 /api/pair/info 塞进来的记录。
    // "只有一台"从来不是身份凭据，有令牌时必须同样要求 verified。
    if (!peer && list.length === 1 && (!verifiedOnly || list[0].verified)) {
      peer = list[0]
    }
  }
  return { peer, list }
}

function makeClient(state, peer) {
  return new RemoteClient(peer, state.token)
}

function needPair(state) {
  return !state.token
}

/**
 * 弱机侧的本地项目识别。跟强机侧的 detectProject 保持同样的优先级：
 * Flutter 项目里也有 android/ 和 gradle 文件，必须先认 Flutter。
 */
export function detectLocal(dir) {
  const has = (f) => {
    try {
      return fs.existsSync(path.join(dir, f))
    } catch {
      return false
    }
  }
  const globHas = (re) => {
    try {
      return fs.readdirSync(dir).some((n) => re.test(n))
    } catch {
      return false
    }
  }

  // 纯 Dart 包也有 pubspec.yaml，但没有 android/，编不出 apk，
  // 不能一律当成 Flutter 应用（与强机侧 detectProject 保持一致）。
  if (has('pubspec.yaml')) {
    if (has('android')) return { target: 'flutter', evidence: 'pubspec.yaml + android/' }
    return {
      target: 'unknown',
      evidence: 'pubspec.yaml（纯 Dart 包，没有 android/，产不出 apk）',
    }
  }
  if (has('settings.gradle') || has('settings.gradle.kts')) {
    return { target: 'android', evidence: 'settings.gradle' }
  }
  if (has('go.mod')) return { target: 'go', evidence: 'go.mod' }
  if (has('Cargo.toml')) return { target: 'rust', evidence: 'Cargo.toml' }
  // .sln 可能是 C# 也可能是 C++（.vcxproj），先看里面有什么工程文件
  if (has('CMakeLists.txt')) return { target: 'cpp', evidence: 'CMakeLists.txt' }
  if (globHas(/\.csproj$/i)) return { target: 'dotnet', evidence: '*.csproj' }
  if (globHas(/\.vcxproj$/i)) return { target: 'cpp', evidence: '*.vcxproj' }
  if (globHas(/\.sln$/i)) return { target: 'dotnet', evidence: '*.sln' }
  if (has('package.json')) return { target: 'node', evidence: 'package.json' }
  return { target: 'unknown', evidence: '' }
}

const TARGET_LABEL = {
  go: 'Go（产出 .exe）',
  rust: 'Rust（产出 .exe）',
  dotnet: 'C# / .NET（产出 .exe）',
  cpp: 'C++（CMake 构建）',
  node: '前端 / Electron',
  android: 'Android（产出 .apk / .aab）',
  flutter: 'Flutter（产出 .apk）',
  unknown: '无法识别',
}

/** 汇总一段人类可读的强机状态，供模型直接转述给用户。 */
function summarize(st, peer) {
  const gpu = (st.gpus || [])
    .map((g) => `${g.name} 利用率 ${g.util}% / 显存 ${g.memUsedMb}/${g.memTotalMb}MB`)
    .join('；')
  const sleep =
    st.sleepAcSec > 0
      ? `${Math.round(st.sleepAcSec / 60)} 分钟无操作睡眠`
      : st.sleepAcSec === 0
        ? '从不睡眠'
        : '未知'
  return {
    host: st.host || peer.host,
    addr: peer.addr,
    port: peer.port,
    version: st.version,
    online: true,
    busy: !!st.busy,
    busyReason: st.busy
      ? `正在跑 ${st.running} 个任务、${st.pending} 个待确认${st.userPresent ? '，桌面有用户登录' : ''}`
      : '空闲',
    cpu: typeof st.cpu === 'number' && st.cpu >= 0 ? `${st.cpu}%` : '未知',
    memory:
      typeof st.memPercent === 'number' && st.memPercent >= 0
        ? `${st.memPercent}%（共 ${st.memTotalMb}MB）`
        : '未知',
    gpu: gpu || '未检测到 NVIDIA 显卡',
    userPresent: !!st.userPresent,
    permission: st.permission,
    workspace: st.workspace,
    sleepPolicy: sleep,
    blender: st.blenderFound ? st.blenderPath : '未在 PATH 中找到 blender',
    toolchain: st.toolSummary && st.toolSummary.length ? st.toolSummary : ['还没探测过，调 remote_toolchain 查'],
    disks: (st.disks || []).map((d) => `${d.path} 剩余 ${d.freeGb}GB`),
  }
}

/** 同步工程到强机，负责签名材料的进出场。 */
async function syncProject(state, peer, projectDir, name, signing) {
  const size = await dirSize(projectDir)
  if (size > 8 * 1024 ** 3) {
    throw new Error(
      `工程目录 ${humanSize(size)} 超过 8GB，不适合整体同步。建议只把源码和必要资源放进来，或者把素材放到两边都能访问的网络盘。`,
    )
  }
  let staged = null
  try {
    staged = await stageSigningFiles(projectDir, signing)
    const packed = await packDirectory(projectDir)
    try {
      const client = makeClient(state, peer)
      const res = await client.upload(name, packed.zipPath)
      // 强机用 sanitizeSegment 把工程名映射成目录名（a/b、a:b、ab 都会
      // 落成 ab）。它把映射结果放在 res.project 里回传；弱机如果不核对，
      // 就会出现"以为在同步新工程、实际把旧工程换掉了"而毫无提示。
      const sanityWarning =
        res && typeof res.project === 'string' && res.project !== name
          ? `强机把工程名 "${name}" 归一化成了 "${res.project}"，目标工程是后者。原名含 / \\ : 等字符时会发生这种映射。`
          : ''
      const zipSize = (await fs.promises.stat(packed.zipPath)).size
      const mergedWarning = [packed.warning, res && res.warning, sanityWarning].filter(Boolean).join(' ')
      return {
        ...res,
        method: packed.method,
        // 有内容才放这个键：宿主对工具返回值做无损 JSON 校验，undefined
        // 字段会让整个调用被判失败（v1.3.5 已修过同类问题，别再引入）。
        ...(mergedWarning ? { warning: mergedWarning } : {}),
        sourceBytes: size,
        packedBytes: zipSize,
        signingStaged: !!staged,
      }
    } finally {
      // await 掉：fire-and-forget 的 unlink 一旦失败（文件被占用），临时 zip
      // 会永久留在 %TEMP%。失败不该让同步本身报错，但要确实等到清理结束。
      await fs.promises.unlink(packed.zipPath).catch(() => {})
    }
  } finally {
    if (staged) await cleanupSigningFiles(projectDir, staged)
  }
}

export async function registerTools(ctx, state) {
  const tools = []
  hostCtx = ctx

  // 插件可能因为依赖恢复而重新 apply。上一轮的错误记录不清掉的话，
  // 新一轮全部成功也会被报成"10 个工具未注册"。
  registrationErrors.length = 0
  // defineTool 可能来自上一轮的 ctx（宿主直接挂的），重载后那个 ctx 已经
  // dispose 了，必须重新解析一次。dshTools.js 里的包路径缓存也要一起清掉：
  // 不清的话它会盖过宿主这轮新给的 ctx.tools.defineTool，导致所有工具用
  // 旧定义注册、被新注册表整体拒绝（10 个全消失）。
  defineToolFn = null
  resetDefineToolCache()

  // 宿主必须先备好工具注册表。没有就直接报错 —— 早先这里静默跳过注册，
  // 函数照样返回 10 个对象，日志写着"已注册 10 个工具"，而模型侧一个都
  // 看不到，排查时完全没有线索。
  let toolsApi = null
  try {
    // ctx 是 Cordis 的反射代理时，读未注入的服务会抛 without inject。
    // 不兜住的话，下面那条"宿主版本不匹配"的友好错误永远到不了。
    toolsApi = ctx && ctx.tools
  } catch (err) {
    throw new Error(
      `读取 ctx.tools 时抛错：${err && err.message ? err.message : String(err)}。` +
        "插件已声明 inject: ['tools']，正常情况下 Cordis 会先备好注册表",
    )
  }
  if (!toolsApi || typeof toolsApi.register !== 'function') {
    let shape = '(无法读取)'
    try {
      shape = ctx ? Object.keys(ctx).join(', ') || '(无)' : '(ctx 为空)'
    } catch {
      /* ctx 是反射代理时读键也可能抛，别让报错本身再炸一次 */
    }
    throw new Error(
      `ctx.tools.register 不可用（ctx 上的键：${shape || '无'}）。` +
        "插件已声明 inject: ['tools']，正常情况下 Cordis 会先备好注册表；" +
        '出现这个错误通常意味着宿主版本与插件不匹配，或者这一行没有被正确插入配置层。',
    )
  }

  // defineTool 缺失是环境问题，不该被当成"某个工具的 schema 不合法"。
  // 先定位一次，失败就让整个插件加载失败，错误清晰可见。
  await ensureDefineTool()

  // ---- 1. remote_status -------------------------------------------------
  await pushTool(tools, {
    name: 'remote_status',
    description:
      '检查局域网里那台强机（高性能 Windows）是否在线、忙不忙、显卡占用、当前权限档、会不会因睡眠中断，以及装了哪些编译器。' +
      '**任何要把重负载任务交给强机之前，必须先调用本工具，然后把结果原样告诉用户，等用户明确说“可以”之后再提交。严禁跳过这一步。**',
    parameters: {
      host: { type: 'string', description: '强机主机名；省略则用最近发现或已配对的那台' },
      scan: { type: 'boolean', description: '是否强制扫一遍本网段（广播被网络设备拦截时用）' },
    },
    output: objectOutput,
    async execute(args) {
      if (state.disabled) {
        return { linked: false, reason: '你之前把远程通道断开了。需要恢复请调用 remote_link(action="connect")。' }
      }
      try {
        if (args.scan) await state.discovery.scan()
        const { peer, list } = await resolvePeer(state, args.host, !!args.host)
        if (!peer) {
          await state.discovery.scan()
          const after = state.discovery.list()
          if (!after.length) {
            return {
              ...registrationNotice(),
              online: false,
              reason:
                '没有发现任何强机。可能原因：强机上的 dsh-remote.exe 没启动、两台机器不在同一网段、或者防火墙拦了 UDP 广播。',
              // 广播被签名挡下来时，上面那些原因全都不是真的，必须说清楚，
              // 否则用户会一直在网络和防火墙上找问题。
              ...(state.discovery.rejectionNote()
                ? { beaconRejected: state.discovery.rejectionNote() }
                : {}),
              discovered: [],
            }
          }
          // 用户点名了某台却没找到：不能拿另一台顶替，否则他看到的会是
          // 别人机器的状态，还以为是 A。
          if (args.host) {
            return {
              ...registrationNotice(),
              online: false,
              reason:
                `没找到名为「${args.host}」的强机。此刻网段里有：` +
                `${after.map((p) => p.host || p.addr).join('、')}。` +
                '确认主机名拼写，或者改传其中一台的名字。',
              discovered: after.map((p) => p.host || p.addr),
            }
          }
          return await finishStatus(state, after[0], after)
        }
        return await finishStatus(state, peer, list)
      } catch (err) {
        return { ok: false, error: String(err.message || err) }
      }
    },
    })

  // ---- 2. remote_link ---------------------------------------------------
  await pushTool(tools, {
    name: 'remote_link',
    description:
      '管理跟强机的连接：列出已发现的机器、主动扫描网段、用 6 位配对码建立信任、临时断开或恢复通道。' +
      '用户说“断开强机”“重新连接”“配对一下”时使用。',
    parameters: {
      action: {
        type: 'string',
        required: true,
        enum: ['list', 'scan', 'pair', 'connect', 'disconnect', 'forget'],
        description:
          'list=看已发现；scan=主动扫网段；pair=用配对码配对；connect/disconnect=开关通道；forget=清除已保存的令牌（不可逆，需用户同意）',
      },
      host: { type: 'string', description: '目标主机名（pair 时可省略，取第一台新发现的）' },
      code: { type: 'string', description: '强机托盘菜单里生成的 6 位配对码' },
      userApproved: {
        type: 'boolean',
        description: '仅 forget 需要：用户明确同意"断开并忘记这台强机"后才传 true',
      },
    },
    output: objectOutput,
    async execute(args) {
      try {
        switch (args.action) {
          case 'list': {
            let list = state.discovery.list()
            if (!list.length) {
              await state.discovery.scan()
              list = state.discovery.list()
            }
            return {
              peers: list.map((p) => ({
                host: p.host,
                addr: p.addr,
                port: p.port,
                version: p.version,
                permission: p.permission,
                via: p.via,
              })),
              paired: !needPair(state),
              pairedHost: state.pairedHost || null,
              disabled: state.disabled,
              ...(state.discovery.rejectionNote()
                ? { beaconRejected: state.discovery.rejectionNote() }
                : {}),
            }
          }
          case 'scan': {
            const found = await state.discovery.scan()
            return {
              found: found.map((p) => ({ host: p.host, addr: p.addr })),
              total: state.discovery.list().length,
            }
          }
          case 'pair': {
            if (!args.code) return { ok: false, error: '缺少配对码。请让用户在强机托盘菜单点“生成配对码”。' }
            const { peer, list } = await resolvePeer(state, args.host, !!args.host)
            if (!peer) {
              return {
                ok: false,
                error: args.host
                  ? `没找到名为「${args.host}」的强机。此刻发现的是：${
                      list.map((p) => p.host || p.addr).join('、') || '（一台都没有）'
                    }`
                  : '还没发现强机，先确认 dsh-remote.exe 已启动',
                discovered: list,
              }
            }
            const res = await requestPair(peer, String(args.code).trim())
            state.token = res.token
            state.pairedHost = res.host || peer.host
            state.pairedAddr = peer.addr
            state.pairedPort = peer.port
            savePersisted({
              token: res.token,
              host: state.pairedHost,
              addr: peer.addr,
              port: peer.port,
            })
            state.disabled = false
            return { ok: true, pairedWith: state.pairedHost, addr: peer.addr, version: res.version }
          }
          case 'connect': {
            state.disabled = false
            return { ok: true, linked: true }
          }
          case 'disconnect': {
            state.disabled = true
            return { ok: true, linked: false, note: '通道已断开，强机上正在跑的任务不受影响。' }
          }
          case 'forget': {
            // 清掉令牌是不可逆的：用户得回到强机前重新生成配对码。
            // 其他破坏性操作都要 userApproved，这一条也不该例外。
            if (!args.userApproved) {
              return {
                ok: false,
                blocked: true,
                error:
                  '清除配对令牌不可撤销，需要用户重新到强机上生成配对码。' +
                  '先问用户“确定要断开并忘记这台强机吗”，得到明确答复后再传 userApproved=true。',
              }
            }
            state.token = ''
            state.pairedHost = ''
            state.pairedAddr = ''
            state.pairedPort = 0
            // 旧任务 id 属于已经忘掉的那台机器，留着会让 remote_job 报"任务不存在"
            state.lastJobId = ''
            state.notified.clear()
            savePersisted({})
            return { ok: true, note: '已清除令牌，下次需要重新配对。' }
          }
          default:
            return { ok: false, error: `未知动作 ${args.action}` }
        }
      } catch (err) {
        return { ok: false, error: String(err.message || err) }
      }
    },
    })

  // ---- 3. remote_toolchain ---------------------------------------------
  await pushTool(tools, {
    name: 'remote_toolchain',
    description:
      '查强机上装了哪些编译工具链（Go / Rust / .NET / MSVC / CMake / Node / JDK / Android SDK / Flutter），以及现在能不能编出某类产物。' +
      '**用户提出“编译”“打包”“出个 exe / apk”这类需求时，先调这个确认强机有没有环境，别直接提交一个必然失败的构建。**',
    parameters: {
      refresh: { type: 'boolean', description: '强制重新扫描（默认用 10 分钟内的缓存，扫描要一两秒）' },
    },
    output: objectOutput,
    async execute(args) {
      if (state.disabled) return { ok: false, error: '远程通道已断开' }
      try {
        const { peer } = await resolvePeer(state, state.pairedHost)
        if (!peer) return { ok: false, error: '没发现强机，先确认 dsh-remote.exe 在跑' }
        if (needPair(state)) return { ok: false, error: '还没配对，先让用户在强机托盘生成配对码' }

        const client = makeClient(state, peer)
        const rep = await client.toolchain(!!args.refresh)

        const installed = (rep.tools || [])
          .filter((t) => t.found && t.key !== 'winget')
          .map((t) => ({ label: t.label, version: t.version || '已装', path: t.path }))

        const ready = rep.ready || {}
        const canBuild = Object.keys(ready).filter((k) => ready[k])

        const labelOf = {
          go: 'Go 编 .exe',
          rust: 'Rust 编 .exe',
          dotnet: '.NET 编 .exe',
          cpp: 'C++ 编 .exe',
          node: '前端 / Electron',
          android: 'Android 出 .apk',
          flutter: 'Flutter 出 .apk',
        }

        return {
          ok: true,
          host: rep.host || peer.host,
          checkedAt: rep.checkedAt ? new Date(rep.checkedAt * 1000).toISOString() : null,
          installed,
          canBuild: canBuild.map((k) => labelOf[k] || k),
          cannotBuild: Object.keys(ready)
            .filter((k) => !ready[k])
            .map((k) => labelOf[k] || k),
          androidSdk: rep.androidSdk || null,
          androidReady: !!rep.androidOk,
          javaHome: rep.javaHome || null,
          wingetAvailable: !!rep.wingetOk,
          missing: rep.missing || [],
          hint: (rep.missing || []).length
            ? '缺环境的话可以调 remote_provision 让强机自动装，但需要用户同意（会弹窗，而且要下载几百 MB 到几 GB）。'
            : '环境齐了，可以直接 remote_build。',
        }
      } catch (err) {
        return { ok: false, error: String(err.message || err) }
      }
    },
    })

  // ---- 4. remote_sync ---------------------------------------------------
  await pushTool(tools, {
    name: 'remote_sync',
    description:
      '把本地工程目录整体打包推到强机（自动排除 .git / node_modules / build / target 这类目录）。' +
      'remote_build 会自动同步，一般不用单独调这个；只有想先把代码推过去、之后再多次构建时才需要。',
    parameters: {
      projectDir: { type: 'string', required: true, description: '要同步的工程目录（绝对路径）' },
      name: { type: 'string', description: '在强机上的项目名，省略则用目录名' },
    },
    output: objectOutput,
    async execute(args) {
      args = args || {}
      if (state.disabled) return { ok: false, error: '远程通道已断开。需要恢复请调用 remote_link(action="connect")' }
      try {
        const { peer } = await resolvePeer(state, state.pairedHost)
        if (!peer) return { ok: false, error: '没发现强机' }
        if (needPair(state)) return { ok: false, error: '还没配对，先让用户在强机托盘生成配对码' }

        const dir = path.resolve(args.projectDir)
        const name = args.name || path.basename(dir)
        const res = await syncProject(state, peer, dir, name, null)

        return {
          ok: true,
          projectName: name,
          remoteRoot: res.projectRoot,
          files: res.files,
          uploadedSize: humanSize(res.bytes),
          packedSize: humanSize(res.packedBytes),
          sourceSize: humanSize(res.sourceBytes),
          method: res.method,
          ...(res.warning ? { warning: res.warning } : {}),
          note: '已同步。接下来可以用 remote_build 指定 projectDir 提交构建，或直接 remote_submit 传命令（工程路径用 remoteRoot）。',
        }
      } catch (err) {
        return { ok: false, error: String(err.message || err) }
      }
    },
    })

  // ---- 5. remote_build --------------------------------------------------
  await pushTool(tools, {
    name: 'remote_build',
    description:
      '在强机上编译一个工程，产出 .exe / .apk / .aab / 安装包等。会自动识别项目类型（Go / Rust / .NET / C++ / Node / Android / Flutter）、同步代码、挑构建命令、收集产物。' +
      '**userApproved=false 时只做识别和预演，不碰强机；用户明确同意后才传 true。**' +
      '编译命令不要自己拼，用这个工具，尤其 Android 的签名和 SDK 路径很麻烦。',
    parameters: {
      projectDir: { type: 'string', required: true, description: '本地工程目录（绝对路径）' },
      target: {
        type: 'string',
        enum: ['auto', 'go', 'rust', 'dotnet', 'cpp', 'node', 'android', 'flutter'],
        description: '构建目标，默认 auto 自动识别',
      },
      mode: { type: 'string', enum: ['debug', 'release'], description: 'debug 或 release，默认 release' },
      name: { type: 'string', description: '强机上的项目名，省略用目录名' },
      trustMinutes: {
        type: 'number',
        description: '批准后在强机上开多长的信任窗口（分钟），默认用强机设置（一般 120）',
      },
      keystorePath: { type: 'string', description: 'Android release 签名用的 keystore 文件路径' },
      keystoreAlias: { type: 'string', description: 'keystore 里的密钥别名' },
      storePassword: { type: 'string', description: 'keystore 密码' },
      keyPassword: { type: 'string', description: '密钥密码，省略则同 keystore 密码' },
      userApproved: {
        type: 'boolean',
        required: true,
        description: '只有用户明确说“可以/编译吧/跑吧”之后才传 true',
      },
    },
    output: objectOutput,
    async execute(args) {
      args = args || {}
      if (!args.projectDir) {
        return { ok: false, blocked: true, error: '缺少 projectDir（本地工程目录的绝对路径）。请确认用户要编译的是哪个目录。' }
      }
      const dir = path.resolve(args.projectDir)
      const local = detectLocal(dir)
      const target = !args.target || args.target === 'auto' ? local.target : args.target
      const mode = args.mode === 'debug' ? 'debug' : 'release'

      // 预演：只告诉用户打算干什么，不动强机
      if (!args.userApproved) {
        if (target === 'unknown') {
          return {
            ok: false,
            blocked: true,
            detected: local,
            error:
              '这个目录里没找到能识别的工程标志文件（go.mod / Cargo.toml / *.csproj / CMakeLists.txt / package.json / settings.gradle / pubspec.yaml）。' +
              '请确认路径对不对，或者用 remote_submit 直接给完整命令。',
          }
        }
        return {
          ok: false,
          blocked: true,
          preview: true,
          projectDir: dir,
          target,
          targetLabel: TARGET_LABEL[target] || target,
          evidence: local.evidence,
          mode,
          plannedSteps: [
            '调 remote_toolchain 确认强机装了这个工具链',
            '把工程打包同步到强机（自动排除 .git / node_modules / build / target）',
            '在强机上执行与该类型对应的构建命令',
            '按产物规则收集 .exe / .apk / .aab 到工作区 output/',
          ],
          nextStep:
            '把上面的信息和 remote_status 的结果一起告诉用户，问“现在让强机编译这个工程吗（大约需要 X）”，得到明确同意后再用 userApproved=true 重新调用。',
        }
      }

      if (state.disabled) return { ok: false, error: '远程通道已断开' }
      if (target === 'unknown') {
        return { ok: false, error: '识别不出项目类型，请指定 target 或改用 remote_submit' }
      }

      try {
        const { peer } = await resolvePeer(state, state.pairedHost)
        if (!peer) return { ok: false, error: '没发现强机' }
        if (needPair(state)) return { ok: false, error: '还没配对' }

        const client = makeClient(state, peer)

        // 先确认强机有环境，没有就别白传一遍代码
        const rep = await client.toolchain(false)
        if (!rep.ready || !rep.ready[target]) {
          const compsByTarget = {
            go: ['go'],
            rust: ['rust', 'vcbuildtools'],
            dotnet: ['dotnet'],
            cpp: ['cmake', 'ninja', 'vcbuildtools'],
            node: ['node'],
            android: ['java', 'android-sdk'],
            flutter: ['flutter', 'java', 'android-sdk'],
          }
          // 把组件 key 映射到服务端缺什么提示里的关键词，
          // 这样 Go 的构建不会把「缺 JDK」也算进来
          const keywords = {
            go: ['Go'],
            node: ['Node.js'],
            java: ['JDK'],
            'android-sdk': ['Android SDK'],
            rust: ['Rust'],
            dotnet: ['.NET'],
            cmake: ['CMake'],
            ninja: ['Ninja'],
            vcbuildtools: ['MSVC'],
            flutter: ['Flutter'],
            gradle: ['Gradle'],
          }
          const need = compsByTarget[target] || []
          const allMissing = rep.missing || []
          const relevant = allMissing.filter((m) =>
            need.some((c) => (keywords[c] || []).some((k) => m.includes(k))),
          )

          return {
            ok: false,
            blocked: true,
            reason: '强机缺少编这个目标所需的工具链，先装环境',
            target,
            targetLabel: TARGET_LABEL[target],
            missing: relevant.length ? relevant : allMissing.slice(0, 3),
            allMissing,
            suggestedComponents: need,
            hint: '调用 remote_provision（components 用上面的 suggestedComponents，userApproved 需要用户同意）让强机自动安装。装完后先调 remote_toolchain(refresh=true) 刷新缓存，再回来编译。',
          }
        }

        // 同步工程
        const name = args.name || path.basename(dir)
        const signing = args.keystorePath
          ? {
              keystorePath: args.keystorePath,
              alias: args.keystoreAlias,
              storePassword: args.storePassword,
              keyPassword: args.keyPassword,
            }
          : null
        const synced = await syncProject(state, peer, dir, name, signing)

        // 让强机按实际目录出计划（这一步强机才知道真实路径）
        const plan = await client.buildPlan({ dir: synced.projectRoot, target, mode })
        if (plan.blockers && plan.blockers.length) {
          return {
            ok: false,
            blocked: true,
            target,
            blockers: plan.blockers,
            provision: plan.provision || null,
            synced: { root: synced.projectRoot, files: synced.files },
          }
        }

        const job = await client.submit({
          name: `${name}-${mode}`,
          kind: 'build',
          command: plan.command,
          workDir: synced.projectRoot,
          permission: defaultPermissionOf(state),
          artifacts: plan.artifacts || [],
          target,
          mode,
          trustMinutes: typeof args.trustMinutes === 'number' ? args.trustMinutes : 0,
        })
        state.lastJobId = job.id

        return {
          ok: true,
          jobId: job.id,
          state: job.state,
          target,
          targetLabel: TARGET_LABEL[target],
          mode,
          command: plan.command,
          artifacts: plan.artifacts,
          workDir: job.workDir,
          outputDir: job.outputDir,
          synced: {
            files: synced.files,
            sourceSize: humanSize(synced.sourceBytes),
            uploaded: humanSize(synced.bytes),
            method: synced.method,
            ...(synced.warning ? { excludedNote: synced.warning } : {}),
            signingStaged: synced.signingStaged,
          },
          planNotes: plan.notes || [],
          needSigning: plan.needsSigning || false,
          ...(plan.signHint ? { signHint: plan.signHint } : {}),
          message:
            job.state === 'approved'
              ? '任务已直接进入执行队列（该工程在信任窗口内，没有弹窗）。用 remote_job 查看进度。'
              : '代码已同步到强机，任务正在那台电脑上等你点“允许”。点了才开始编译，超时会作废。用 remote_job 看进度。',
        }
      } catch (err) {
        return { ok: false, error: String(err.message || err) }
      }
    },
    })

  // ---- 6. remote_provision ---------------------------------------------
  await pushTool(tools, {
    name: 'remote_provision',
    description:
      '在强机上安装编译环境（Go / Rust / .NET / Node / JDK / CMake / ninja / MSVC / Android SDK / Flutter），走 winget 或官方包。' +
      '下载量可能达到几个 GB，耗时可长达一小时。**必须先告诉用户要装什么、多大、多久，得到明确同意后才传 userApproved=true。**',
    parameters: {
      components: {
        type: 'array',
        items: { type: 'string' },
        description: '要装的组件 key 列表，如 ["go"]、["java","android-sdk"]',
      },
      target: {
        type: 'string',
        enum: ['go', 'rust', 'dotnet', 'cpp', 'node', 'android', 'flutter'],
        description: '按构建目标自动选组件，和 components 二选一',
      },
      userApproved: {
        type: 'boolean',
        required: true,
        description: '只有用户明确同意后才传 true',
      },
    },
    output: objectOutput,
    async execute(args) {
      args = args || {}
      // 断开状态的检查要放在最前面：预览分支会扫网段、还会向强机发请求，
      // 用户刚点了"断开"却还能看到这些动作，等于承诺没兑现。
      if (state.disabled) {
        return { ok: false, error: '远程通道已断开。需要恢复请调用 remote_link(action="connect")' }
      }
      const comps = args.components || []
      if (!comps.length && !args.target) {
        return {
          ok: false,
          error: '要指定 components 或 target。可用的组件：go, dotnet, node, java, rust, cmake, ninja, vcbuildtools, gradle, android-sdk, flutter',
        }
      }
      if (!args.userApproved) {
        const preview = {
          ok: false,
          blocked: true,
          preview: true,
          willInstall: comps.length ? comps : `按 ${args.target} 自动选择`,
        }
        // 尽量把"装什么、多大"查出来，让模型能如实告诉用户再征求同意
        try {
          const { peer } = await resolvePeer(state, state.pairedHost)
          if (peer && !needPair(state)) {
            const plan = await makeClient(state, peer).provisionPlan({
              components: comps,
              target: args.target || '',
            })
            if (plan) {
              // steps 为空数组时保留原来的可读文案，不要把 willInstall 变成 []
              if (Array.isArray(plan.steps) && plan.steps.length) {
                preview.willInstall = plan.steps
              }
              preview.totalMb = plan.totalMb
              if (plan.unknown && plan.unknown.length) preview.unknownComponents = plan.unknown
              preview.wingetAvailable = plan.wingetOk
            }
          }
        } catch (e) {
          preview.planError = String(e.message || e)
        }
        preview.nextStep =
          '先把“要装哪些、大概多大、可能多久”告诉用户，得到明确同意后再用 userApproved=true 调用。' +
          '装的过程中强机会弹窗，还要再点一次允许。'
        return preview
      }

      try {
        const { peer } = await resolvePeer(state, state.pairedHost)
        if (!peer) return { ok: false, error: '没发现强机' }
        if (needPair(state)) return { ok: false, error: '还没配对' }

        const client = makeClient(state, peer)
        const res = await client.provision({
          components: comps,
          target: args.target || '',
          permission: defaultPermissionOf(state),
        })

        if (res.skipped) {
          return { ok: true, skipped: true, message: res.message }
        }
        const job = res.job || {}
        state.lastJobId = job.id
        return {
          ok: true,
          jobId: job.id,
          state: job.state,
          installing: res.installing,
          message:
            '安装任务已送到强机，正在等你在那台电脑上点“允许”。装的过程会下载几百 MB 到几 GB，中途可能弹出 UAC 授权窗口，需要点“是”才能继续。' +
            '用 remote_job 看进度和日志；装完后建议调 remote_toolchain(refresh=true) 确认一下。',
        }
      } catch (err) {
        return { ok: false, error: String(err.message || err) }
      }
    },
    })

  // ---- 7. remote_submit -------------------------------------------------
  await pushTool(tools, {
    name: 'remote_submit',
    description:
      '把一条任意命令提交到强机执行。渲染用 kind="render"，编译用 kind="build"（并给出 artifacts 产物规则），其他用 script。' +
      '**编译类优先用 remote_build，它会自动拼命令、同步代码、收集产物；只有需要完全自定义时才用本工具。**' +
      '提交后强机会弹窗，必须由人在那台电脑上点“允许”才开始跑。',
    parameters: {
      name: { type: 'string', required: true, description: '任务名，用于日志和产物目录' },
      command: {
        type: 'string',
        required: true,
        description: '要执行的命令行，工作目录就是 workDir，可以用相对路径',
      },
      kind: {
        type: 'string',
        enum: ['render', 'build', 'script'],
        description: '任务类型，默认 script。render 会解析帧进度，build 会收集产物',
      },
      workDir: { type: 'string', description: '强机上的工作目录，默认工作区下 projects/<任务名>' },
      permission: { type: 'string', enum: ['workspace', 'full'], description: '本次权限档' },
      artifacts: {
        type: 'array',
        items: { type: 'string' },
        description: '产物 glob，如 ["build/**"]、["app/build/outputs/apk/**/*.apk"]。构建成功后会按它收进 output/',
      },
      frameStart: { type: 'number', description: '渲染起始帧，用于算进度' },
      frameEnd: { type: 'number', description: '渲染结束帧' },
      trustMinutes: {
        type: 'number',
        description: '仅 build 生效：批准后开多长的信任窗口（分钟）',
      },
      userApproved: { type: 'boolean', required: true, description: '只有在用户明确说“可以/同意/跑吧”之后才可传 true' },
    },
    output: objectOutput,
    async execute(args) {
      args = args || {}
      if (!args.userApproved) {
        return {
          ok: false,
          blocked: true,
          error:
            '未获用户同意，已阻止提交。请先调用 remote_status，把强机状态转述给用户，问一句“现在可以让强机跑这个任务吗”，得到明确答复后再调用本工具并传 userApproved=true。',
        }
      }
      if (state.disabled) return { ok: false, error: '远程通道已断开' }
      try {
        const { peer } = await resolvePeer(state, state.pairedHost)
        if (!peer) return { ok: false, error: '没发现强机' }
        if (needPair(state)) return { ok: false, error: '还没配对' }

        const client = makeClient(state, peer)
        const job = await client.submit({
          name: args.name,
          kind: args.kind || 'script',
          command: args.command,
          workDir: args.workDir || '',
          permission: args.permission || defaultPermissionOf(state),
          artifacts: args.artifacts || [],
          frameStart: args.frameStart || 0,
          frameEnd: args.frameEnd || 0,
          trustMinutes: typeof args.trustMinutes === 'number' ? args.trustMinutes : 0,
        })
        state.lastJobId = job.id

        const isAuto = job.state === 'approved'
        return {
          ok: true,
          jobId: job.id,
          kind: job.kind,
          state: job.state,
          workDir: job.workDir,
          outputDir: job.outputDir,
          message: isAuto
            ? '任务在信任窗口内，已直接开始。用 remote_job 查看进度。'
            : '任务已送到强机，正在那台电脑上等你点“允许”。点了才开始；一直没人点会超时作废。用 remote_job 看状态。',
        }
      } catch (err) {
        return { ok: false, error: String(err.message || err) }
      }
    },
    })

  // ---- 8. remote_job ----------------------------------------------------
  await pushTool(tools, {
    name: 'remote_job',
    description:
      '查询任务状态、进度、退出码、日志尾部，以及编译失败时的错误摘要。任务跑完后用它确认结果。',
    parameters: {
      id: { type: 'string', description: '任务 id，省略则查最近提交的那个' },
      includeLog: { type: 'boolean', description: '是否附带日志尾部' },
      tail: { type: 'number', description: '日志行数，默认 80' },
    },
    output: objectOutput,
    async execute(args) {
      args = args || {}
      if (state.disabled) return { ok: false, error: '远程通道已断开。需要恢复请调用 remote_link(action="connect")' }
      try {
        const id = args.id || state.lastJobId
        if (!id) return { ok: false, error: '没有可查的任务 id' }
        const { peer } = await resolvePeer(state, state.pairedHost)
        if (!peer) return { ok: false, error: '没发现强机' }
        const client = makeClient(state, peer)
        const job = await client.job(id)
        if (!job || !job.id) {
          return { ok: false, error: '强机返回的任务信息不完整（缺少 id），可能是版本不匹配' }
        }

        const out = {
          id: job.id,
          name: job.name,
          kind: job.kind,
          state: job.state,
          exitCode: job.exitCode,
          startedAt: job.startedAt,
          finishedAt: job.finishedAt,
          outputDir: job.outputDir,
        }

        // 进度：-1 表示这类任务没有可信百分比；缺字段时别输出 "undefined%"
        if (typeof job.progress !== 'number') {
          out.progress = '未知'
        } else if (job.progress < 0) {
          out.progress = '不适用（编译类按日志推进，看 progressNote）'
        } else {
          out.progress = `${job.progress}%`
        }
        if (job.kind === 'render' && job.frameEnd) {
          out.frame = `${job.frameCur || job.frameStart}/${job.frameEnd}`
        }
        if (job.progressNote) out.progressNote = job.progressNote
        if (job.error) out.error = job.error
        if (job.warnings && job.warnings.length) out.warnings = job.warnings
        if (job.approvedBy) out.approvedBy = job.approvedBy
        if (job.diagSummary) out.diagSummary = job.diagSummary
        if (job.diagnostics && job.diagnostics.length) out.diagnostics = job.diagnostics
        if (job.artifactList && job.artifactList.length) {
          out.artifacts = job.artifactList
        }
        // 文档承诺"跑完会拉回本地"，实际没有任何自动轮询：模型不调
        // remote_fetch，产物就只会留在强机上。这里明确写出下一步。
        if (job.state === 'done') {
          out.next =
            job.artifactList && job.artifactList.length
              ? `任务已完成，共 ${job.artifactList.length} 个产物。调用 remote_fetch 把它们拉回本地（构建类进 builds/，渲染类进 renders/）`
              : '任务已完成，但强机上没有可拉取的产物（构建成功却没匹配到产物规则，看 warnings）'
        }
        if (job.logBytes) out.logSize = humanSize(job.logBytes)

        if (args.includeLog) {
          const l = await client.log(id, args.tail || 80)
          // 服务端可能返回空正文，client 会把 null 直接透出来
          out.logTail = (l && l.log) || ''
        }

        const terminal = ['done', 'failed', 'expired', 'rejected', 'canceled']
        if (terminal.includes(job.state)) {
          // 每轮轮询都会走到这里，同一个任务的同一个终态只提醒一次
          const key = `${id}:${job.state}`
          if (!state.notified.has(key)) {
            state.notified.add(key)
            if (state.notified.size > 200) {
              const first = state.notified.values().next().value
              state.notified.delete(first)
            }
            // "没人点允许""被拒""被取消"同样是终态。以前这三种既不通知、
            // 也不在文案里解释，用户会一直等一个早已作废的任务。
            if (job.state === 'done') {
              const what = job.kind === 'build' ? '编译完成' : job.kind === 'provision' ? '环境安装完成' : '任务完成'
              notify(what, `${job.name}`)
            } else if (job.state === 'failed') {
              const what = job.kind === 'build' ? '编译失败' : '任务失败'
              notify(what, `${job.name}：${job.diagSummary || job.error || '退出码 ' + job.exitCode}`)
            } else if (job.state === 'expired') {
              notify('任务已作废', `${job.name}：${job.error || '审批超时，强机上没人点确认'}`)
            } else if (job.state === 'rejected') {
              notify('任务被拒绝', `${job.name}：${job.error || '强机上的人拒绝了这次执行'}`)
            } else {
              notify('任务已取消', `${job.name}`)
            }
          }
        }
        return out
      } catch (err) {
        return { ok: false, error: String(err.message || err) }
      }
    },
    })

  // ---- 9. remote_fetch --------------------------------------------------
  await pushTool(tools, {
    name: 'remote_fetch',
    description:
      '把强机上的产物拉回弱机。渲染产物进 renders/<任务名>/，编译产物（.exe / .apk 等）进 builds/<任务名>/。' +
      '增量下载：已存在且大小一致的文件会跳过。',
    parameters: {
      id: { type: 'string', description: '任务 id，省略用最近那个' },
      destDir: { type: 'string', description: '本地目标目录，省略则按任务类型自动选' },
    },
    output: objectOutput,
    async execute(args) {
      args = args || {}
      if (state.disabled) return { ok: false, error: '远程通道已断开。需要恢复请调用 remote_link(action="connect")' }
      try {
        const id = args.id || state.lastJobId
        if (!id) return { ok: false, error: '没有可拉取的任务 id' }
        const { peer } = await resolvePeer(state, state.pairedHost)
        if (!peer) return { ok: false, error: '没发现强机' }
        const client = makeClient(state, peer)
        const job = await client.job(id)
        const list = await client.files(id)
        if (!Array.isArray(list) || !list.length) {
          return {
            ok: false,
            error:
              job.kind === 'build'
                ? '这个编译任务没有产物。可能构建成功了但产物规则没匹配到文件，看 remote_job 的 warnings'
                : '强机上这个任务还没有产物文件',
          }
        }

        const isBuild = job.kind === 'build' || job.kind === 'provision'
        const baseDir = isBuild ? state.cfg.buildDir : state.cfg.renderDir
        const dest = path.resolve(
          args.destDir || path.join(state.cfg.workspace, baseDir, sanitize(job.name || id)),
        )
        await fs.promises.mkdir(dest, { recursive: true })

        let downloaded = 0
        let skipped = 0
        let unsafe = 0
        let bytes = 0
        const accepted = []
        for (const f of list) {
          if (!f || typeof f.path !== 'string') continue
          const rel = f.path.replace(/\\/g, '/')
          // 服务端理论上不会给出越界路径，但客户端不赌
          if (rel.split('/').includes('..') || path.isAbsolute(rel)) {
            unsafe++
            continue
          }
          const target = path.resolve(dest, rel.split('/').join(path.sep))
          // 必须带分隔符比较，否则 renders/job 会把 renders/job-evil 也算进去
          if (target !== dest && !target.startsWith(dest + path.sep)) {
            unsafe++
            continue
          }
          accepted.push(rel)
          const size = Number(f.size) || 0
          const mtime = Number(f.mtime) || 0
          const st = await fs.promises.stat(target).catch(() => null)
          // 只比大小时，"同名同大小但内容已变"的产物（重新构建最常见的情况）
          // 会被当成已下载而跳过，AI 和用户拿到的是上一次的 exe/apk。
          const sameTime = !mtime || !st || Math.abs(Math.floor(st.mtimeMs / 1000) - mtime) < 2
          if (st && st.size === size && sameTime) {
            skipped++
            continue
          }
          await client.download(id, f.path, target)
          downloaded++
          bytes += size
        }

        // 全是已存在文件时不要弹通知，否则每轮轮询都响一次
        if (downloaded > 0) {
          notify('产物已拉回', `${downloaded} 个新文件，${humanSize(bytes)}`)
        }
        return {
          ok: true,
          jobId: id,
          kind: job.kind,
          destDir: dest,
          totalFiles: list.length,
          downloaded,
          skipped,
          ...(unsafe ? { unsafeSkipped: unsafe } : {}),
          bytes: humanSize(bytes),
          files: accepted.slice(0, 30),
        }
      } catch (err) {
        return { ok: false, error: String(err.message || err) }
      }
    },
    })

  // ---- 10. remote_cancel ------------------------------------------------
  await pushTool(tools, {
    name: 'remote_cancel',
    description: '取消强机上正在跑或等待确认的任务（按进程树终止）。构建卡住时用。',
    parameters: {
      id: { type: 'string', description: '任务 id，省略用最近那个' },
    },
    output: objectOutput,
    async execute(args) {
      args = args || {}
      if (state.disabled) return { ok: false, error: '远程通道已断开。需要恢复请调用 remote_link(action="connect")' }
      try {
        const id = args.id || state.lastJobId
        if (!id) return { ok: false, error: '没有可取消的任务 id' }
        const { peer } = await resolvePeer(state, state.pairedHost)
        if (!peer) return { ok: false, error: '没发现强机' }
        const client = makeClient(state, peer)
        await client.cancel(id)
        return { ok: true, jobId: id, state: 'canceled' }
      } catch (err) {
        return { ok: false, error: String(err.message || err) }
      }
    },
    })

  // 逐个注册：宿主的 register 也可能在二次校验时抛错，
  // 一个坏掉不能让后面 9 个跟着一起消失。
  const registered = []
  for (const t of tools) {
    const name = (t && t.name) || 'unknown'
    try {
      toolsApi.register(t)
      // 只有 register 真的返回了才计入"已注册"。之前是无条件 push，
      // ctx.tools 缺失时会得出"注册了 10 个"的假结论。
      registered.push(t)
      boot(`工具 ${name} 注册成功`)
    } catch (err) {
      const msg = String((err && err.message) || err)
      registrationErrors.push({ name, error: msg })
      bootError(`工具 ${name} 注册被宿主拒绝：${msg}`)
    }
  }

  // 一个都没成功说明插件完全不可用，必须让加载失败，
  // 而不是安静地让用户以为装好了。
  // 一个都没成功就是彻底不可用，无条件失败 —— 不管 errors 里有没有记录。
  // 之前带 `&& registrationErrors.length > 0`，遇到"defineTool 返回空值"
  // 那种不记错的情况会返回空数组而 apply 照样成功。
  if (registered.length === 0) {
    const first = registrationErrors[0]
    throw new Error(
      '没有任何工具注册成功，插件无法工作。' +
        (first ? `第一个错误：${first.name}：${first.error}` : '注册表接受了 0 个定义，但没有给出原因'),
    )
  }

  return registered
}

async function finishStatus(state, peer, list) {
  if (needPair(state)) {
    return {
      ...registrationNotice(),
      online: true,
      paired: false,
      host: peer.host,
      addr: peer.addr,
      discovered: list.map((p) => p.host),
      hint: '发现了强机，但还没配对。请让用户在强机托盘菜单点“生成配对码”，然后把 6 位数字告诉你，调用 remote_link(action="pair", code="...")。',
    }
  }
  const client = makeClient(state, peer)
  let st
  try {
    st = await client.status()
  } catch (err) {
    // /api/status 要在强机上跑几个 PowerShell 采数据，25 秒超时；那台机器
    // 正好在编译、CPU 打满时有可能真的超掉。此时直接抛错会让模型以为
    // "强机不可用"，而实际上它活得好好的、只是采集慢了。
    // 用一个便宜的 /api/health 兜底，至少能回答"在线吗、忙吗"。
    const msg = String((err && err.message) || err)
    let alive = false
    try {
      const h = await client.health()
      alive = !!(h && (h.ok === true || h.app || h.version))
    } catch {
      alive = false
    }
    if (!alive) throw err
    return {
      ...registrationNotice(),
      online: true,
      paired: true,
      host: peer.host,
      addr: peer.addr,
      port: peer.port,
      partial: true,
      statusError: msg,
      reason:
        `强机在线，但详细状态没采到（${msg}）。这通常是因为它正忙于编译、CPU/磁盘吃满，` +
        '采集脚本超时。可以稍等再用 remote_status 重试。',
      discovered: list.map((p) => p.host),
    }
  }
  return {
    ...registrationNotice(),
    ...summarize(st, peer),
    paired: true,
    discovered: list.map((p) => p.host),
  }
}

// Windows 的设备名。用它们建目录会失败或落到设备上（"CON" 是控制台），
// 与强机侧 config.go 的 sanitizeSegment 保持同一套规则。
const RESERVED_NAMES = /^(con|prn|aux|nul|com[1-9]|lpt[1-9])(\..*)?$/i

function sanitize(s) {
  const clean = String(s || 'job').replace(/[\\/:*?"<>|]/g, '_')
  // 按码点截断，别把 emoji 或生僻字切成半个代理对
  let out = Array.from(clean).slice(0, 64).join('')
  // 结尾的点和空格在 Windows 上会被悄悄吃掉，导致同一目录前后名字不一致
  out = out.replace(/[. ]+$/, '')
  if (!out) out = 'job'
  if (RESERVED_NAMES.test(out)) out = '_' + out
  return out
}
