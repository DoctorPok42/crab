# 🦀 crab

Send files and secrets to your [CrabS3](https://github.com/DoctorPok42/CrabS3) instance from the terminal.

> Work in progress: `crab login` and `crab send` work. `crab secret` is coming.

## Install

```sh
go install github.com/DoctorPok42/crab@latest
```

A Homebrew package (`brew install doctorpok42/tap/crab`) will come with the first release.

## Log in

1. In the CrabS3 web UI, open your profile page (`/me`) and create an access token with the `write` scope.
2. Run:

```sh
crab login --url https://crabs3.example.com
```

`crab` checks the token against the instance, then saves:
- the token in the system keychain (macOS Keychain, Windows Credential Manager, or Secret Service on Linux);
- the URL in `crab/config.json`, in your user config folder.

Plain `http://` is refused except on `localhost`, so the token never travels in clear.

## Send files

```sh
crab send report.zip --expire 7d --max 3
crab send photos/*.jpg notes.pdf          # several files, one link
crab send contract.pdf --password --email bob@example.com --message "Signed copy"
```

- Prints the share link (alone on stdout, so `link=$(crab send …)` works) and copies it to the clipboard.
- `--expire` is in whole days, `--max` is a download count. Leave them out to use the instance defaults.
- `--password` asks for it twice, hidden. In CI, set `CRAB_PASSWORD` instead. A password shorter than the instance minimum is refused before anything is sent.
- `--email` sends the link to someone; `--message` adds a note.
- **Connection dropped, or Ctrl-C?** Nothing shows on the instance yet: files appear only once the whole batch is sent. Run the same command again: only the missing parts are sent, and the link stays the same. Never rerun it? The instance cleans up unfinished uploads by itself.
- If the instance already has the same content, nothing is re-sent.

In a terminal you get a live progress bar (speed, time left, and the whole batch when there are several files); in CI or a log file, plain lines. Several files end with a single summary line: add `-v` for one line per file. `NO_COLOR=1` turns colors off.

Folders are refused: send their files (`crab send site/*`) or an archive. Two files with the same name are refused too, since the link only shows names.

## In CI

There is no keychain in CI. Set both variables instead (one alone is an error); they take priority over a saved login:

```sh
export CRAB_URL=https://crabs3.example.com
export CRAB_TOKEN=...
export CRAB_PASSWORD=...   # only for send --password
```

## Develop

```sh
go test ./...
```

The API `crab` uses is documented in [CrabS3/doc/api-cli.md](https://github.com/DoctorPok42/CrabS3/blob/main/doc/api-cli.md).
