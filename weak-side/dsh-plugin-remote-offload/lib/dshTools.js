import fs from 'node:fs'
import os from 'node:os'
import path from 'node:path'
import { createRequire } from 'node:module'
import { pathToFileURL, fileURLToPath } from 'node:url'
import { dshHome } from './boot.js'

/**
 * 定位 @deepseek-ai/dsh-tools。
 *
 * 为什么不能只写一句 `import('@deepseek-ai/dsh-tools')`：Node 从**模块的真实路径**
 * 往上找 node_modules。插件装在 `D:\tools\dsh-plugin\...`、再用目录联接挂进 profile 时，
 * 真实路径在 E 盘，往上全是空的，解析必然失败。而 dsh-tools 只存在于 dsh 自己的
 * 安装目录或 profile 的 pnpm 仓库里。
 *
 * 早先这里失败后会「降级成恒等函数」，把裸对象直接交给 ctx.tools.register ——
 * 宿主校验不过，于是报出一堆看似"schema 不合法"的错误，真正的病因被藏住了。
 * 现在按 ctx → 常规解析 → 多根扫描 的顺序找，找不到就把试过的路径全列出来。
 */
const PKG = '@deepseek-ai/dsh-tools'
const PKG_SEGMENTS = PKG.split('/') // ['@deepseek-ai', 'dsh-tools']

// 插件自己的根目录。如果解析结果落在这里，说明插件目录里带了第二份
// dsh-tools —— 它的 defineTool 打的是另一套内部标记，宿主可能不认。
const SELF_ROOT = path.dirname(path.dirname(fileURLToPath(import.meta.url)))

function insideSelf(p) {
  const rel = path.relative(SELF_ROOT, p)
  return !!rel && !rel.startsWith('..') && !path.isAbsolute(rel)
}

function exists(p) {
  try {
    fs.statSync(p)
    return true
  } catch {
    return false
  }
}

/**
 * cwd 是否看起来属于 dsh 自己的安装/数据目录。
 *
 * 绝不能无条件把 cwd 当搜索起点：用户可能在任意（不受信任的）仓库目录里启动
 * dsh，仓库自带的 node_modules/@deepseek-ai/dsh-tools 一旦被 import() 就会在
 * dsh 进程内执行 —— 这是供应链攻击面。只有路径里带明确的 dsh 标记
 * （.dsh / deepseek / dsh，大小写不敏感）才认为它是可信的 dsh 目录。
 */
function cwdTrusted() {
  return /\.dsh|deepseek|dsh/i.test(process.cwd())
}

/** 读 package.json 算出真正的入口文件。 */
function entryOf(pkgDir) {
  const manifest = path.join(pkgDir, 'package.json')
  if (!exists(manifest)) return ''

  let meta
  try {
    meta = JSON.parse(fs.readFileSync(manifest, 'utf8'))
  } catch {
    return ''
  }

  const pickFromExports = (exp) => {
    if (typeof exp === 'string') return exp
    if (!exp || typeof exp !== 'object') return ''
    const dot = exp['.'] !== undefined ? exp['.'] : exp
    if (typeof dot === 'string') return dot
    if (dot && typeof dot === 'object') {
      for (const key of ['import', 'node', 'module', 'default']) {
        if (typeof dot[key] === 'string') return dot[key]
      }
    }
    return ''
  }

  const rel =
    pickFromExports(meta.exports) ||
    (typeof meta.module === 'string' ? meta.module : '') ||
    (typeof meta.main === 'string' ? meta.main : '') ||
    'index.js'

  return path.join(pkgDir, rel)
}

/** dsh 的数据目录候选。 */
function homeDirs() {
  const homes = [dshHome()]
  // 旧版本用过另一个目录名，装上过的话依赖可能还躺在那里
  const legacy = path.join(os.homedir(), '.deepseek-harness')
  if (!homes.includes(legacy)) homes.push(legacy)
  return homes
}

/**
 * 用 createRequire 从 dsh 自己的位置解析。
 *
 * 这条路比手工爬目录准：Node 的 CJS 解析会处理 exports 映射、pnpm 链接和
 * Electron 的 asar 补丁。只要给对起点文件，它就能找到宿主真正的依赖树。
 */
