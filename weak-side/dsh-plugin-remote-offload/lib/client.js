import fs from 'node:fs'
import path from 'node:path'
import { Readable, Transform } from 'node:stream'
import { pipeline } from 'node:stream/promises'

/**
 * URL 里的主机名。IPv6 字面量必须加方括号，否则 `http://fe80::1:45717`
 * 会被解析成"主机 fe80、端口 ::1:45717"，而且报错完全看不出原因。
 */
function hostPart(addr) {
  const s = String(addr || '')
  return s.includes(':') && !s.startsWith('[') ? `[${s}]` : s
}

/** HTTP 客户端，把强机的 REST 接口包成方法。 */
export class RemoteClient {
  constructor(peer, token) {
    this.peer = peer
    this.token = token
  }

  get baseUrl() {
    return `http://${hostPart(this.peer.addr)}:${this.peer.port}`
  }

  async request(path, { method = 'GET', body, timeout = 20000, raw = false } = {}) {
    const ctrl = new AbortController()
    const timer = setTimeout(() => ctrl.abort(), timeout)
    try {
      const res = await fetch(this.baseUrl + path, {
        method,
        signal: ctrl.signal,
        headers: {
          Authorization: `Bearer ${this.token}`,
          ...(body && !(body instanceof FormData) ? { 'Content-Type': 'application/json' } : {}),
        },
        body: body instanceof FormData ? body : body ? JSON.stringify(body) : undefined,
      })
      if (raw) return res
      const text = await res.text()
      let data = null
      try {
        data = text ? JSON.parse(text) : null
      } catch {
        data = { raw: text }
      }
      if (!res.ok) {
        if (res.status === 401) {
          throw new Error(
            '访问令牌无效（强机可能重装过或换过配置）。请重新配对：让用户在强机托盘点“生成配对码”，' +
              '然后调用 remote_link(action="pair", code="...")',
          )
        }
        const msg = (data && data.error) || `HTTP ${res.status}`
        throw new Error(msg)
      }
      return data
    } catch (err) {
      if (err.name === 'AbortError') throw new Error(`强机响应超时（${timeout}ms）`)
      throw explainNetworkError(err, this.baseUrl)
    } finally {
      clearTimeout(timer)
    }
  }

  health() {
    return this.request('/api/health', { timeout: 4000 })
  }

  status() {
    // 强机要跑 PowerShell 采数据，给足时间
    return this.request('/api/status', { timeout: 25000 })
  }

  submit(payload) {
    return this.request('/api/jobs', { method: 'POST', body: payload, timeout: 30000 })
  }

  job(id) {
    return this.request(`/api/jobs/${encodeURIComponent(id)}`, { timeout: 8000 })
  }

  log(id, tail = 120) {
    return this.request(`/api/jobs/${encodeURIComponent(id)}/log?tail=${tail}`, { timeout: 10000 })
  }

  cancel(id) {
    return this.request(`/api/jobs/${encodeURIComponent(id)}`, { method: 'DELETE', timeout: 10000 })
  }

  files(id) {
    return this.request(`/api/jobs/${encodeURIComponent(id)}/files`, { timeout: 10000 })
  }

  settings(patch) {
    return this.request('/api/settings', { method: 'POST', body: patch, timeout: 8000 })
  }

  /** 探测强机装了哪些编译器。refresh=true 会重新扫一遍，比较慢。 */
  toolchain(refresh = false) {
    return this.request(`/api/toolchain${refresh ? '?refresh=1' : ''}`, { timeout: 60000 })
  }

  /** 让强机识别工程类型并给出构建计划，不执行任何东西。 */
  buildPlan({ dir, target, mode }) {
    return this.request('/api/build/plan', {
      method: 'POST',
      body: { dir, target: target || '', mode: mode || 'debug' },
      timeout: 30000,
    })
  }

  /** 投递安装编译环境的任务。 */
  provision({ components, target, permission }) {
    return this.request('/api/provision', {
      method: 'POST',
      body: { components: components || [], target: target || '', permission: permission || '' },
      timeout: 30000,
    })
  }

  /** 只查安装计划（要装什么、多大），不产生任务。 */
  provisionPlan({ components, target }) {
    const q = new URLSearchParams()
    if (components && components.length) q.set('components', components.join(','))
    if (target) q.set('target', target)
    return this.request(`/api/provision/plan?${q.toString()}`, { timeout: 20000 })
  }

  trust() {
    return this.request('/api/trust', { timeout: 8000 })
  }

