# 🦀 crab

Send files and secrets to your [CrabS3](https://github.com/DoctorPok42/CrabS3) instance from the terminal.

## Install

**macOS** (or Linux with Homebrew):

```sh
brew install doctorpok42/tap/crab
```

**Linux and macOS, one line** (downloads the latest release and checks its checksum; installs to `/usr/local/bin`, or `~/.local/bin` without the rights):

```sh
curl -fsSL https://raw.githubusercontent.com/DoctorPok42/crab/main/install.sh | sh
```

`CRAB_VERSION=0.3.0` picks a version, `CRAB_INSTALL_DIR=…` a folder. Read [install.sh](install.sh) first if you prefer.

**Linux packages**, attached to each [release](https://github.com/DoctorPok42/crab/releases) (amd64 and arm64):

```sh
sudo apt install ./crab_*_linux_amd64.deb                    # Debian, Ubuntu
sudo dnf install ./crab_*_linux_amd64.rpm                    # Fedora, RHEL
sudo pacman -U ./crab_*_linux_amd64.pkg.tar.zst              # Arch
sudo apk add --allow-untrusted ./crab_*_linux_amd64.apk      # Alpine (the package is not signed)
```

They do not update themselves: install the next one the same way.

**Anywhere else**: a binary from [Releases](https://github.com/DoctorPok42/crab/releases), or `go install github.com/DoctorPok42/crab@latest`.

Releases are cut by pushing a `v*` tag: `.github/workflows/release.yml` runs GoReleaser (`.goreleaser.yaml`), which publishes the binaries and Linux packages and updates [homebrew-tap](https://github.com/DoctorPok42/homebrew-tap).

## Log in

1. In the CrabS3 web UI, open your profile page (`/me`) and create an access token with the `write` scope.
2. Run:

```sh
crab login --url https://crabs3.example.com
```

`crab` checks the token against the instance, then saves:
- the token in the system keychain (macOS Keychain, Windows Credential Manager, or Secret Service on Linux);
- the URL in `crab/config.json`, in your user config folder.

**No keychain** (a Linux server, a container, an SSH session): like `gh`, crab stores the token in that same `config.json` instead, readable only by you (mode 600), and says so. `--insecure-storage` does this on purpose. A later `crab login` on a machine with a keychain moves the token back into it.

Plain `http://` is refused except on `localhost`, so the token never travels in clear.

## Send files

```sh
crab send report.zip --expire 7d --max 3
crab send photos/*.jpg notes.pdf          # several files, one link
crab send site/                           # a whole folder, tree kept
crab send contract.pdf --password --email bob@example.com --message "Signed copy"
```

- Prints the share link (alone on stdout, so `link=$(crab send …)` works) and copies it to the clipboard.
- `--expire` is in whole days, `--max` is a download count. Leave them out to use the instance defaults.
- `--name` names the shared folder, as on the site. Leave it out or blank and the instance shows the folder id.
- `--password` asks for it twice, hidden. In CI, set `CRAB_PASSWORD` instead. A password shorter than the instance minimum is refused before anything is sent.
- `--email` sends the link to someone; `--message` adds a note.
- **Connection dropped, or Ctrl-C?** Nothing shows on the instance yet: files appear only once the whole batch is sent. Run the same command again: only the missing parts are sent, and the link stays the same. Never rerun it? The instance cleans up unfinished uploads by itself.
- If the instance already has the same content, nothing is re-sent.
- `--progress json` swaps the progress bar for one JSON line per update on stderr, for a program that draws its own (the Finder action does): `{"phase":"send","done":10,"total":40,"files":1,"filesTotal":4}`. `phase` is `hash`, `send`, then `finish` while the instance completes the files (`done` and `total` count files then, not bytes); `files` and `filesTotal` appear for several files, and `rate` (bytes a second) and `eta` (seconds left) once the speed can be measured. The text lines stay as they are.
- Up to 4 requests are in flight at once (`--jobs`): several small files together, or several parts of a big one. A batch is finished 4 files at a time too. `--jobs 1` sends one thing at a time on a slow or shared link, `--jobs 8` pushes a fast one harder (up to 16).

In a terminal you get one live progress bar (speed, time left, files done out of the total); in CI or a log file, plain lines. Several files end with a single summary line: add `-v` for one line per file. `NO_COLOR=1` turns colors off.

A folder sends every file under it, named by its path (`site/css/main.css`), so the download ZIP rebuilds the tree. Hidden files and folders (`.git`, `.DS_Store`), empty or unreadable files and symlinks inside it are left out, and crab says how many. The folder itself may be a symlink. A path over 4000 characters once escaped is refused (accents and non-Latin letters count 6 to 9 each). Two files with the same name are refused, since the link only shows names.

Before hashing or sending anything, crab checks the instance settings: file size, files per transfer, allowed and blocked types, the `--expire` choices, maintenance. What the instance would refuse halfway is refused at once, every problem listed together. An instance that does not tell its settings is left to judge each file itself.

## From the Finder (macOS)

Right-click files or folders, then **Quick Actions**:

- **Send with CrabS3**: `crab send`. A window shows what you send and asks for the folder name (filled in when you send one folder), the expiry (the instance's choices), the most downloads, an email to send the link to, and a password typed twice. Everything but the expiry is optional.
- **Share secret with CrabS3**: `crab secret`, for one small text file such as a `.env` or a key. It asks for the expiry, how many times the secret can be opened (up to the instance's limit) and an optional password.

Both then follow the same steps:

1. A wrong value (a password under the instance minimum or two that differ, a count that is not a number, an email without `@`) is caught in the window, with the field to fix.
2. A progress window follows the upload: bytes sent, and files done when there are several. **Cancel** stops it; send again and crab resumes where it stopped.
3. A last window shows the link, already on the clipboard, with **Open Link**. If crab refuses, its message shows instead.

- Homebrew installs both with crab. Otherwise, double-click a `.workflow` from `macos/` (in the release archive or this repository) and choose Install, or copy it to `~/Library/Services`. The action needs the `crab` of the same release.
- They run the `crab` you installed and your saved `crab login`: log in once in a terminal first. They look for crab in `/opt/homebrew/bin`, `/usr/local/bin`, `~/.local/bin` and `~/go/bin`.
- Not in the menu? Turn it on in System Settings › Keyboard › Keyboard Shortcuts › Services › Files and Folders.
- Both run `macos/quick-action.js` (JavaScript for macOS, JXA). Edit that file, then run `macos/build.sh` to write it into the two workflows. `macos/quick-action-test.sh` fails when they are out of date.

## Instance limits

```sh
crab limits
```

Shows what your instance accepts, as set by its admin: maximum file size, files per transfer, allowed and blocked types, the expiry choices for `--expire`, the defaults when you leave `--expire` and `--max` out, the minimum file password length, the most views for a secret, and whether maintenance is on.

## Share a secret

A secret is a short text shown once (or `--views` times), then gone.

```sh
echo "db password" | crab secret                # from a pipe
crab secret .env --expire 3d --views 2          # from a file
crab secret --password                          # typed, hidden (one line)
```

- Defaults: expires in 1 day, opened once. `--expire` is in whole days.
- From a file, the content goes as is: a private key keeps its final newline. From a pipe, the newline `echo` adds is dropped.
- Text only, up to 64 kB. For anything bigger or binary, use `crab send --password`.
- With a pipe, `--password` reads `CRAB_PASSWORD`, since stdin is taken.
- CrabS3 stores secrets as plain text on the server: it hides them from the link's visitors, not from the instance's admin.

## In CI

There is no keychain in CI. Set both variables instead (one alone is an error); they take priority over a saved login:

```sh
export CRAB_URL=https://crabs3.example.com
export CRAB_TOKEN=...
export CRAB_PASSWORD=...   # only for --password
```

## Develop

```sh
go test ./...               # unit tests, against a fake CrabS3
macos/quick-action-test.sh  # the Finder Quick Actions: compile, parse crab's output, workflows up to date (macOS)
e2e/run.sh                  # end-to-end, against a real one
```

`e2e/run.sh` starts a throwaway CrabS3 (Postgres, RustFS and the `doctorpok/crabs3:latest` image, see `e2e/compose.yml`) with Kiri, or Docker when Kiri is not installed. It seeds a user and a token, runs the real `crab` binary against it, then removes everything.

- `KEEP=1 e2e/run.sh` leaves the stack up to poke at it on <http://localhost:3300> (not 3000, so it runs next to a CrabS3 dev server).
- `CRABS3_IMAGE=doctorpok/crabs3:<sha> e2e/run.sh` tests another published CrabS3 build. For one built locally, add `CRABS3_PLATFORM=linux/arm64 CRAB_E2E_PULL=0` (on Apple Silicon).
- The stack needs CrabS3 with `S3_STORAGE_CLASS` support: RustFS refuses CrabS3's default storage class.
- CI runs it on every pull request and every Monday, to catch a CrabS3 change that breaks crab.

The API `crab` uses is documented in [CrabS3/doc/api-cli.md](https://github.com/DoctorPok42/CrabS3/blob/main/doc/api-cli.md).
