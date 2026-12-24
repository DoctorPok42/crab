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
  crab login [--url URL]   save your instance URL and access token
  crab version

Environment (CI, no keychain):
  CRAB_URL, CRAB_TOKEN     both set: used instead of the saved login
`

func main() {
	if bi, ok := debug.ReadBuildInfo(); ok && version == "dev" && bi.Main.Version != "" && bi.Main.Version != "(devel)" {
		version = bi.Main.Version // go install …@vX.Y.Z
	}
	if err := run(os.Args[1:], os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "crab:", err)
		os.Exit(1)
	}
}

func run(args []string, stdin io.Reader, stdout io.Writer) error {
	if len(args) == 0 {
		fmt.Fprint(stdout, usage)
		return nil
	}
	switch args[0] {
	case "login":
		return login(args[1:], stdin, stdout)
	case "version", "--version":
		fmt.Fprintln(stdout, version)
		return nil
	case "help", "-h", "--help":
		fmt.Fprint(stdout, usage)
		return nil
	}
	return fmt.Errorf("unknown command %q, see crab help", args[0])
}
