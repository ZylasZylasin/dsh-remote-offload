import crypto from 'node:crypto'
import dgram from 'node:dgram'
import net from 'node:net'
import os from 'node:os'

const BEACON_APP = 'dsh-remote'
const PEER_TTL_MS = 15000

// HMAC 域分隔：广播签名和挑战应答各用固定前缀，和强机
// discovery.go 的 sigDomainBeacon / sigDomainVerify 一一对应。
// 少了它，强机上无鉴权的 /api/verify 就成了广播签名预言机——
// 把 nonce 填成 "host|port|ts" 就能换出一条能过验签的广播。
const SIG_DOMAIN_BEACON = 'dsh-beacon-v2|'
const SIG_DOMAIN_VERIFY = 'dsh-verify-v2|'

/** URL 里的主机名。IPv6 字面量必须加方括号，否则 fetch 会解析错。 */
function hostPart(addr) {
  const s = String(addr || '')
  return s.includes(':') && !s.startsWith('[') ? `[${s}]` : s
}

/**
 * Discovery 同时用三种方式找强机：
 *   1. 监听强机每 3 秒发一次 UDP 广播（最快，通常 3 秒内发现）
 *   2. 扫本网段端口（广播被 AP 隔离拦掉时兜底）
 *   3. 用户手填的静态地址（最后一道保险）
 */
export class Discovery {
  constructor(opts = {}) {
    this.udpPort = opts.udpPort || 45718
    this.httpPort = opts.httpPort || 45717
    this.staticPeers = (opts.staticPeers || []).filter(Boolean)
    // 取当前令牌的回调。广播是明文 UDP，同网段任何人都能伪造一条
    // "我是你那台强机"；带上用令牌算的 HMAC 才能识别出来。
    this.getToken = typeof opts.getToken === 'function' ? opts.getToken : () => ''
    this.peers = new Map()
    this.sock = null
    this.timer = null
    this.lastScan = 0
    this.scanInFlight = null
    // 被签名校验挡下来的广播。用户看到的现象是"一台强机都发现不了"，
    // 而真实原因是弱机上存的令牌和强机现在的不一样（重装过 / 删过配置）。
    // 不把这件事说出来，他只能一直查网络。
    this.lastRejected = null
    this.rejectedCount = 0
  }

