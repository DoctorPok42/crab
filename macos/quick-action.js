ObjC.import('Cocoa')

// <parse> pure helpers, checked by macos/quick-action-test.sh
// limits reads the lines of `crab limits` the form needs; anything missing stays undefined.
function parseLimits(text) {
  const get = (label) => (text.match(new RegExp(String.raw`^${label}\s+(.+)$`, 'm')) || [])[1]
  const nums = (s) => (s || '').match(/\d+/g) || []
  return {
    choices: nums(get(String.raw`Expiry choices \(--expire\)`)).map(Number),
    defaultDays: Number(nums(get('Default expiry'))[0]) || undefined,
    minPassword: Number(nums(get('File password'))[0]) || 0,
    maxViews: Number(nums(get(String.raw`Secret views \(--views\)`))[0]) || 0,
  }
}

// duration reads like crab's: 42s, 1m30s, 2h05m.
function duration(s) {
  const pad = (n) => String(n).padStart(2, '0')
  if (s < 60) return s + 's'
  if (s < 3600) return Math.floor(s / 60) + 'm' + pad(s % 60) + 's'
  return Math.floor(s / 3600) + 'h' + pad(Math.floor(s / 60) % 60) + 'm'
}

// size reads like crab's: 512 B, 1.5 kB, 2.0 MB.
function size(n) {
  if (n < 1e3) return n + ' B'
  if (n < 1e6) return (n / 1e3).toFixed(1) + ' kB'
  if (n < 1e9) return (n / 1e6).toFixed(1) + ' MB'
  return (n / 1e9).toFixed(1) + ' GB'
}

// lastEvent returns the last whole JSON line crab printed, if any.
function lastEvent(log) {
  let e
  for (const l of log.split('\n')) {
    if (!l.startsWith('{')) continue
    try { e = JSON.parse(l) } catch (_) {} // a line cut by the read: keep the last whole one
  }
  return e
}

// progress turns what crab printed so far (crab send --progress json) into {step, fraction, detail, extra}:
// detail is the line under the bar, extra the dimmer one under it (speed, time left).
// The JSON lines are crab's own interface; the "› " text lines only tell hashing from nothing yet.
function parseProgress(log) {
  const e = lastEvent(log)
  if (!e) return { step: /^› /m.test(log) ? 'Checking files…' : 'Preparing…' }
  if (e.phase === 'hash') return { step: 'Checking files…' }
  // every byte is sent: the instance now completes each file, which can take a while for many files
  if (e.phase === 'finish') {
    const count = e.total > 1 ? ' · ' + e.done + ' of ' + e.total + ' files' : '…'
    return { step: 'Finishing…', detail: 'Finishing on the instance' + count }
  }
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
  const err = log.split('\n').filter((l) => l.startsWith('crab: ')).map((l) => l.slice(6))
  return err.length ? err.join('\n') : log.trim().split('\n').slice(-3).join('\n') || 'crab stopped without saying why.'
}

// expiryChoices gives the days of the Expires after menu, their titles and the one selected first.
// An undefined day is the instance's own default: no --expire is sent.
function expiryChoices(lim, secret) {
  let days = [1, 3, 7, 14, 30]
  let defaultDays = 1 // crab secret expires after 1 day unless told
  if (!secret) {
    days = lim.choices.length ? lim.choices : [undefined, 1, 7, 14, 30] // an instance that lists none takes any number of days
    defaultDays = lim.defaultDays
  }
  const title = (d) => {
    if (d === undefined) return 'Instance default'
    return d + (d === 1 ? ' day' : ' days') + (d === defaultDays ? ' (default)' : '')
  }
  return { days, titles: days.map(title), first: Math.max(0, days.indexOf(defaultDays)) }
}

// crabArgs turns the form into crab's arguments, before the paths; the password itself goes through CRAB_PASSWORD.
function crabArgs(opts, secret) {
  const args = secret ? ['secret', '--views', opts.views] : ['send', '--progress', 'json']
  if (opts.days) args.push('--expire', String(opts.days))
  if (opts.name) args.push('--name', opts.name)
  if (opts.max) args.push('--max', opts.max)
  if (opts.email) args.push('--email', opts.email)
  if (opts.password) args.push('--password')
  return args
}
// </parse>

