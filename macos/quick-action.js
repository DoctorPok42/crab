ObjC.import('Cocoa')

// <parse> pure helpers, checked by macos/quick-action-test.sh
// limits reads the lines of `crab limits` the form needs; anything missing stays undefined.
function parseLimits(text) {
  const get = (label) => (text.match(new RegExp('^' + label + '\\s+(.+)$', 'm')) || [])[1]
  const nums = (s) => (s || '').match(/\d+/g) || []
  return {
    choices: nums(get('Expiry choices \\(--expire\\)')).map(Number),
    defaultDays: Number(nums(get('Default expiry'))[0]) || undefined,
    minPassword: Number(nums(get('File password'))[0]) || 0,
    maxViews: Number(nums(get('Secret views \\(--views\\)'))[0]) || 0,
  }
}

// duration reads like crab's: 42s, 1m30s, 2h05m.
function duration(s) {
  const pad = (n) => String(n).padStart(2, '0')
  return s < 60 ? s + 's' : s < 3600 ? Math.floor(s / 60) + 'm' + pad(s % 60) + 's' : Math.floor(s / 3600) + 'h' + pad(Math.floor(s / 60) % 60) + 'm'
}

// progress turns what crab printed so far (crab send --progress json) into {step, fraction, detail, extra}:
// detail is the line under the bar, extra the dimmer one under it (speed, time left).
// The JSON lines are crab's own interface; the "› " text lines only tell hashing from nothing yet.
function parseProgress(log) {
  let e
  for (const l of log.split('\n')) {
    if (l[0] !== '{') continue
    try { e = JSON.parse(l) } catch (_) {} // a line cut by the read: keep the last whole one
  }
  if (!e) return { step: /^› /m.test(log) ? 'Checking files…' : 'Preparing…' }
  if (e.phase === 'hash') return { step: 'Checking files…' }
  // every byte is sent: the instance now completes each file, which can take a while for many files
  if (e.phase === 'finish') return { step: 'Finishing…', detail: 'Finishing on the instance' + (e.total > 1 ? ' · ' + e.done + ' of ' + e.total + ' files' : '…') }
  const size = (n) => (n < 1e3 ? n + ' B' : n < 1e6 ? (n / 1e3).toFixed(1) + ' kB' : n < 1e9 ? (n / 1e6).toFixed(1) + ' MB' : (n / 1e9).toFixed(1) + ' GB')
  const files = e.filesTotal > 1 ? ' · ' + e.files + ' of ' + e.filesTotal + ' files' : ''
  const extra = e.rate ? size(e.rate) + '/s · ' + duration(e.eta) + ' left' : '' // as the terminal bar says it
  return { step: 'Sending…', fraction: e.total > 0 ? e.done / e.total : undefined, detail: size(e.done) + ' of ' + size(e.total) + files, ...(extra && { extra }) }
}

// checkForm returns {error, errorKey} for the first thing wrong in the form, else nothing.
function checkForm(st, lim, secret) {
  const count = (s) => /^\d+$/.test(s) && Number(s) > 0
  const no = (errorKey, error) => ({ error, errorKey })
  if (st.password && !secret && st.password.length < lim.minPassword) return no('password', 'The password needs at least ' + lim.minPassword + ' characters.')
  if (st.password !== st.confirm) return no('confirm', 'The passwords differ.')
  if (secret && !count(st.views)) return no('views', 'Views must be a whole number above 0.')
  if (secret && lim.maxViews && Number(st.views) > lim.maxViews) return no('views', 'This instance allows at most ' + lim.maxViews + ' views.')
  if (!secret && st.max && !count(st.max)) return no('max', 'Max downloads must be a whole number above 0.')
  if (!secret && st.email && !st.email.includes('@')) return no('email', 'That email address looks wrong.')
}

// failure keeps crab's own error line, without the progress lines before it.
function parseFailure(log) {
  const err = log.split('\n').filter((l) => /^crab: /.test(l)).map((l) => l.slice(6))
  return err.length ? err.join('\n') : log.trim().split('\n').slice(-3).join('\n') || 'crab stopped without saying why.'
}
// </parse>

const app = $.NSApplication.sharedApplication
const fm = $.NSFileManager.defaultManager
let cancelTarget // the Cancel button holds its target weakly: kept here, or the JS garbage collector frees it and the click does nothing

