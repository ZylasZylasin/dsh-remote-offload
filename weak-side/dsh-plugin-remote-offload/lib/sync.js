import { execFile } from 'node:child_process'
import { promisify } from 'node:util'
import fs from 'node:fs'
import os from 'node:os'
import path from 'node:path'

const execFileAsync = promisify(execFile)

/**
 * 同步时要排除的目录。这些要么是构建产物、要么是本地缓存：
 * 传过去既浪费带宽，还可能覆盖强机自己的缓存。
 * 与强机侧 build.go 里的 syncExcludes 保持一致。
 */
export const DEFAULT_EXCLUDES = [
  '.git',
  '.idea',
  '.vs',
  '.gradle',
  '.dart_tool',
  'node_modules',
  'build',
  'dist',
  'target',
  'obj',
  'bin',
  '__pycache__',
  '.venv',
  'venv',
  '.next',
  '.nuxt',
  'out',
]

/** 产物目录下的这些文件也排除，避免把上一次的产物带过去。 */
const EXCLUDE_FILE_GLOBS = ['*.apk', '*.aab', '*.msi', '*.appx', '*.ipa']

/** 检查文件头是不是真的 zip（PK\x03\x04）。
 *  GNU tar 不支持 zip，它会让 -a 失效，输出一个叫 .zip 的 tar 文件；
 *  不校验的话会传过去一个强机解不开的包。 */
async function isZipFile(p) {
  let fh
  try {
    fh = await fs.promises.open(p, 'r')
    const buf = Buffer.alloc(4)
    const { bytesRead } = await fh.read(buf, 0, 4, 0)
    return bytesRead === 4 && buf[0] === 0x50 && buf[1] === 0x4b
  } catch {
    return false
  } finally {
    if (fh) await fh.close().catch(() => {})
  }
}

/**
 * 收紧临时 zip 的权限：打包出来的源码包默认 ACL 太宽，同机其它用户也能读。
 * Windows 上 chmod 的限制较多（靠 ACL），但语义正确且无副作用；某些平台
 * 不支持时直接跳过，不能影响打包主流程。
 */
async function restrictZipMode(p) {
  try {
    await fs.promises.chmod(p, 0o600)
  } catch {}
}

/**
 * 把工程目录打成 zip。
 * 优先用 Windows 自带的 bsdtar（支持 --exclude，快），
 * 退回 zip 命令，最后才用 PowerShell 的 Compress-Archive（无法排除，会提示）。
 */
