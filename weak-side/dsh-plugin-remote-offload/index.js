/**
 * dsh-plugin-remote-offload
 *
 * 让弱机上的 agent 把重负载任务交给局域网里的强机执行，但每一次提交都必须
 * 在强机上由人点"允许"。
 *
 * 这里的几行诊断不是装饰，它们对应四个断点：
 *   1. 入口模块开始加载 —— 宿主找到了这个包
 *   2. index.js 模块已加载 —— lib 下所有文件都求值成功
 *   3. apply 开始 —— 配置层生效，且 inject 声明的依赖已就绪
 *   4. 40 秒后仍无 3 —— 大概率停在 PENDING（tools 服务没出现）或被禁用
 * 日志写在 $DSH_HOME/remote-offload-boot.log（默认 ~/.dsh 下）。
 */
import './lib/entry.js'
import { boot, bootStatus } from './lib/boot.js'
import { apply as runApply } from './lib/plugin.js'

export const name = 'remote-offload'
export const inject = ['tools']

let applied = false

export async function apply(ctx, config) {
  applied = true
  // 绝不能把 runApply 的返回值透传出去：Cordis 把插件 apply 的返回值当成
  // effect（清理钩子）处理。我们返回的是工具数组，Cordis 会试图把数组里
  // 每个工具对象当 disposer 函数收集，于是抛 TypeError: Invalid effect ——
  // 工具其实已经注册成功，插件却被判加载失败。清理已由 ctx.effect 负责，
  // 这里返回 undefined（nullable，合法）。
  await runApply(ctx, config)
}

boot('index.js 模块已加载')
boot(`导出：name=${name}，inject=${JSON.stringify(inject)}`)
bootStatus({
  stage: 'module-loaded',
  plugin: 'dsh-plugin-remote-offload',
  inject,
  statusPathHint: 'apply 没执行就停在这里：多半是 tools 服务未就绪（PENDING）或补丁行没被挂载',
})

// PENDING 是最难查的状态：apply 不执行，也就不会留下任何错误，
// 现象和"插件根本没装"一模一样。探针只在真的等太久时才说话，
// 措辞也留了余地 —— 慢机器上 dsh 启动本身就可能超过半分钟。
try {
  const timer = setTimeout(() => {
    if (!applied) {
      boot(
        '提示：模块加载完 40 秒后 apply 仍未执行。如果后面还有本插件的记录，忽略这条；' +
          '否则插件很可能停在 PENDING（inject 的 tools 服务没就绪），或在配置层被禁用了。',
      )
      bootStatus({
        stage: 'pending-suspected',
        hint: 'tools 服务未在 40 秒内就绪，apply 未执行；检查当前 profile 是否包含工具服务提供方，并确认已按 bundle 要求重启 dsh',
      })
    }
  }, 40000)
  if (typeof timer.unref === 'function') timer.unref()
} catch {
  /* 定时器失败不影响加载 */
}
