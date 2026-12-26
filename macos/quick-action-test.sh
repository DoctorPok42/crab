#!/bin/sh
# Checks the Finder Quick Actions: the script compiles, how it reads crab's output, and the workflows match
# macos/quick-action.js. macOS only: macos/quick-action-test.sh
set -eu
here=$(cd "$(dirname "$0")" && pwd)
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

# A typo anywhere would leave the right-click doing nothing.
osacompile -l JavaScript -o /dev/null <"$here/quick-action.js"

# The workflows are generated: a stale one would run an old script.
cp -R "$here" "$tmp/macos"
"$tmp/macos/build.sh"
diff -r "$here" "$tmp/macos" >/dev/null || { echo "a workflow is out of date: run macos/build.sh" >&2; exit 1; }

{
  sed -n '/<parse>/,/<\/parse>/p' "$here/quick-action.js"
  cat <<'JS'
function eq(got, want, what) {
  if (JSON.stringify(got) !== JSON.stringify(want)) throw new Error(what + ': got ' + JSON.stringify(got) + ', want ' + JSON.stringify(want))
}
function run() {
  eq(parseLimits('Instance                   https://x\nExpiry choices (--expire)  1, 7, 14, 21, 30 days\nDefault expiry             7 days\nFile password              at least 8 characters\nSecret views (--views)     up to 5\n'),
    { choices: [1, 7, 14, 21, 30], defaultDays: 7, minPassword: 8, maxViews: 5 }, 'limits')
  eq(parseLimits('Instance  https://x\nDefault expiry  set per transfer\nSecret views (--views)  no limit\n'), { choices: [], minPassword: 0, maxViews: 0 }, 'limits, none told')
  eq(parseProgress(''), { step: 'Preparing…' }, 'nothing yet')
  eq(parseProgress('› big.iso 40.0 MB\n'), { step: 'Checking files…' }, 'before the first event')
  eq(parseProgress('› big.iso 40.0 MB\n{"phase":"hash","done":10,"total":40}\n'), { step: 'Checking files…' }, 'hashing')
  eq(parseProgress('{"phase":"hash","done":40,"total":40}\n✓ Hashed 40 B in 0s\n{"phase":"send","done":20000000,"total":40000000}\n'),
    { step: 'Sending…', fraction: 0.5, detail: '20.0 MB of 40.0 MB' }, 'one file')
  eq(parseProgress('{"phase":"send","done":1500,"total":3000,"files":2,"filesTotal":4}\n{"phase":"send","done":15'),
    { step: 'Sending…', fraction: 0.5, detail: '1.5 kB of 3.0 kB · 2 of 4 files' }, 'several files, last line cut')
  eq(parseProgress('{"phase":"send","done":1500000,"total":3000000,"rate":150000,"eta":90}\n'),
    { step: 'Sending…', fraction: 0.5, detail: '1.5 MB of 3.0 MB', extra: '150.0 kB/s · 1m30s left' }, 'speed and time left')
  eq([duration(5), duration(90), duration(3600 + 5 * 60)], ['5s', '1m30s', '1h05m'], 'durations')
  eq(parseProgress('{"phase":"send","done":40,"total":40,"files":4,"filesTotal":4}\n{"phase":"finish","done":3,"total":12}\n'),
    { step: 'Finishing…', detail: 'Finishing on the instance · 3 of 12 files' }, 'finishing several files')
  eq(parseProgress('{"phase":"finish","done":0,"total":1}\n'), { step: 'Finishing…', detail: 'Finishing on the instance…' }, 'finishing one file')
  eq(parseFailure('› a 1 B\n✓ Hashed 1 B in 0s\ncrab: not logged in: run crab login\n'), 'not logged in: run crab login', 'failure')
  eq(parseFailure('killed\n'), 'killed', 'failure without crab: line')
  eq(checkForm({ password: 'abc', confirm: 'abc', max: '', email: '' }, { minPassword: 8 }, false), { error: 'The password needs at least 8 characters.', errorKey: 'password' }, 'short password')
  eq(checkForm({ password: 'abc', confirm: 'abc', views: '9' }, { minPassword: 8, maxViews: 5 }, true), { error: 'This instance allows at most 5 views.', errorKey: 'views' }, 'secrets: no password minimum, views over the cap')
  eq(checkForm({ password: '', confirm: '', max: '0', email: '' }, { minPassword: 0 }, false), { error: 'Max downloads must be a whole number above 0.', errorKey: 'max' }, 'max downloads')
  eq(checkForm({ password: '', confirm: '', max: '3', email: 'bob' }, { minPassword: 0 }, false), { error: 'That email address looks wrong.', errorKey: 'email' }, 'email')
  eq(checkForm({ password: 'x', confirm: 'y', max: '', email: '' }, { minPassword: 0 }, false), { error: 'The passwords differ.', errorKey: 'confirm' }, 'passwords differ')
  eq(checkForm({ password: '', confirm: '', max: '3', email: 'bob@x.io', views: '2' }, { minPassword: 0 }, false), undefined, 'valid form')
  eq(expiryChoices({ choices: [1, 7, 30], defaultDays: 7 }, false), { days: [1, 7, 30], titles: ['1 day', '7 days (default)', '30 days'], first: 1 }, 'expiry from the instance')
  eq(expiryChoices({ choices: [] }, false), { days: [null, 1, 7, 14, 30], titles: ['Instance default', '1 day', '7 days', '14 days', '30 days'], first: 0 }, 'expiry, none listed')
  eq(expiryChoices({ choices: [1, 7], defaultDays: 7 }, true).titles, ['1 day (default)', '3 days', '7 days', '14 days', '30 days'], 'secret expiry')
  eq(crabArgs({ views: '2', days: 3, password: 'x' }, true), ['secret', '--views', '2', '--expire', '3', '--password'], 'secret args')
  eq(crabArgs({ name: 'n', max: '3', email: 'a@b.io' }, false), ['send', '--progress', 'json', '--name', 'n', '--max', '3', '--email', 'a@b.io'], 'send args, instance expiry')
  return 'ok'
}
JS
} | osascript -l JavaScript -