export async function packDirectory(dir, opts = {}) {
  const abs = path.resolve(dir)
  const st = await fs.promises.stat(abs).catch(() => null)
  if (!st || !st.isDirectory()) {
    throw new Error(`工程目录不存在：${abs}`)
  }
  const excludes = opts.exclude || DEFAULT_EXCLUDES
  // 带 pid 和随机后缀：同一毫秒内并行同步两个工程时，固定时间戳会撞名，
  // 后一个把前一个的包覆盖掉，传过去的就是别人的代码。
  const out = path.join(
    os.tmpdir(),
    `dsh-sync-${Date.now()}-${process.pid}-${Math.random().toString(36).slice(2, 8)}.zip`,
  )

  const args = ['-a', '-c', '-f', out, '-C', abs]
  for (const e of excludes) {
    // bsdtar 的 --exclude 匹配完整相对路径，所以顶层和任意层级都要写
    args.push(`--exclude=${e}`)
    args.push(`--exclude=*/${e}`)
  }
  for (const g of EXCLUDE_FILE_GLOBS) {
    args.push(`--exclude=${g}`)
    args.push(`--exclude=*/${g}`)
  }
  args.push('.')

  try {
    await execFileAsync('tar', args, {
      windowsHide: true,
      maxBuffer: 64 * 1024 * 1024,
      // 被杀毒软件锁住的文件、网络盘上的工程都会让 tar 卡死；
      // 没有上限时 remote_sync 永远不返回，AI 那边只能一直等。
      timeout: 30 * 60 * 1000,
    })
    if (await isZipFile(out)) {
      await restrictZipMode(out)
      return { zipPath: out, method: 'tar', excluded: excludes }
    }
    // tar 跑成功了但产出的不是 zip（GNU tar 会忽略 -a），丢掉换别的办法
    await fs.promises.rm(out, { force: true }).catch(() => {})
  } catch {
    await fs.promises.rm(out, { force: true }).catch(() => {})
  }

  // 第二选择：zip 命令。Windows 上一般没有，但有些环境装了；Linux/Unix 上普遍有。
  try {
    const zipArgs = [
      '-r',
      '-q',
      out,
      '.',
      '-x',
      ...excludes.flatMap((e) => [e, `${e}/*`, `*/${e}`, `*/${e}/*`]),
      ...EXCLUDE_FILE_GLOBS.flatMap((g) => [g, `*/${g}`]),
    ]
    await execFileAsync('zip', zipArgs, {
      cwd: abs,
      windowsHide: true,
      maxBuffer: 64 * 1024 * 1024,
      timeout: 30 * 60 * 1000,
    })
    if (await isZipFile(out)) {
      await restrictZipMode(out)
      return { zipPath: out, method: 'zip', excluded: excludes }
    }
    await fs.promises.rm(out, { force: true }).catch(() => {})
  } catch {
    await fs.promises.rm(out, { force: true }).catch(() => {})
  }

  // 最后退路：Compress-Archive。它不支持排除，工程大的时候会很慢很占带宽。
  const esc = (s) => String(s).replace(/'/g, "''")
  const ps = `Compress-Archive -Path '${esc(abs)}\\*' -DestinationPath '${esc(out)}' -Force`
  try {
    await execFileAsync('powershell', ['-NoProfile', '-NonInteractive', '-Command', ps], {
      windowsHide: true,
      maxBuffer: 64 * 1024 * 1024,
      // Compress-Archive 对大工程可能要几分钟，但不能无限等：
      // 卡住时至少要让调用方拿到一个"打包超时"，而不是永远挂着。
      timeout: 30 * 60 * 1000,
    })
  } catch (err) {
    // 半成品 zip 必须删掉：它会被当成"打包成功"传给强机
    await fs.promises.rm(out, { force: true }).catch(() => {})
    const msg = err && err.message ? err.message : String(err)
    throw new Error(`打包失败（Compress-Archive 出错）：${msg}`)
  }
  if (!(await isZipFile(out))) {
    await fs.promises.rm(out, { force: true }).catch(() => {})
    throw new Error(
      '打包失败：tar、zip、Compress-Archive 都没能生成有效的 zip。' +
        '请确认系统是 Windows 10 1803 以上（自带 tar.exe），或者在本机装一个 zip 命令。',
    )
  }
  await restrictZipMode(out)
  return {
    zipPath: out,
    method: 'compressed-archive',
    excluded: [],
    warning:
      `tar 和 zip 都不可用，退回到 Compress-Archive：无法排除 ${excludes.join('/')} 这些目录，` +
      '如果工程很大，同步会慢很多。另外它不会打包隐藏文件（.env、.npmrc、.gitignore 等），' +
      '工程里靠这些文件配置的行为在强机上会不一样',
  }
}

/** 目录大小（字节），用于提前提示用户别把 20GB 的工程整个推过去。 */
export async function dirSize(dir, opts = {}) {
  const excludes = new Set(opts.exclude || DEFAULT_EXCLUDES)
  let total = 0
  const stack = [path.resolve(dir)]
  while (stack.length) {
    const cur = stack.pop()
    let entries = []
    try {
      entries = await fs.promises.readdir(cur, { withFileTypes: true })
    } catch {
      continue
    }
    for (const e of entries) {
      if (excludes.has(e.name)) continue
      const p = path.join(cur, e.name)
      if (e.isDirectory()) {
        stack.push(p)
      } else if (e.isFile()) {
        const s = await fs.promises.stat(p).catch(() => null)
        if (s) total += s.size
      }
    }
  }
  return total
}

/**
 * 把签名材料放进工程的 .dsh-signing/ 目录，随工程一起同步过去。
 * 强机收到后会据此生成 keystore.properties。
 * 密码只在这里落地一次，不进命令、不进日志。
 *
 * 两个坑必须处理：
 *  1. 用户的工程里本来就可能有 .dsh-signing/（他自己存签名材料的目录），
 *     清理时整个 rm -rf 会把他的文件删掉 —— 那是不可恢复的数据丢失。
 *  2. 同一工程并发构建时，A 的清理会删掉 B 正在打包的材料。
 * 所以这里只记录"本次新增了哪些文件"，清理时只删这些；目录不是我们建的就不删。
 */
export async function stageSigningFiles(dir, signing) {
  if (!signing || !signing.keystorePath) return null
  const abs = path.resolve(dir)
  const stage = path.join(abs, '.dsh-signing')

  // 相对路径先按工程目录解析。按 dsh 进程的 cwd 去找，用户写的
  // `app/keystore.jks` 必然找不到，报出来的绝对路径还完全不相干。
  let src = String(signing.keystorePath)
  if (!path.isAbsolute(src)) {
    const inProject = path.resolve(abs, src)
    const st = await fs.promises.stat(inProject).catch(() => null)
    src = st && st.isFile() ? inProject : path.resolve(src)
  } else {
    src = path.resolve(src)
  }

  let existed = false
  try {
    const st = await fs.promises.stat(stage)
    existed = st.isDirectory()
  } catch {}

  const added = []
  // 被我们覆盖过的用户原文件（signing.json、同名 keystore），清理时要还原。
  // 统一成数组：data 是 string 或 Buffer，writeFile 两种都接受。
  const backups = []
  try {
    await fs.promises.mkdir(stage, { recursive: true })

    const st = await fs.promises.stat(src).catch(() => null)
    if (!st || !st.isFile()) {
      throw new Error(
        `找不到 keystore 文件：${src}` +
          (path.isAbsolute(String(signing.keystorePath)) ? '' : `（相对路径以工程目录 ${abs} 为基准）`),
      )
    }
    const name = path.basename(src)
    const dst = path.join(stage, name)
    // 目标位置可能有用户自己的同名文件（他在 .dsh-signing 里存过同名 keystore）。
    // copyFile 会直接覆盖，清理时 added 又会把它删掉 —— 不可恢复的数据丢失。
    // 先备份内容，清理时还原；这种情况 dst 不进 added（不是我们新增的）。
    const oldDst = await fs.promises.readFile(dst).catch(() => null)
    if (oldDst !== null) {
      backups.push({ path: dst, data: oldDst })
    } else {
      added.push(dst)
    }
    await fs.promises.copyFile(src, dst)

    // storeType 必须跟 keystore 的实际格式一致：JKS 的密钥库写成 PKCS12，
    // Gradle 会报"密码错误/格式不正确"，而错误来自构建日志，很难归因到插件。
    const ext = path.extname(src).toLowerCase()
    const storeType = signing.storeType || (ext === '.jks' ? 'JKS' : 'PKCS12')

    const meta = {
      keystore: name,
      alias: signing.alias || '',
      storePassword: signing.storePassword || '',
      keyPassword: signing.keyPassword || signing.storePassword || '',
      storeType,
    }
    const metaPath = path.join(stage, 'signing.json')
    // 用户原本就有一份 signing.json 的话，先记下来，清理时还原
    const old = await fs.promises.readFile(metaPath, 'utf8').catch(() => null)
    if (old !== null) {
      backups.push({ path: metaPath, data: old })
    } else {
      added.push(metaPath)
    }
    // 里面有明文密码，权限收窄（Windows 上 mode 无效，靠 ACL，见 tools.js）
    await fs.promises.writeFile(metaPath, JSON.stringify(meta, null, 2), { encoding: 'utf8', mode: 0o600 })

    return { stage, added, createdDir: !existed, backups }
  } catch (err) {
    // 这一支里可能有已经复制过去的 keystore 和明文密码。失败时必须自己
    // 收拾干净 —— 调用方拿不到 stage 路径，也没法替我们清理。
    for (const f of added) await fs.promises.rm(f, { force: true }).catch(() => {})
    // 用户原本的 signing.json / 同名 keystore 已经被我们覆盖，必须还原：
    // 不还原等于既弄丢了他的配置，又把明文密码留在他工程目录里。
    for (const b of backups) {
      await fs.promises.writeFile(b.path, b.data).catch(() => {})
    }
    if (!existed) await fs.promises.rm(stage, { recursive: true, force: true }).catch(() => {})
    throw err
  }
}

/**
 * 同步完把本次放进去的签名材料删掉。
 * 传 staged 时只删本次新增的文件，用户自己的东西一律不动。
 */
export async function cleanupSigningFiles(dir, staged) {
  const stage = path.join(path.resolve(dir), '.dsh-signing')
  if (staged && Array.isArray(staged.added)) {
    for (const f of staged.added) {
      await fs.promises.rm(f, { force: true }).catch(() => {})
    }
    // backup（旧字段，单文件）与 backups（新字段，数组）都兼容
    const list = Array.isArray(staged.backups)
      ? staged.backups
      : staged.backup && staged.backup.path
        ? [staged.backup]
        : []
    for (const b of list) {
      if (b && b.path) await fs.promises.writeFile(b.path, b.data).catch(() => {})
    }
    if (staged.createdDir) {
      // 只在自己建的空目录上 rmdir，非空会失败并保留下来
      await fs.promises.rmdir(stage).catch(() => {})
    }
    return
  }
  // 兜底：老调用方式拿不到 staged，只能整体删（会连用户自己的目录一起删）
  await fs.promises.rm(stage, { recursive: true, force: true }).catch(() => {})
}

export function humanSize(bytes) {
  const units = ['B', 'KB', 'MB', 'GB', 'TB']
  let v = Number(bytes) || 0
  let i = 0
  while (v >= 1024 && i < units.length - 1) {
    v /= 1024
    i++
  }
  return `${v.toFixed(v >= 10 || i === 0 ? 0 : 1)}${units[i]}`
}
