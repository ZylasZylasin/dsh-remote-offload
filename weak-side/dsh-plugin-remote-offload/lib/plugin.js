import { createState, registerTools, registrationErrors } from './tools.js'
import { boot, bootError, bootLogPath, bootStatus } from './boot.js'

const PLUGIN_VERSION = '1.3.8'

/**
 * Cordis 插件入口。
 *
 * 这里刻意不做任何阻塞式初始化（不联网、不扫网段），因为 apply 返回之前
 * dsh 会认为插件还没就绪。发现强机是懒加载的，第一次调用工具时才做。
 *
 * 另一个原则：**任何一步失败都必须留下痕迹**。桌面版没有可见终端，
 * 早先的版本在静默失败时表现为"插件装好了但工具不存在"，完全无从下手。
 */
export async function apply(ctx, config) {
  boot('==================================================')
  boot(
    `apply 开始 · v${PLUGIN_VERSION} · node ${process.version} · ` +
      `${process.platform}/${process.arch}`,
  )
  boot(`诊断日志：${bootLogPath}`)
  bootStatus({ stage: 'apply-started', version: PLUGIN_VERSION })

  // ctx 可能是 Cordis 的反射代理：读未注入的服务会抛 without inject。
  // 诊断信息绝不能反过来把插件搞挂，所以每处探测都单独兜住。
  let ctxKeys = '(未读取)'
  let hasTools = '未知'
  let hasEffect = '未知'
  try {
    ctxKeys = ctx ? Object.keys(ctx).join(', ') || '(无)' : '(ctx 为空)'
  } catch (err) {
    ctxKeys = `(读取失败：${err && err.message ? err.message : String(err)})`
  }
  try {
    hasTools = ctx && ctx.tools ? '存在' : '缺失'
  } catch (err) {
    hasTools = `读取失败（${err && err.message ? err.message : String(err)}）`
  }
  try {
    hasEffect = ctx && typeof ctx.effect === 'function' ? '存在' : '缺失'
  } catch (err) {
    hasEffect = `读取失败（${err && err.message ? err.message : String(err)}）`
  }
  boot(`ctx 上的键：${ctxKeys}`)
  boot(`ctx.tools：${hasTools}`)
  boot(`ctx.effect：${hasEffect}`)

  let tools = []

  try {
    const state = createState(config || {}, ctx)

    tools = await registerTools(ctx, state)
    boot(`注册完成：成功 ${tools.length} 个，失败 ${registrationErrors.length} 个`)
    bootStatus({
      stage: registrationErrors.length ? 'registered-with-errors' : 'registered',
      tools: tools.length,
      errors: registrationErrors.map((e) => `${e.name}: ${e.error}`),
    })

    // 先登记清理、再启动监听：万一启动后紧接着出错，卸载时至少还有人
    // 负责关掉那个 UDP socket。stop() 对没启动过的实例是幂等的。
    // 条件判断也放进 try：ctx 是代理时，连读 ctx.effect 都可能抛。
    let canEffect = false
    try {
      canEffect = !!(ctx && typeof ctx.effect === 'function')
    } catch {
      canEffect = false
    }

    let disposerReady = false
    if (canEffect) {
      try {
        ctx.effect(() => () => state.discovery.stop(), 'remote-offload-discovery')
        disposerReady = true
      } catch (err) {
        bootError(`ctx.effect 注册失败：${err && err.message ? err.message : String(err)}`)
      }
    }

    if (!disposerReady) {
      // 没有清理钩子仍然继续：Discovery 现在是进程级单例，start() 幂等，
      // 重载不会叠出第二个 socket，所以这里不需要为了"防泄漏"把功能关掉。
      // 只是明确记一笔，方便排查"插件卸载后端口还被占着"这类问题。
      bootError(
        canEffect
          ? 'ctx.effect 注册失败：插件卸载时不会主动关闭 UDP 监听（重载复用同一实例，不会重复占用端口）'
          : '宿主没有提供 ctx.effect：UDP 监听会跟着进程一起退出',
      )
    }
    // 发现服务放在注册之后：万一它在某些环境里起不来，工具也已经在宿主里了，
    // 用户看到的是"有工具但连不上强机"，而不是"插件没装"。
    try {
      state.discovery.start({
        onListening: () =>
          boot(`UDP ${state.cfg.udpPort} 监听已启动，HTTP 端口 ${state.cfg.httpPort}`),
        onError: (err) =>
          bootError(
            `UDP ${state.cfg.udpPort} 监听失败：${err && err.message ? err.message : err}` +
              '（端口可能被另一个实例占用）。工具仍可用，但自动发现会失效，可以在配置里填 peers 静态地址。',
          ),
      })
    } catch (err) {
      bootError(
        `发现服务启动失败（工具仍可用，只是不会自动发现强机）：${
          err && err.message ? err.message : String(err)
        }`,
      )
    }

    if (registrationErrors.length) {
      bootError(
        `${registrationErrors.length} 个工具未注册：` +
          registrationErrors.map((e) => `${e.name}（${e.error}）`).join('；'),
      )
    }

    boot(`apply 结束，${tools.length} 个工具可用`)
    boot('==================================================')
    // 不返回 tools：Cordis 把 apply 的返回值当 effect 处理，数组会被逐个
    // 当成 disposer 函数，工具对象不是函数 → TypeError: Invalid effect。
    // 工具已通过 defineTool/register 进宿主，清理已由 ctx.effect 登记，
    // apply 无需返回任何值（undefined 是合法的 nullable effect）。
  } catch (err) {
    const msg = err && err.message ? err.message : String(err)
    bootError(`插件加载失败：${msg}`)
    bootStatus({ stage: 'failed', error: msg })
    // 继续抛出去，让 dsh 把插件标记为失败 —— 总好过安静地少 10 个工具。
    throw err
  }
}
