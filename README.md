# 🦀 crab

Send files and secrets to your [CrabS3](https://github.com/DoctorPok42/CrabS3) instance from the terminal.

> Work in progress: only `crab login` exists for now. `send` and `secret` are coming.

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

## In CI

There is no keychain in CI. Set both variables instead (one alone is an error); they take priority over a saved login:

```sh
export CRAB_URL=https://crabs3.example.com
export CRAB_TOKEN=...
```

## Develop

```sh
go test ./...
```

The API `crab` uses is documented in [CrabS3/doc/api-cli.md](https://github.com/DoctorPok42/CrabS3/blob/main/doc/api-cli.md).