function requireRoots() {
  const roots = []
  const add = (p) => {
    if (p) roots.push(p)
  }

  // dsh 的入口脚本 / 工作目录 / 可执行文件旁边
  add(process.argv[1])
  // cwd 只有确认是 dsh 目录时才纳入，否则不受信任仓库里的同名包会被解析执行。
  if (cwdTrusted()) add(path.join(process.cwd(), '__dsh_resolve__.js'))

  const exeDir = path.dirname(process.execPath)
  add(path.join(exeDir, '__dsh_resolve__.js'))
  // Electron 打包后的典型布局
  for (const sub of ['resources/app.asar.unpacked', 'resources/app', 'resources/app.asar', 'resources', 'app']) {
    add(path.join(exeDir, sub, '__dsh_resolve__.js'))
  }

  // 各 profile
  for (const home of homeDirs()) {
    let names = []
    try {
      names = fs.readdirSync(path.join(home, 'profiles'))
    } catch {}
    for (const n of names) {
      add(path.join(home, 'profiles', n, 'package.json'))
    }
    add(path.join(home, 'package.json'))
  }

  return roots.filter(Boolean)
}

/** 从 createRequire 解析出来的路径加载。 */
async function loadFromRequireRoots() {
  const tried = []
  for (const root of requireRoots()) {
    let resolved = ''
    try {
      resolved = createRequire(root).resolve(PKG)
    } catch {
      // 这个根下面没有这个包，属于正常情况，不必记录
      continue
    }

    // 先按 ESM 加载；asar 内的文件只有 require 能读（Electron 给 fs 打过补丁），
    // 所以 import 失败时回退到 CJS。
    let mod = null
    try {
      mod = await import(pathToFileURL(resolved).href)
    } catch {
      try {
        mod = createRequire(root)(PKG)
      } catch (err) {
        tried.push(`${resolved}（加载失败：${err && err.message ? err.message : err}）`)
        continue
      }
    }

    const fn =
      (mod && mod.defineTool) ||
      (mod && mod.default && mod.default.defineTool) ||
      null
    if (typeof fn === 'function') return { fn, via: resolved }
    tried.push(`${resolved}（没有 defineTool 导出）`)
  }
  return { fn: null, tried }
}

/** 收集所有可能的包目录。 */
function candidateDirs() {
  const out = []
  const seen = new Set()
  const add = (p) => {
    if (!p) return
    const norm = path.normalize(p)
    if (seen.has(norm)) return
    seen.add(norm)
    out.push(norm)
  }

  // 从给定目录逐级向上，假设每级下面有 node_modules
  const climb = (start) => {
    if (!start) return
    let dir = start
    for (let i = 0; i < 8; i++) {
      add(path.join(dir, 'node_modules', ...PKG_SEGMENTS))
      const up = path.dirname(dir)
      if (up === dir) break
      dir = up
    }
  }

  try {
    climb(path.dirname(fileURLToPath(import.meta.url))) // 插件自己（通常没用，聊胜于无）
  } catch {}
  if (process.argv[1]) climb(path.dirname(process.argv[1])) // dsh 入口脚本
  // 同上：cwd 只在它本身是 dsh 目录时才往上爬，杜绝任意仓库目录的自带包被执行。
  // dsh 入口 / 可执行文件 / $DSH_HOME profiles 这些可信起点保持不变。
  if (cwdTrusted()) climb(process.cwd())
  climb(path.dirname(process.execPath))

  // Electron 打包后的布局：依赖可能在 asar 旁边解包出来
  const exeDir = path.dirname(process.execPath)
  for (const sub of ['resources/app.asar.unpacked', 'resources/app', 'resources/app.asar', 'resources']) {
    add(path.join(exeDir, sub, 'node_modules', ...PKG_SEGMENTS))
  }

  // $DSH_HOME 与 ~/.dsh 下的各 profile
  for (const home of homeDirs()) {
    // 有些安装形态会直接把依赖放在 $DSH_HOME/node_modules 下，
    // 这一步不能因为"没有 profiles 目录"被跳过（早先的 continue 就漏了它）。
    add(path.join(home, 'node_modules', ...PKG_SEGMENTS))

    const profilesRoot = path.join(home, 'profiles')
    let profiles = []
    try {
      profiles = fs.readdirSync(profilesRoot)
    } catch {
      continue
    }
    for (const name of profiles) {
      const profileDir = path.join(profilesRoot, name)
      const nm = path.join(profileDir, 'node_modules')
      add(path.join(nm, ...PKG_SEGMENTS))

      // pnpm 默认不提升，包躺在 node_modules/.pnpm/<name>@<ver>/node_modules/<name>
      let entries = []
      try {
        entries = fs.readdirSync(path.join(nm, '.pnpm'))
      } catch {}
      for (const e of entries) {
        if (e.startsWith('@deepseek-ai+dsh-tools@')) {
          add(path.join(nm, '.pnpm', e, 'node_modules', ...PKG_SEGMENTS))
        }
      }
    }
  }

  return out
}

