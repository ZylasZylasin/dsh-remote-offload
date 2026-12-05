import { execFile } from 'node:child_process'

const PLATFORM = process.platform
// 通知是"锦上添花"，任何失败都只能安静吞掉——绝不能因为提醒失败把任务标成失败。
const SUPPORTED = PLATFORM === 'win32' || PLATFORM === 'darwin' || PLATFORM === 'linux'

let warnedUnsupported = false

function escapeXml(s) {
  return String(s)
    .replace(/&/g, '&amp;')
    .replace(/</g, '&lt;')
    .replace(/>/g, '&gt;')
    .replace(/"/g, '&quot;')
}

/** 去掉控制字符并限长，避免把换行和乱七八糟的字节塞进 XML。 */
function clean(s, max) {
  const flat = String(s || '').replace(/[\u0000-\u001f\u007f]/g, ' ')
  // 按码点截断：slice 会把 emoji 的代理对切成半个，生成非法 UTF-16，
  // PowerShell 解析 XML 时会直接抛错，通知就不出来了。
  return Array.from(flat).slice(0, max).join('')
}

function run(cmd, args) {
  try {
    execFile(cmd, args, { windowsHide: true, timeout: 15000 }, () => {})
  } catch {
    // execFile 同步抛错（命令不存在）时也一样忽略
  }
}

/* ---------------- Windows：Toast + 蜂鸣 ---------------- */

function win32PlaySound() {
  const ps = '[console]::beep(880,180); Start-Sleep -Milliseconds 110; [console]::beep(1180,240)'
  run('powershell', ['-NoProfile', '-NonInteractive', '-Command', ps])
}

function win32ShowToast(title, message) {
  const t = escapeXml(clean(title, 80))
  const m = escapeXml(clean(message, 180))
  // 这里必须用单引号 here-string（@' ... '@）：双引号版本会展开 $ 和 `，
  // 一个叫 "$(calc)" 的任务名就能变成任意 PowerShell 命令。
  const ps = [
    '[Windows.UI.Notifications.ToastNotificationManager, Windows.UI.Notifications, ContentType=WindowsRuntime] | Out-Null',
    '[Windows.Data.Xml.Dom.XmlDocument, Windows.Data.Xml.Dom.XmlDocument, ContentType=WindowsRuntime] | Out-Null',
    "$xml = @'",
    `<toast><visual><binding template="ToastGeneric"><text>${t}</text><text>${m}</text></binding></visual></toast>`,
    "'@",
    '$doc = New-Object Windows.Data.Xml.Dom.XmlDocument',
    '$doc.LoadXml($xml)',
    '$toast = New-Object Windows.UI.Notifications.ToastNotification $doc',
    '[Windows.UI.Notifications.ToastNotificationManager]::CreateToastNotifier("DeepSeek Harness").Show($toast)',
  ].join('\n')
  run('powershell', ['-NoProfile', '-NonInteractive', '-Command', ps])
}

/* ---------------- macOS：osascript ---------------- */

/**
 * AppleScript 字符串字面量里 \\ 和 " 需要转义。参数是作为独立 argv 传给
 * osascript 的，不会过 shell，所以不用管 $ 和反引号。
 */
function osaEscape(s) {
  return String(s).replace(/\\/g, '\\\\').replace(/"/g, '\\"')
}

function darwinNotify(title, message) {
  const script =
    `display notification "${osaEscape(clean(message, 180))}" ` +
    `with title "${osaEscape(clean(title, 80))}"`
  run('osascript', ['-e', script])
  // afplay 在部分精简系统上可能不存在，失败无所谓。
  run('afplay', ['/System/Library/Sounds/Glass.aiff'])
}

/* ---------------- Linux：notify-send ---------------- */

function linuxNotify(title, message) {
  // 没有图形会话时 notify-send 会失败（无 DBus），这种情况直接不提醒。
  run('notify-send', ['--app-name=DeepSeek Harness', clean(title, 80), clean(message, 180)])
}

/**
 * 渲染完成时提醒用户。Toast 在部分精简版系统上可能不显示，所以声音是
 * 独立触发的，两者互不依赖。
 */
export function notify(title, message) {
  if (!SUPPORTED) {
    if (!warnedUnsupported) {
      warnedUnsupported = true
      // 只提示一次，避免每个任务都刷屏。
      console.warn(`[remote-offload] 当前平台（${PLATFORM}）没有桌面通知实现，任务完成提醒已跳过。`)
    }
    return
  }
  try {
    const brief = clean(String(message || '').split('\n')[0], 180)
    const head = clean(String(title || ''), 80)
    if (PLATFORM === 'win32') {
      win32PlaySound()
      win32ShowToast(head, brief)
    } else if (PLATFORM === 'darwin') {
      darwinNotify(head, brief)
    } else {
      linuxNotify(head, brief)
    }
  } catch {
    // 提醒失败不影响任何业务状态
  }
}