function run(argv) {
  const [crab, mode, ...paths] = argv // mode: 'send' or 'secret', given by the wrapper line of each workflow
  const secret = mode === 'secret'
  app.setActivationPolicy($.NSApplicationActivationPolicyAccessory)
  app.finishLaunching // without it macOS refuses to bring osascript forward: its windows show without keyboard focus
  if (!crab) return alert('crab is not installed', 'In a terminal: brew install doctorpok42/tap/crab, then crab login.')
  if (!paths.length) return
  if (secret) {
    // Refused here, before the form: crab secret would only say so after the user filled it in.
    if (paths.length > 1) return alert('Select one file', 'A secret is one short text: select a single file.')
    if (isDir(paths[0])) return alert('A folder cannot be a secret', 'A secret is one short text file. To share a folder, use Send with CrabS3 (with a password if needed).')
    if (fileSize(paths[0]) > 64 << 10) return alert('Too big for a secret', basename(paths[0]) + ' is over 64 kB. A secret is short text: use Send with CrabS3 with a password for anything bigger.') // crab's maxSecretSize
  }

  const icon = $.NSWorkspace.sharedWorkspace.iconForFiles(paths)
  const what = paths.length > 1 ? paths.length + ' items' : basename(paths[0])

  const limits = exec(crab, ['limits'])
  const lim = parseLimits(limits.code === 0 ? limits.out : '') // an instance that tells no settings still takes files; crab send reports real errors

  const opts = form({ icon, what, lim, paths, secret })
  if (!opts) return

  const args = secret ? ['secret', '--views', opts.views] : ['send', '--progress', 'json']
  if (opts.days) args.push('--expire', String(opts.days))
  if (opts.name) args.push('--name', opts.name)
  if (opts.max) args.push('--max', opts.max)
  if (opts.email) args.push('--email', opts.email)
  if (opts.password) args.push('--password')
  const res = sendWithProgress(crab, args.concat(paths), opts.password, { icon, what, secret })
  if (res.cancelled) return
  if (res.code !== 0) return alert('Could not ' + (secret ? 'share ' : 'send ') + what, parseFailure(res.err))
  done(res.out.trim().split('\n').pop(), res.err, icon)
}

// form shows the options and returns them, or nothing on Cancel. It asks again until they are valid.
function form({ icon, what, lim, paths, secret }) {
  const single = !secret && paths.length === 1 && isDir(paths[0]) // the folder name only exists for a send
  const days = secret ? [1, 3, 7, 14, 30] : lim.choices.length ? lim.choices : [1, 7, 14, 30] // an instance that lists none takes any number of days
  const defaultDays = secret ? 1 : lim.defaultDays // crab secret expires after 1 day unless told
  const titles = days.map((d) => d + (d === 1 ? ' day' : ' days') + (d === defaultDays ? ' (default)' : ''))
  if (!secret && !lim.choices.length) titles.unshift('Instance default')
  const hint = !secret && lim.minPassword ? 'Optional, at least ' + lim.minPassword + ' characters' : 'Optional'
  // [key, label, placeholder]: the rows of the form, top to bottom
  const specs = secret
    ? [['expire', 'Expires after'], ['views', 'Views', 'Times it can be opened'], ['password', 'Password', hint], ['confirm', 'Confirm', 'Same password again']]
    : [['name', 'Folder name', 'Optional, shown on the link'], ['expire', 'Expires after'], ['max', 'Max downloads', 'Optional, blank: instance default'],
       ['email', 'Email', 'Optional, sends the link there'], ['password', 'Password', hint], ['confirm', 'Confirm', 'Same password again']]
  let state = { name: single ? basename(paths[0]) : '', dayIndex: Math.max(0, titles.findIndex((t) => t.endsWith('(default)'))), max: '', email: '', views: '1', password: '', confirm: '', error: '', errorKey: '' }

  for (;;) {
    const a = $.NSAlert.alloc.init
    a.messageText = secret ? 'Share a secret with CrabS3' : 'Send with CrabS3'
    a.informativeText = what
    a.icon = icon
    a.addButtonWithTitle(secret ? 'Share' : 'Send')
    a.addButtonWithTitle('Cancel')

    const W = 340, rowH = 30, errH = state.error ? 42 : 0
    const box = $.NSView.alloc.initWithFrame($.NSMakeRect(0, 0, W, specs.length * rowH + errH))
    const ctl = {}
    specs.forEach(([key, label, placeholder], i) => {
      const y = errH + (specs.length - 1 - i) * rowH
      const l = $.NSTextField.labelWithString(label)
      l.alignment = $.NSTextAlignmentRight
      l.frame = $.NSMakeRect(0, y + 3, 104, 18)
      const c = key === 'expire' ? $.NSPopUpButton.alloc.initWithFramePullsDown($.NSZeroRect, false)
        : textField(key === 'password' || key === 'confirm' ? $.NSSecureTextField : $.NSTextField, placeholder, state[key])
      c.frame = $.NSMakeRect(112, y, W - 112, key === 'expire' ? 26 : 22)
      if (key === 'expire') { c.addItemsWithTitles(titles); c.selectItemAtIndex(state.dayIndex) }
      box.addSubview(l)
      box.addSubview(c)
      ctl[key] = c
    })
    if (state.error) {
      const e = $.NSTextField.wrappingLabelWithString(state.error)
      e.textColor = $.NSColor.systemRedColor
      e.frame = $.NSMakeRect(112, 0, W - 112, errH - 4)
      box.addSubview(e)
    }
    a.accessoryView = box
    keepVisible(a.window)
    a.layout
    a.window.initialFirstResponder = ctl[state.errorKey] || ctl[specs[0][0] === 'expire' ? 'views' : specs[0][0]]

    if (runModal(a) !== $.NSAlertFirstButtonReturn) return null
    for (const key in ctl) state[key] = key === 'expire' ? state.dayIndex : ctl[key].stringValue.js
    state.dayIndex = ctl.expire.indexOfSelectedItem
    for (const key of ['name', 'max', 'email', 'views']) if (key in ctl) state[key] = state[key].trim()
    const bad = checkForm(state, lim, secret)
    if (bad) { Object.assign(state, bad); continue }
    const chosen = secret || lim.choices.length ? days[state.dayIndex] : days[state.dayIndex - 1]
    return { name: state.name, days: chosen, max: state.max, email: state.email, views: state.views, password: state.password }
  }
}

