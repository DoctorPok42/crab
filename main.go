// crab sends files and secrets to a CrabS3 instance.
package main

import (
	"fmt"
	"io"
	"os"
	"runtime/debug"
)

var version = "dev" // set by GoReleaser

const usage = `crab: send files and secrets to CrabS3

Usage:
  crab login [--url URL] [--insecure-storage]
                           save your instance URL and access token (keychain, else config file)
  crab send FILE|FOLDER... [--name NAME] [--expire 7d] [--max 3] [--password] [--email ADDR [--message TEXT]] [--jobs 4] [-v] [--progress json]
                           upload files and folders under one link, print and copy it; rerun to resume
  crab secret [FILE] [--expire 1d] [--views 1] [--password]
                           store a short text (typed, piped or from FILE), print and copy its link
  crab limits              show what the instance accepts: file size, file count, types, expiry choices…
  crab version

Environment (CI, no keychain):
  CRAB_URL, CRAB_TOKEN     both set: used instead of the saved login
  CRAB_PASSWORD            password for --password, instead of asking
`

func main() {
	if bi, ok := debug.ReadBuildInfo(); ok && version == "dev" && bi.Main.Version != "" && bi.Main.Version != "(devel)" {
		version = bi.Main.Version // go install …@vX.Y.Z
	}
	if err := run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, newConsole(os.Stderr).paint("31", "crab:"), err)
		os.Exit(1)
	}
}

func run(args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		fmt.Fprint(stdout, usage)
		return nil
	}
	switch args[0] {
	case "login":
		return login(args[1:], stdin, stdout)
	case "send":
		return send(args[1:], stdin, stdout, stderr)
	case "secret":
		return secret(args[1:], stdin, stdout, stderr)
	case "limits":
		return limits(args[1:], stdout, stderr)
	case "version", "--version":
		fmt.Fprintln(stdout, version)
		return nil
	case "help", "-h", "--help":
		fmt.Fprint(stdout, usage)
		return nil
	}
	return fmt.Errorf("unknown command %q, see crab help", args[0])
}