  clearTrust(root) {
    const q = root ? `?root=${encodeURIComponent(root)}` : ''
    return this.request(`/api/trust${q}`, { method: 'DELETE', timeout: 8000 })
  }

  /**
   * 下载单个产物文件到本地，流式写入，避免大文件占内存。
   *
   * 超时按"多久没收到数据"算，不按总时长算：一个 3GB 的 apk 在百兆网络上
   * 要跑几分钟到十几分钟，用总时长超时会把正常的大文件传输掐掉；
   * 而真正卡死（对端掉电、Wi-Fi 断开）时又必须尽快失败，否则这次工具调用
   * 会一直挂着，AI 那边只能干等。
   */
  async download(id, relPath, destPath) {
    const ctrl = new AbortController()
    const IDLE_MS = 120000
    let timer = setTimeout(() => ctrl.abort(), IDLE_MS)
    const bump = () => {
      clearTimeout(timer)
      timer = setTimeout(() => ctrl.abort(), IDLE_MS)
    }
    // 响应体累计字节上限，与强机 maxUpload（8GB）保持一致。idle 超时只管
    // "多久没数据"，管不了"一直有数据但无限大"——那会把磁盘写满。
    const MAX_BYTES = 8 * 1024 ** 3
    let received = 0
    let overLimit = false
    const limitError = () => new Error(`下载 ${relPath} 超过大小上限（8GB / ${MAX_BYTES} 字节），已中止`)
    // .part 不能只用固定名字：两个 fetch 并发（同一任务、或同名任务落到同一目录）
    // 会写同一个文件互相截断，rename 还会互相踩。
    const part = `${destPath}.part-${process.pid}-${Math.random().toString(36).slice(2, 8)}`
    try {
      const url = `${this.baseUrl}/api/jobs/${encodeURIComponent(id)}/file?path=${encodeURIComponent(relPath)}`
      const res = await fetch(url, {
        headers: { Authorization: `Bearer ${this.token}` },
        signal: ctrl.signal,
      })
      if (!res.ok) {
        if (res.status === 401) {
          throw new Error('访问令牌无效（强机可能重装过或改过配置）。请重新配对：让用户在强机托盘点“生成配对码”，然后调用 remote_link(action="pair", code="...")')
        }
        throw new Error(`下载失败 HTTP ${res.status}`)
      }
      if (!res.body) throw new Error('响应没有正文')
      await fs.promises.mkdir(path.dirname(destPath), { recursive: true })
      bump()
      // 每收到一块数据就把看门狗往后推一次，同时累计字节数。
      const watchdog = new Transform({
        transform(chunk, _enc, cb) {
          bump()
          received += chunk.length
          if (received > MAX_BYTES) {
            // 立刻掐断网络传输，别再往磁盘灌；pipeline 会带着这个错误失败，
            // catch 里会删掉半成品 .part。
            overLimit = true
            ctrl.abort()
            cb(limitError())
            return
          }
          cb(null, chunk)
        },
      })
      // 先写 .part 再改名：传输中断时不会留下一个大小"看起来正常"的残文件
      await pipeline(Readable.fromWeb(res.body), watchdog, fs.createWriteStream(part))
      await fs.promises.rename(part, destPath)
      return true
    } catch (err) {
      // 已有的清理：失败时删掉未完成的 .part（成功时已 rename，不会残留）。
      await fs.promises.rm(part, { force: true }).catch(() => {})
      if (overLimit) throw limitError()
      if (err && err.name === 'AbortError') {
        throw new Error(
          `下载 ${relPath} 卡住了：超过 ${IDLE_MS / 1000} 秒没收到新数据。` +
            '强机可能断网、休眠，或文件正在被占用',
        )
      }
      throw err
    } finally {
      clearTimeout(timer)
    }
  }

  /**
   * 上传工程压缩包。
   *
   * 以前是把整个 zip 读进内存再包成 Blob：工程上限 8GB，真到那个量级
   * 会直接把 dsh 进程 OOM 掉。Node 19.8+ 有 openAsBlob，可以让 undici
   * 直接从文件流式发送。
   */
  async upload(name, zipPath) {
    const blob = await fileAsBlob(zipPath)
    const form = new FormData()
    form.append('name', name)
    form.append('archive', blob, `${name}.zip`)
    // 超时按包体积估算，不能拍死一个总时长：8GB 上限的工程在慢链路上
    // 跑一个多小时很正常，固定 1 小时会在传输到一半时把它掐掉。
    // 按 5 秒/MB（约 200KB/s 的保守下限）估，另给 10 分钟基础开销。
    let size = 0
    try {
      size = (await fs.promises.stat(zipPath)).size
    } catch {}
    const estMs = 10 * 60 * 1000 + Math.ceil(size / (1024 * 1024)) * 5000
    return this.request('/api/sync', {
      method: 'POST',
      body: form,
      timeout: estMs,
    })
  }
}

