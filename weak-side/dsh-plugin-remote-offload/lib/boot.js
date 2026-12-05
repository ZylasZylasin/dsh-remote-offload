import fs from 'node:fs'
import os from 'node:os'
import path from 'node:path'

/**
 * dsh 的数据目录。
 *
 * 优先级必须是 DSH_HOME 在前：绿色版/非默认安装的用户会用它改位置。
 * 早先这里和 tools.js 都写死 ~/.dsh，一旦用户设了 DSH_HOME，诊断日志就
 * 落在 dsh 根本不看的地方，排查时按文档路径去找只会看到"文件不存在"。
 */
export function dshHome() {
  const env = process.env.DSH_HOME
  if (env && env.trim()) return path.resolve(env.trim())
  return path.join(os.homedir(), '.dsh')
}

/**
 * 启动诊断日志。
 *
 * 为什么需要它：插件的成败全在 dsh 主进程的 stderr 里，而桌面版通常没有
 * 可见的终端，出问题时用户只能看到"工具没出现"这一个现象。把它同时写到
 * 磁盘，排查时可以直接打开看每一步走到哪。
 */
export const bootLogPath = path.join(dshHome(), 'remote-offload-boot.log')

/**
 * 注册状态快照。日志是追加的、越写越长，排查"工具怎么没出现"时用户往往
 * 不知道该翻哪一行。这个文件始终只有一份、始终是最新的：
 *   stage: module-loaded | pending-suspected | apply-started | registered | failed
 * 打开它就能判断卡在四个断点中的哪一个。只写时间和状态，不含令牌。
 */
export const bootStatusPath = path.join(dshHome(), 'remote-offload-status.json')
const MAX_BYTES = 256 * 1024

export function bootStatus(fields) {
  let prev = {}
  try {
    prev = JSON.parse(fs.readFileSync(bootStatusPath, 'utf8'))
  } catch {
    /* 首轮没有文件是正常的 */
  }
  const data = {
    ...prev,
    ...fields,
    at: new Date().toISOString(),
    node: process.version,
    dshHome: dshHome(),
  }
  try {
    fs.mkdirSync(path.dirname(bootStatusPath), { recursive: true })
    const tmp = `${bootStatusPath}.tmp-${process.pid}`
    fs.writeFileSync(tmp, JSON.stringify(data, null, 2), 'utf8')
    fs.renameSync(tmp, bootStatusPath)
  } catch {
    /* 状态文件写不进去不能影响插件加载 */
  }
}

let prepared = false
let warnedWriteFail = false

function prepare() {
  if (prepared) return
  prepared = true
  try {
    fs.mkdirSync(path.dirname(bootLogPath), { recursive: true })
  } catch {
    return
  }
  try {
    const st = fs.statSync(bootLogPath)
    if (st.size <= MAX_BYTES) return
    // 只留后半段。按换行切，别把多字节字符截成半个，否则首行是乱码。
    const raw = fs.readFileSync(bootLogPath, 'utf8')
    let cut = raw.length - Math.floor(MAX_BYTES / 2)
    const nl = raw.indexOf('\n', cut)
    if (nl > 0 && nl < raw.length - 1) cut = nl + 1
    fs.writeFileSync(bootLogPath, raw.slice(cut), 'utf8')
  } catch {
    /* 读不动就算了，继续追加 */
  }
}

function write(line) {
  prepare()
  const text = `[${new Date().toISOString()}] ${line}\n`
  try {
    fs.appendFileSync(bootLogPath, text, 'utf8')
  } catch (err) {
    // 日志写不进去本身就值得说一句，但只报一次，别刷屏
    if (!warnedWriteFail) {
      warnedWriteFail = true
      // eslint-disable-next-line no-console
      console.error(
        `[remote-offload] 诊断日志写入失败（${bootLogPath}）：${
          err && err.message ? err.message : String(err)
        }`,
      )
    }
  }
  return text
}

/** 记一条正常进展，同时打到 stdout。 */
export function boot(msg) {
  const text = write(msg)
  // eslint-disable-next-line no-console
  console.log('[remote-offload]' + text.trimEnd())
}

/** 记一条错误，同时打到 stderr。 */
export function bootError(msg) {
  const text = write('ERROR ' + msg)
  // eslint-disable-next-line no-console
  console.error('[remote-offload]' + text.trimEnd())
}