// sendWithProgress runs crab in a small window with a progress bar and a Cancel button.
function sendWithProgress(crab, args, password, { icon, what, secret }) {
  const W = 420, H = 148
  const win = $.NSPanel.alloc.initWithContentRectStyleMaskBackingDefer($.NSMakeRect(0, 0, W, H), $.NSWindowStyleMaskTitled, $.NSBackingStoreBuffered, false)
  win.title = 'CrabS3'
  win.level = $.NSFloatingWindowLevel
  keepVisible(win)
  const view = win.contentView
  const add = (v, x, y, w, h) => { v.frame = $.NSMakeRect(x, y, w, h); view.addSubview(v); return v }
  add($.NSImageView.imageViewWithImage(icon), 20, H - 72, 48, 48)
  const title = add($.NSTextField.labelWithString((secret ? 'Sharing ' + what + ' as a secret' : 'Sending ' + what + ' to CrabS3')), 84, H - 40, W - 104, 18)
  title.font = $.NSFont.boldSystemFontOfSize(13)
  title.lineBreakMode = $.NSLineBreakByTruncatingMiddle
  const bar = add($.NSProgressIndicator.alloc.init, 84, H - 66, W - 104, 20)
  bar.indeterminate = true
  bar.startAnimation(null)
  const detail = add($.NSTextField.labelWithString('Preparing…'), 84, H - 88, W - 104, 16)
  detail.font = $.NSFont.systemFontOfSize(12)
  const extra = add($.NSTextField.labelWithString(''), 84, H - 106, W - 104, 16)
  extra.font = $.NSFont.systemFontOfSize(11)
  extra.textColor = $.NSColor.secondaryLabelColor

  let cancelled = false
  ObjC.registerSubclass({ name: 'CrabS3Cancel', methods: { 'cancel:': { types: ['void', ['id']], implementation: () => { cancelled = true } } } })
  cancelTarget = $.CrabS3Cancel.alloc.init
  const cancel = add($.NSButton.buttonWithTitleTargetAction('Cancel', cancelTarget, 'cancel:'), W - 110, 12, 90, 28)
  cancel.keyEquivalent = '\x1b'
  win.center
  win.makeKeyAndOrderFront(null)
  app.activateIgnoringOtherApps(true)

  const dir = $.NSTemporaryDirectory().js
  const outPath = dir + 'crabs3-out-' + Date.now(), errPath = outPath.replace('-out-', '-err-')
  const task = $.NSTask.alloc.init
  task.executableURL = $.NSURL.fileURLWithPath(crab)
  task.arguments = args
  const env = $.NSProcessInfo.processInfo.environment.mutableCopy
  if (password) env.setObjectForKey(password, 'CRAB_PASSWORD')
  task.environment = env
  task.standardOutput = writeHandle(outPath)
  task.standardError = writeHandle(errPath)
  task.standardInput = $.NSFileHandle.fileHandleWithNullDevice
  if (!task.launchAndReturnError(null)) {
    win.close
    return { code: 1, out: '', err: 'crab: could not start ' + crab }
  }

  while (task.running) {
    pump(0.15)
    if (cancelled) { task.terminate; task.waitUntilExit; break } // crab resumes from its saved state next time
    const log = read(errPath)
    if (!log) continue // read mid-character: keep the last state
    const p = parseProgress(log)
    detail.stringValue = p.detail ? p.detail : secret ? 'Sending…' : p.step
    extra.stringValue = p.extra || ''
    if (p.fraction === undefined) {
      if (!bar.indeterminate) { bar.indeterminate = true; bar.startAnimation(null) } // finishing: no byte count to show
    } else {
      if (bar.indeterminate) { bar.stopAnimation(null); bar.indeterminate = false }
      bar.doubleValue = Math.min(99, p.fraction * 100)
    }
  }
  win.close
  const res = { code: task.terminationStatus, out: read(outPath), err: read(errPath), cancelled }
  fm.removeItemAtPathError(outPath, null)
  fm.removeItemAtPathError(errPath, null)
  return res
}