let cached = null

/** 依赖恢复 / 热重载时丢弃上一次解析出的旧定义。 */
export function resetDefineToolCache() {
  cached = null
}

/**
 * @param {any} ctx 宿主上下文，可能已经把 defineTool 挂在自己身上
 * @returns {Promise<{fn: Function, via: string}>}
 */
export async function resolveDefineTool(ctx) {
  // 1) 宿主直接给的优先，而且必须在缓存之前：之前 cached 排在这一步前面，
  //    重载后新 ctx 明明提供了 defineTool，却还在用上一轮从包里解析出的旧函数。
  //    旧函数打的内部标记跟新注册表对不上时，10 个工具会全被"unsupported
  //    JSON schema"拒绝 —— 现象正是 profile 里看得到插件、工具一个都没有。
  //    这条也不缓存：ctx 换了以后旧方法可能已经随旧 fiber 一起失效。
  let ctxDefineTool = null
  let ctxToolsDefineTool = null
  try {
    ctxDefineTool = ctx && ctx.defineTool
  } catch {}
  try {
    ctxToolsDefineTool = ctx && ctx.tools && ctx.tools.defineTool
  } catch {}
  const fromCtx = [
    ['ctx.defineTool', ctxDefineTool],
    ['ctx.tools.defineTool', ctxToolsDefineTool],
  ].find(([, fn]) => typeof fn === 'function')
  if (fromCtx) {
    return { fn: fromCtx[1], via: fromCtx[0] }
  }

  // 2) 同一进程内重复 apply：包路径解析结果可以复用。
  if (cached) return cached

  // 2) 常规解析。这里先 resolve 出真实路径再判断：插件目录如果自带一份
  //    node_modules，裸 import 会优先绑到它，那就是"第二份 dsh-tools"。
  let bareErr = ''
  try {
    const resolved = createRequire(import.meta.url).resolve(PKG)
    if (!insideSelf(resolved)) {
      const mod = await import(pathToFileURL(resolved).href)
      const fn = mod.defineTool || (mod.default && mod.default.defineTool)
      if (typeof fn === 'function') {
        cached = { fn, via: resolved }
        return cached
      }
      bareErr = `${resolved} 里没有 defineTool 导出`
    } else {
      bareErr = `解析到插件自带的副本（${resolved}），已跳过`
    }
  } catch (err) {
    bareErr = `import(${PKG}) 失败：${err && err.message ? err.message : err}`
  }

  // 3) 用 dsh 自己的解析起点找（能正确处理 exports / pnpm / asar）
  const viaRequire = await loadFromRequireRoots()
  if (viaRequire.fn) {
    cached = { fn: viaRequire.fn, via: viaRequire.via }
    return cached
  }

  // 4) 手工扫描已知布局
  const tried = [...(viaRequire.tried || [])]
  if (bareErr) tried.unshift(bareErr)
  for (const dir of candidateDirs()) {
    const entry = entryOf(dir)
    if (!entry || !exists(entry)) {
      tried.push(dir)
      continue
    }
    try {
      const mod = await import(pathToFileURL(entry).href)
      const fn = mod.defineTool || (mod.default && mod.default.defineTool)
      if (typeof fn === 'function') {
        cached = { fn, via: entry }
        return cached
      }
      tried.push(`${dir}（入口 ${entry} 里没有 defineTool 导出）`)
    } catch (err) {
      tried.push(`${dir}（加载失败：${err && err.message ? err.message : err}）`)
    }
  }

  const list = tried.slice(0, 8).map((x) => `  - ${x}`).join('\n')
  throw new Error(
    `找不到 ${PKG}。它由 DSH 宿主提供，插件自己不应该带副本。\n` +
      `已尝试的位置：\n${list}${tried.length > 8 ? `\n  …另有 ${tried.length - 8} 处` : ''}\n` +
      '如果 dsh 是绿色版/装在非默认目录，请设置环境变量 DSH_HOME 指向 dsh 的数据目录后重启；' +
      '或者改用 `dsh plugin --profile <名字> add <插件目录>` 安装，让 pnpm 处理依赖链接。',
  )
}