const app = $.NSApplication.sharedApplication
const fm = $.NSFileManager.defaultManager
// call runs an Objective-C method that takes no argument: JXA runs those on a plain property read (win.close), which reads like a no-op.
const call = (obj, method) => obj[method]
let cancelTarget // the Cancel button holds its target weakly: kept here, or the JS garbage collector frees it and the click does nothing

function run(argv) {
  const [crab, mode, ...paths] = argv // mode: 'send' or 'secret', given by the wrapper line of each workflow
  const secret = mode === 'secret'
  app.setActivationPolicy($.NSApplicationActivationPolicyAccessory)
  call(app, 'finishLaunching') // without it macOS refuses to bring osascript forward: its windows show without keyboard focus
  if (!crab) return alert('crab is not installed', 'In a terminal: brew install doctorpok42/tap/crab, then crab login.')
  if (!paths.length) return
  const refused = secret && refuseSecret(paths)
  if (refused) return alert(...refused)

  const icon = $.NSWorkspace.sharedWorkspace.iconForFiles(paths)
  const what = paths.length > 1 ? paths.length + ' items' : basename(paths[0])

  const limits = exec(crab, ['limits'])
  const lim = parseLimits(limits.code === 0 ? limits.out : '') // an instance that tells no settings still takes files; crab send reports real errors

  const opts = form({ icon, what, lim, paths, secret })
  if (!opts) return

  const res = sendWithProgress(crab, crabArgs(opts, secret).concat(paths), opts.password, { icon, what, secret })
  if (res.cancelled) return
  if (res.code !== 0) return alert('Could not ' + (secret ? 'share ' : 'send ') + what, parseFailure(res.err))
  done(res.out.trim().split('\n').pop(), res.err, icon)
}

// refuseSecret says why the selection cannot be a secret, as [title, text]. Checked before the form:
// crab secret would only say so after the user filled it in.
function refuseSecret(paths) {
  if (paths.length > 1) return ['Select one file', 'A secret is one short text: select a single file.']
  if (isDir(paths[0])) return ['A folder cannot be a secret', 'A secret is one short text file. To share a folder, use Send with CrabS3 (with a password if needed).']
  if (fileSize(paths[0]) > 64 << 10) return ['Too big for a secret', basename(paths[0]) + ' is over 64 kB. A secret is short text: use Send with CrabS3 with a password for anything bigger.'] // crab's maxSecretSize
}

// form shows the options and returns them, or nothing on Cancel. It asks again until they are valid.
function form({ icon, what, lim, paths, secret }) {
  const single = !secret && paths.length === 1 && isDir(paths[0]) // the folder name only exists for a send
  const { days, titles, first } = expiryChoices(lim, secret)
  const rows = formRows(lim, secret)
  const state = { name: single ? basename(paths[0]) : '', dayIndex: first, max: '', email: '', views: '1', password: '', confirm: '', error: '', errorKey: '' }
  for (;;) {
    const { a, ctl } = formAlert({ icon, what, secret, rows, titles, state })
    if (runModal(a) !== $.NSAlertFirstButtonReturn) return null
    readForm(ctl, state)
    const bad = checkForm(state, lim, secret)
    if (!bad) return { name: state.name, days: days[state.dayIndex], max: state.max, email: state.email, views: state.views, password: state.password }
    Object.assign(state, bad)
  }
}

// formRows lists the rows of the form, top to bottom, as [key, label, placeholder].
function formRows(lim, secret) {
  const hint = !secret && lim.minPassword ? 'Optional, at least ' + lim.minPassword + ' characters' : 'Optional'
  const password = [['password', 'Password', hint], ['confirm', 'Confirm', 'Same password again']]
  if (secret) return [['expire', 'Expires after'], ['views', 'Views', 'Times it can be opened'], ...password]
  return [['name', 'Folder name', 'Optional, shown on the link'], ['expire', 'Expires after'], ['max', 'Max downloads', 'Optional, blank: instance default'],
    ['email', 'Email', 'Optional, sends the link there'], ...password]
}