// done shows the link, already on the clipboard, with crab's summary (expiry, downloads, password).
function done(link, log, icon) {
  const a = $.NSAlert.alloc.init
  a.messageText = 'Link copied to the clipboard'
  const summary = ((log.split('Link copied to the clipboard\n')[1] || '').match(/^› (.+)$/m) || [])[1] // printed only when an option was set
  a.informativeText = summary || 'Paste it anywhere to share.'
  a.icon = icon
  a.addButtonWithTitle('Done')
  a.addButtonWithTitle('Open Link')
  const f = textField($.NSTextField, '', link)
  f.editable = false
  f.selectable = true
  f.sizeToFit
  f.frame = $.NSMakeRect(0, 0, Math.max(340, f.frame.size.width + 12), 22) // the whole link, never cut
  a.accessoryView = f
  keepVisible(a.window)
  if (runModal(a) === $.NSAlertSecondButtonReturn) $.NSWorkspace.sharedWorkspace.openURL($.NSURL.URLWithString(link))
}

function alert(title, text) {
  const a = $.NSAlert.alloc.init
  a.messageText = title
  a.informativeText = text
  a.alertStyle = $.NSAlertStyleCritical
  keepVisible(a.window)
  runModal(a)
}

// runModal brings the window forward with the keyboard focus, then waits for a button.
function runModal(a) {
  app.activateIgnoringOtherApps(true)
  return a.runModal
}

function textField(cls, placeholder, value) {
  const f = cls.alloc.initWithFrame($.NSZeroRect)
  f.placeholderString = placeholder
  f.stringValue = value
  f.cell.scrollable = true // one line that scrolls: a long link or name would wrap out of sight
  return f
}

// keepVisible stops a window from hiding when another app comes forward (panels do by default), and shows it
// on every desktop and over full-screen apps: osascript has no Dock icon or Cmd-Tab entry to bring it back.
function keepVisible(win) {
  win.hidesOnDeactivate = false
  win.collectionBehavior = $.NSWindowCollectionBehaviorCanJoinAllSpaces | $.NSWindowCollectionBehaviorFullScreenAuxiliary
}

// pump handles window events (the Cancel button) for up to sec seconds.
function pump(sec) {
  const until = $.NSDate.dateWithTimeIntervalSinceNow(sec)
  for (;;) {
    const ev = app.nextEventMatchingMaskUntilDateInModeDequeue($.NSAnyEventMask, until, $.NSDefaultRunLoopMode, true)
    if (ev.isNil()) return
    app.sendEvent(ev)
  }
}

// exec runs cmd for 10 s at most: an instance that does not answer must not keep the form from showing.
function exec(cmd, args) {
  const t = $.NSTask.alloc.init
  t.executableURL = $.NSURL.fileURLWithPath(cmd)
  t.arguments = args
  const out = $.NSPipe.pipe, err = $.NSPipe.pipe
  t.standardOutput = out
  t.standardError = err
  if (!t.launchAndReturnError(null)) return { code: 1, out: '', err: 'crab: could not start ' + cmd }
  const deadline = Date.now() + 10000
  while (t.running && Date.now() < deadline) delay(0.05)
  if (t.running) t.terminate // its output is small, so the pipes cannot fill and block it meanwhile
  const o = out.fileHandleForReading.readDataToEndOfFile, e = err.fileHandleForReading.readDataToEndOfFile
  t.waitUntilExit
  return { code: t.terminationStatus, out: text(o), err: text(e) }
}

function writeHandle(path) {
  fm.createFileAtPathContentsAttributes(path, $(), $()) // $() is nil; JS null would arrive as NSNull
  return $.NSFileHandle.fileHandleForWritingAtPath(path)
}
const read = (path) => ObjC.unwrap($.NSString.stringWithContentsOfFileEncodingError(path, $.NSUTF8StringEncoding, null)) || ''
const text = (data) => ObjC.unwrap($.NSString.alloc.initWithDataEncoding(data, $.NSUTF8StringEncoding)) || ''
const basename = (p) => ObjC.unwrap($(p).lastPathComponent)
const fileSize = (p) => Number(ObjC.unwrap($.NSFileManager.defaultManager.attributesOfItemAtPathError(p, null).objectForKey('NSFileSize')))
function isDir(p) {
  const d = Ref()
  return fm.fileExistsAtPathIsDirectory(p, d) && d[0]
}
