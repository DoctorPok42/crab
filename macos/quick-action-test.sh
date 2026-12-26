#!/bin/sh
# Checks how the Finder Quick Action reads crab's output: the <parse> part of its script, run with JXA.
# macOS only: macos/quick-action-test.sh
set -eu
wf="$(dirname "$0")/Send with CrabS3.workflow/Contents/document.wflow"
# The whole script must compile: a typo anywhere would leave the right-click doing nothing.
plutil -extract actions.0.action.ActionParameters.COMMAND_STRING raw "$wf" | sed -n '/^exec /,/^JS$/p' | sed '1d;$d' | osacompile -l JavaScript -o /dev/null
{
  plutil -extract actions.0.action.ActionParameters.COMMAND_STRING raw "$wf" | sed -n '/<parse>/,/<\/parse>/p'
  cat <<'JS'
function eq(got, want, what) {
  if (JSON.stringify(got) !== JSON.stringify(want)) throw new Error(what + ': got ' + JSON.stringify(got) + ', want ' + JSON.stringify(want))
}
function run() {
  eq(parseLimits('Instance                   https://x\nExpiry choices (--expire)  1, 7, 14, 21, 30 days\nDefault expiry             7 days\nFile password              at least 8 characters\n'),
    { choices: [1, 7, 14, 21, 30], defaultDays: 7, minPassword: 8 }, 'limits')
  eq(parseLimits('Instance  https://x\nDefault expiry  set per transfer\n'), { choices: [], minPassword: 0 }, 'limits, none told')
  eq(bytes('213 B'), 213, 'bytes')
  eq(bytes('12.5 MB'), 12500000, 'MB')
  eq(parseProgress(''), { step: 'Preparing…' }, 'nothing yet')
  eq(parseProgress('› big.iso 40.0 MB\n'), { step: 'Checking files…' }, 'hashing')
  eq(parseProgress('› big.iso 40.0 MB\n✓ Hashed 40.0 MB in 1s\n  send part 1/4 · 10.0 MB / 40.0 MB\n  send part 2/4 · 20.0 MB / 40.0 MB\n'),
    { step: 'Sending…', fraction: 0.5, detail: '20.0 MB of 40.0 MB' }, 'one file')
  eq(parseProgress('› 2 files left out (hidden, empty, unreadable or special)\n› 4 files 3.0 MB\n✓ Hashed 3.0 MB in 0s\n✓ Sent a.txt 1.0 MB\n  b.bin part 1/3\n✓ c.txt already on the server\n'),
    { step: 'Sending…', fraction: 0.5, detail: '2 of 4 files' }, 'several files')
  eq(parseFailure('› a 1 B\n✓ Hashed 1 B in 0s\ncrab: not logged in: run crab login\n'), 'not logged in: run crab login', 'failure')
  eq(parseFailure('killed\n'), 'killed', 'failure without crab: line')
  return 'ok'
}
JS
} | osascript -l JavaScript -