// formAlert builds the form for the current state, with the error under the rows if any; ctl holds the controls by row key.
function formAlert({ icon, what, secret, rows, titles, state }) {
  const a = $.NSAlert.alloc.init
  a.messageText = secret ? 'Share a secret with CrabS3' : 'Send with CrabS3'
  a.informativeText = what
  a.icon = icon
  a.addButtonWithTitle(secret ? 'Share' : 'Send')
  a.addButtonWithTitle('Cancel')

  const W = 340, rowH = 30, errH = state.error ? 42 : 0
  const box = $.NSView.alloc.initWithFrame($.NSMakeRect(0, 0, W, rows.length * rowH + errH))
  const ctl = {}
  rows.forEach(([key, label, placeholder], i) => {
    const y = errH + (rows.length - 1 - i) * rowH
    const l = $.NSTextField.labelWithString(label)
    l.alignment = $.NSTextAlignmentRight
    l.frame = $.NSMakeRect(0, y + 3, 104, 18)
    const c = control(key, placeholder, state[key])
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
  call(a, 'layout')
  a.window.initialFirstResponder = ctl[state.errorKey] || ctl[rows[0][0] === 'expire' ? 'views' : rows[0][0]]
  return { a, ctl }
}

// control makes the input of one row: a menu for the expiry, a hidden field for a password, else a text field.
function control(key, placeholder, value) {
  if (key === 'expire') return $.NSPopUpButton.alloc.initWithFramePullsDown($.NSZeroRect, false)
  const hidden = key === 'password' || key === 'confirm'
  return textField(hidden ? $.NSSecureTextField : $.NSTextField, placeholder, value)
}

// readForm copies what the user entered into state; only a password keeps its spaces.
function readForm(ctl, state) {
  state.dayIndex = ctl.expire.indexOfSelectedItem
  for (const key in ctl) {
    if (key === 'expire') continue
    const v = ctl[key].stringValue.js
    state[key] = key === 'password' || key === 'confirm' ? v : v.trim()
  }
}

// sendWithProgress runs crab in a small window with a progress bar and a Cancel button.
function sendWithProgress(crab, args, password, look) {
  const ui = progressWindow(look)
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
    call(ui.win, 'close')
    return { code: 1, out: '', err: 'crab: could not start ' + crab }
  }

  while (task.running) {
    pump(0.15)
    if (ui.cancelled) { call(task, 'terminate'); call(task, 'waitUntilExit'); break } // crab resumes from its saved state next time
    const log = read(errPath)
    if (log) showProgress(ui, log, look.secret) // empty: read mid-character, keep the last state
  }
  call(ui.win, 'close')
  const res = { code: task.terminationStatus, out: read(outPath), err: read(errPath), cancelled: ui.cancelled }
  fm.removeItemAtPathError(outPath, null)
  fm.removeItemAtPathError(errPath, null)
  return res
}

// progressWindow shows the window of sendWithProgress; ui.cancelled turns true on Cancel.
function progressWindow({ icon, what, secret }) {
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

  const ui = { win, bar, detail, extra, cancelled: false }
  ObjC.registerSubclass({ name: 'CrabS3Cancel', methods: { 'cancel:': { types: ['void', ['id']], implementation: () => { ui.cancelled = true } } } })
  cancelTarget = $.CrabS3Cancel.alloc.init
  const cancel = add($.NSButton.buttonWithTitleTargetAction('Cancel', cancelTarget, 'cancel:'), W - 110, 12, 90, 28)
  cancel.keyEquivalent = '\x1b'
  call(win, 'center')
  win.makeKeyAndOrderFront(null)
  app.activateIgnoringOtherApps(true)
  return ui
}

// showProgress puts what crab printed so far into the window.
function showProgress(ui, log, secret) {
  const p = parseProgress(log)
  ui.detail.stringValue = p.detail || (secret ? 'Sending…' : p.step)
  ui.extra.stringValue = p.extra || ''
  if (p.fraction === undefined) {
    if (!ui.bar.indeterminate) { ui.bar.indeterminate = true; ui.bar.startAnimation(null) } // finishing: no byte count to show
    return
  }
  if (ui.bar.indeterminate) { ui.bar.stopAnimation(null); ui.bar.indeterminate = false }
  ui.bar.doubleValue = Math.min(99, p.fraction * 100)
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
  call(f, 'sizeToFit')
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
  if (t.running) call(t, 'terminate') // its output is small, so the pipes cannot fill and block it meanwhile
  const o = out.fileHandleForReading.readDataToEndOfFile, e = err.fileHandleForReading.readDataToEndOfFile
  call(t, 'waitUntilExit')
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