async function fileAsBlob(p) {
  const opener = (fs.promises && fs.promises.openAsBlob) || fs.openAsBlob
  if (typeof opener === 'function') {
    try {
      return await opener(p, { type: 'application/zip' })
    } catch {
      /* 文件系统不支持 openAsBlob 时退回读内存 */
    }
  }

  // 没有流式能力时只能整个读进内存。8GB 的工程会直接把这台机器上的 dsh
  // 撑死，而且换来的报错只是一句 "JavaScript heap out of memory"。
  const st = await fs.promises.stat(p).catch(() => null)
  if (st && st.size > 512 * 1024 * 1024) {
    const mb = Math.round(st.size / 1024 / 1024)
    throw new Error(
      `工程压缩后 ${mb}MB，当前 Node（${process.version}）没有流式上传能力（openAsBlob 需要 19.8 以上），` +
        '直接读进内存会耗尽内存。请升级 dsh 的 Node 运行时，或先把工程精简到 512MB 以内。',
    )
  }
  const buf = await fs.promises.readFile(p)
  return new Blob([buf], { type: 'application/zip' })
}

/** 无令牌的配对请求。 */
export async function requestPair(peer, code) {
  const url = `http://${hostPart(peer.addr)}:${peer.port}/api/pair`
  const ctrl = new AbortController()
  const timer = setTimeout(() => ctrl.abort(), 8000)
  try {
    const res = await fetch(url, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ code }),
      signal: ctrl.signal,
    })
    const txt = await res.text()
    let data = null
    try {
      data = txt ? JSON.parse(txt) : null
    } catch {
      // 端口上跑的可能不是 dsh-remote，返回了 HTML 或纯文本
      throw new Error(`配对失败：强机返回了非 JSON 响应（HTTP ${res.status}），确认地址和端口对不对`)
    }
    if (!res.ok) throw new Error((data && data.error) || `HTTP ${res.status}`)
    return data
  } catch (err) {
    // AbortError 的原始 message 是 "This operation was aborted"，直接转给
    // 模型它只会照着念一遍，用户完全不知道发生了什么。
    if (err && err.name === 'AbortError') {
      throw new Error(`配对超时（8 秒）：${hostPart(peer.addr)}:${peer.port} 没有响应，确认强机在线且防火墙放行`)
    }
    throw explainNetworkError(err, `http://${hostPart(peer.addr)}:${peer.port}`)
  } finally {
    clearTimeout(timer)
  }
}

/**
 * 把 undici 的 "fetch failed" 翻成能照着做的中文。
 *
 * 原始错误只有一个 TypeError: fetch failed，模型只能照着念，用户完全
 * 不知道是"强机没开"、"端口不对"还是"防火墙拦了"。
 */
export function explainNetworkError(err, baseUrl) {
  if (!err || err.name === 'AbortError') return err
  const code = (err.cause && err.cause.code) || err.code || ''
  const where = baseUrl || '强机'
  switch (code) {
    case 'ECONNREFUSED':
      return new Error(
        `${where} 拒绝了连接：那台机器上 dsh-remote 可能没启动，或者端口不对。` +
          '让用户确认托盘里有 dsh-remote 图标（可能在任务栏的「^」里）',
      )
    case 'ETIMEDOUT':
    case 'UND_ERR_CONNECT_TIMEOUT':
      return new Error(
        `${where} 连接超时：两台机器可能不在同一网段，或者 Windows 防火墙拦了 TCP。` +
          '在强机上放行 dsh-remote.exe，或先 ping 一下对方',
      )
    case 'EHOSTUNREACH':
    case 'ENETUNREACH':
      return new Error(`${where} 不可达：网线/Wi-Fi 断了，或者强机正在睡眠。`)
    case 'ENOTFOUND':
      return new Error(`${where} 这个主机名解析不出来：填 IP 地址试试，或者检查主机名有没有拼错`)
    case 'ECONNRESET':
      return new Error(`${where} 主动断开了连接：强机可能刚被关闭，或者中途休眠了`)
    case 'EPIPE':
      return new Error(`${where} 连接被对端关闭（传输中途断开）`)
  }
  return err
}