  start(opts = {}) {
    if (this.sock) return

    // 上一次 start 可能失败在 bind 上，timer 却已经建好了。不清掉的话
    // stop() 只能停掉新那个，旧的 interval 永远在跑。
    if (this.timer) {
      clearInterval(this.timer)
      this.timer = null
    }

    // 用户手填的地址先塞进表里，即使广播和扫描都失败也能用
    for (const raw of this.staticPeers) {
      // 用户很可能直接从浏览器地址栏复制 "http://192.168.1.5:45717" 粘进来，
      // 不剥协议头的话整串会被当成主机名，这条静态地址永远连不上。
      const s = String(raw).trim().replace(/^https?:\/\//i, '').replace(/\/+$/, '')
      if (!s) continue
      // 支持 [::1]:45717 这种 IPv6 写法：冒号在地址里出现不止一次，
      // 必须从最后一个冒号切，否则 addr 会变成 "["
      let addr = s
      let portStr = ''
      const cut = s.lastIndexOf(':')
      if (cut > 0 && !s.startsWith('[')) {
        // 裸 IPv6（含多个冒号、不带方括号）当整体地址，端口用默认值
        if (s.indexOf(':') === cut) {
          addr = s.slice(0, cut)
          portStr = s.slice(cut + 1)
        }
      } else if (s.startsWith('[')) {
        const close = s.indexOf(']')
        if (close > 0) {
          addr = s.slice(1, close)
          portStr = s.slice(close + 1).replace(/^:/, '')
        }
      }
      const port = Number(portStr) || this.httpPort
      // 键必须和广播/扫描那条一致（都用 addr）：否则同一台机器配了静态地址、
      // 又发了广播时，列表里会出现两条一模一样的记录。
      // pinned 而不是 `via: 'static'` 来做"永不过期"的判断：广播到达后
      // via 会被更新成 beacon，静态配置的兜底作用不能因此消失。
      this.peers.set(addr, {
        host: addr,
        addr,
        port,
        version: 'unknown',
        permission: 'unknown',
        busy: false,
        seenAt: Date.now(),
        via: 'static',
        pinned: true,
        verified: false,
      })
      // 静态地址也走一遍挑战应答：有令牌时 pick() 只信 verified 的地址
      this.verifyPeer(addr, port).catch(() => {})
    }

    try {
      const sock = dgram.createSocket({ type: 'udp4', reuseAddr: true })
      sock.on('error', (err) => {
        try { sock.close() } catch {}
        if (this.sock === sock) this.sock = null
        // 绑定失败（端口被占、被防火墙拦）以前是静默 close，日志照样显示
        // "监听已启动"，用户只能看到"一台机器都发现不了"。
        if (typeof opts.onError === 'function') opts.onError(err)
      })
      sock.on('message', (buf, rinfo) => this.onBeacon(buf, rinfo))
      sock.bind(this.udpPort, () => {
        try { sock.setBroadcast(true) } catch {}
        if (typeof opts.onListening === 'function') opts.onListening()
      })
      // 不能让这个 socket 把 dsh 进程钉住：插件卸载或用户退出时，
      // 事件循环里只剩它一个句柄，进程就退不掉了。
      if (typeof sock.unref === 'function') sock.unref()
      this.sock = sock
    } catch {
      this.sock = null
    }

    this.timer = setInterval(() => this.gc(), 5000)
    if (this.timer.unref) this.timer.unref()
  }

  stop() {
    if (this.timer) clearInterval(this.timer)
    this.timer = null
    if (this.sock) {
      try { this.sock.close() } catch {}
      this.sock = null
    }
  }

  onBeacon(buf, rinfo) {
    let b
    try {
      b = JSON.parse(buf.toString('utf8'))
    } catch {
      return
    }
    if (!b || b.app !== BEACON_APP) return

    // 报文里的每个字段都要当成"不可信输入"。
    // 尤其是 port：以前直接拼进 URL，伪造者填 "80@evil.example" 就能让
    // http://<addr>:80@evil.example 的主机部分变成 evil.example，
    // 弱机随后会把 Bearer 令牌发过去。
    const addr = String(rinfo.address || '')
    if (!net.isIP(addr)) return
    const port = Number(b.port)
    if (!Number.isInteger(port) || port < 1 || port > 65535) return
    const host = typeof b.host === 'string' ? b.host.trim() : ''
    if (host.length > 64) return

    const token = String(this.getToken() || '')
    let sigOk = false
    if (token) {
      // 已经配过对的情况下，不带签名的广播和签名错误的广播是同一种东西：
      // 伪造者只要省略 sig 字段就能绕过整个校验分支，把记录塞进 peers 表。
      if (typeof b.sig !== 'string' || !b.sig) {
        this.lastRejected = { addr, host, at: Date.now(), reason: '缺少签名' }
        this.rejectedCount = (this.rejectedCount || 0) + 1
        return
      }
      const ts = Number(b.ts)
      // 新鲜度：签名不含来源地址，抓包重放是现成的攻击面。广播每 3 秒一条，
      // 合法机器永远在发新的，超过 15 分钟的一律是旧录音。容忍放宽到
      // 15 分钟是为了两台机器时钟偏差大的家用环境不至于发现不了。
      if (!Number.isFinite(ts) || Math.abs(Date.now() / 1000 - ts) > 900) {
        this.lastRejected = { addr, host, at: Date.now(), reason: '时间戳过期' }
        this.rejectedCount = (this.rejectedCount || 0) + 1
        return
      }
      const want = crypto
        .createHmac('sha256', token)
        .update(`${SIG_DOMAIN_BEACON}${host}|${port}|${ts}`)
        .digest('hex')
        .slice(0, 32)
      // 定长比较，别用 ===，避免把签名当成可逐字节爆破的目标
      const a = Buffer.from(want, 'utf8')
      const c = Buffer.from(b.sig.slice(0, 32), 'utf8')
      sigOk = a.length === c.length && crypto.timingSafeEqual(a, c)
      if (!sigOk) {
        // 已经有令牌说明这台弱机是配对过的，此时签名对不上只可能是伪造
        // 或者强机重装过（口令变了）。两种情况都不该把令牌发过去。
        this.lastRejected = { addr, host, at: Date.now(), reason: '签名不匹配' }
        this.rejectedCount = (this.rejectedCount || 0) + 1
        return
      }
    }

    // 以地址为键：伪造者自称同一个主机名时，不会覆盖掉真身那条记录
    this.upsert(
      addr,
      {
        host: host || addr,
        addr,
        port,
        version: typeof b.version === 'string' ? b.version : 'unknown',
        permission: typeof b.permission === 'string' ? b.permission : 'workspace',
        busy: !!b.busy,
        seenAt: Date.now(),
        via: 'beacon',
        verified: false,
        sigOk,
      },
    )
    // 广播签名只证明"发出者持有令牌"，证明不了"这个地址真的是那台强机"
    // （同网段可以伪造 UDP 源地址）。用挑战应答做最终确认，异步不阻塞。
    this.verifyPeer(addr, port).catch(() => {})
  }

  /**
   * 挑战应答验证：向 addr:port 的 /api/verify 发一个随机 nonce，
   * 对方必须用访问令牌算出正确的 HMAC。令牌不出本机也不出强机。
   * 成功后把记录标记为 verified —— pick() 只把令牌发给 verified 的地址。
   */
  async verifyPeer(addr, port) {
    const token = String(this.getToken() || '')
    if (!token) return false
    const nonce = crypto.randomBytes(16).toString('hex')
    let data = null
    try {
      const ctrl = new AbortController()
      const t = setTimeout(() => ctrl.abort(), 4000)
      try {
        const res = await fetch(`http://${hostPart(addr)}:${port}/api/verify`, {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({ nonce }),
          signal: ctrl.signal,
        })
        if (res.status === 404) {
          // 对方没有挑战应答端点。以前这里凭"广播签名通过"就置 verified——
          // 但广播签名覆盖 host|port|ts，不含来源地址，可以抓包重放、伪造源
          // IP 打到攻击者自己的假服务，它只要对 /api/verify 回 404 就能骗到
          // verified，随后 pick() 把令牌发过去。挑战应答是唯一的地址绑定手
          // 段，缺了它绝不能放行。旧版强机请升级，不自动降级。
          return false
        }
        if (!res.ok) return false
        data = await res.json()
      } finally {
        clearTimeout(t)
      }
    } catch {
      return false
    }
    if (!data || typeof data.sig !== 'string') return false
    const want = crypto.createHmac('sha256', token).update(`${SIG_DOMAIN_VERIFY}${nonce}`).digest('hex').slice(0, 32)
    const a = Buffer.from(want, 'utf8')
    const c = Buffer.from(data.sig.slice(0, 32), 'utf8')
    const ok = a.length === c.length && crypto.timingSafeEqual(a, c)
    if (ok) {
      const p = this.peers.get(addr)
      // 记录还在且端口没被改过才置 verified，防止验证期间记录被换走
      if (p && p.port === port) p.verified = true
    }
    return ok
  }

  gc() {
    const now = Date.now()
    for (const [k, p] of this.peers) {
      if (p.pinned || p.via === 'static') continue
      if (now - p.seenAt > PEER_TTL_MS) this.peers.delete(k)
    }
  }

  /**
   * 写入一条发现记录。
   *
   * 必须按 addr 合并而不是整体覆盖：同一台机器会同时被广播（key=addr）和
   * 扫网段（以前 key=host）写进来，用两个不同的键会得到两条记录，用户在
   * "已发现的机器"里看到同一台机出现两次。而扫网段的结果里没有签名验证
   * 信息，直接覆盖掉广播那条会把 verified=true 抹成 false，伪造者就能靠
   * "多扫一次"把真身降级成普通候选。
   */
  upsert(addr, rec) {
    const prev = this.peers.get(addr)
    const merged = { ...rec }
    if (prev && prev.verified) {
      // 已验证的记录不被未验证的发现降级：verified 保住，host/port 也不动。
      // 未验证数据可能来自伪造源地址——放它改 port 等于让下一次请求
      // 连着令牌一起打到攻击者的端口。
      merged.verified = true
      merged.host = prev.host
      merged.port = prev.port
      if (prev.via === 'beacon') merged.via = 'beacon'
    }
    // 用户在配置里写死的地址始终保留"不过期"属性，哪怕这条记录后来
    // 是被广播更新的。
    if (prev && prev.pinned) merged.pinned = true
    this.peers.set(addr, merged)
    return merged
  }

  /** 所有在线的强机，最新的排前面 */
  list() {
    const now = Date.now()
    const out = []
    for (const p of this.peers.values()) {
      const pinned = p.pinned || p.via === 'static'
      if (!pinned && now - p.seenAt > PEER_TTL_MS) continue
      out.push(p)
    }
    out.sort((a, b) => b.seenAt - a.seenAt)
    return out
  }

  /** 按主机名挑一台，没指定就挑最新发现在线的 */
  pick(hostName) {
    const all = this.list()
    const hasToken = !!String(this.getToken() || '')
    // 有令牌（已配对）时只挑 verified 的：广播 HMAC + 挑战应答都没过的话，
    // 这个地址很可能是伪造的，令牌绝不能发过去。没有令牌时（还没配对）
    // 本来就没有秘密可保护，按旧规则挑。
    const best = (arr) =>
      arr.find((p) => p.verified) || (hasToken ? null : arr[0] || null)
    if (hostName) {
      const want = String(hostName).toLowerCase()
      const exact = all.filter((p) => String(p.host).toLowerCase() === want)
      if (exact.length) return best(exact)
      return best(all.filter((p) => p.addr === hostName))
    }
    return best(all)
  }

  /**
   * 有没有广播被签名挡下来。
   *
   * 用户看到的现象是"一台强机都发现不了"，真实原因却是弱机上存的令牌和
   * 强机现在的不一样（重装过、删过 config.json）。不把这件事说出来，他只能
   * 一直去查网络和防火墙。没有发生过就返回空串。
   */
  rejectionNote() {
    const r = this.lastRejected
    if (!this.rejectedCount || !r) return ''
    let when = ''
    try {
      when = new Date(r.at).toLocaleTimeString('zh-CN', { hour12: false })
    } catch {
      when = ''
    }
    return (
      `收到过 ${this.rejectedCount} 条可疑广播（最后一次来自 ${r.addr}` +
      `${r.host ? ' / ' + r.host : ''}${when ? '，' + when : ''}${r.reason ? '，原因：' + r.reason : ''}）。` +
      '要么强机重装过或删过 config.json 导致令牌变了，要么同网段有别的东西在冒充。' +
      '前者请重新配对：让用户在强机托盘点「生成配对码」，再调用 remote_link(action="pair", code="...")。'
    )
  }

  /** 扫本网段，耗时通常 1-3 秒 */
  async scan(timeoutMs = 600) {
    // 单飞：AI 常常并行调几个工具，各自触发一次扫描；按"开始时间 + 4 秒"
    // 去抖完全挡不住（一次扫描可能跑十几秒），结果是同时开几百个 TCP 连接。
    if (this.scanInFlight) return this.scanInFlight

    this.scanInFlight = this.scanOnce(timeoutMs).finally(() => {
      this.scanInFlight = null
      this.lastScan = Date.now()
    })
    return this.scanInFlight
  }

  async scanOnce(timeoutMs) {
    const prefixes = localPrefixes()
    const targets = []
    for (const prefix of prefixes) {
      for (let i = 1; i <= 254; i++) targets.push(`${prefix}.${i}`)
    }

    const found = []
    const queue = targets.slice()
    const workers = Array.from({ length: 64 }, async () => {
      while (queue.length) {
        const addr = queue.shift()
        const ok = await probePort(addr, this.httpPort, timeoutMs)
        if (!ok) continue
        const info = await fetchJson(`http://${addr}:${this.httpPort}/api/pair/info`, 900)
        if (info && info.app === BEACON_APP) {
          // 键必须和广播那条一致（都用 addr），否则同一台机器会出现两条记录
          found.push(
            this.upsert(addr, {
              host: typeof info.host === 'string' && info.host ? info.host : addr,
              addr,
              port: this.httpPort,
              version: typeof info.version === 'string' ? info.version : 'unknown',
              permission: 'unknown',
              busy: false,
              seenAt: Date.now(),
              via: 'scan',
              // 扫网段拿到的信息没有签名，不能当成"已验证"
              verified: false,
            }),
          )
          // 扫描结果同样要过挑战应答才算可信
          this.verifyPeer(addr, this.httpPort).catch(() => {})
        }
      }
    })
    await Promise.all(workers)
    return found
  }
}

function localPrefixes() {
  const out = new Set()
  const ifaces = os.networkInterfaces()
  for (const name of Object.keys(ifaces)) {
    for (const info of ifaces[name] || []) {
      if (info.family !== 'IPv4' && info.family !== 4) continue
      if (info.internal) continue
      const parts = info.address.split('.')
      if (parts.length !== 4) continue
      out.add(parts.slice(0, 3).join('.'))
    }
  }
  return [...out]
}

function probePort(addr, port, timeout) {
  return new Promise((resolve) => {
    const sock = new net.Socket()
    let done = false
    const finish = (v) => {
      if (done) return
      done = true
      sock.destroy()
      resolve(v)
    }
    sock.setTimeout(timeout)
    sock.once('connect', () => finish(true))
    sock.once('timeout', () => finish(false))
    sock.once('error', () => finish(false))
    sock.connect(port, addr)
  })
}

async function fetchJson(url, timeout) {
  const ctrl = new AbortController()
  const t = setTimeout(() => ctrl.abort(), timeout)
  try {
    const res = await fetch(url, { signal: ctrl.signal })
    if (!res.ok) return null
    return await res.json()
  } catch {
    return null
  } finally {
    clearTimeout(t)
  }
}
