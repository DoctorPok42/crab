package main

import (
	"bufio"
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const secretUsage = "usage: crab secret [FILE] [--expire 1d] [--views 1] [--password]"

// maxSecretSize guards against sending a big file as a secret by mistake: secrets are short text,
// shown in a web page. CrabS3 itself sets no limit.
const maxSecretSize = 64 << 10

// secret stores a short text (typed, piped or read from a file) and prints a link that shows it once.
func secret(args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	o, err := parseSecretArgs(args, stderr)
	if errors.Is(err, flag.ErrHelp) {
		return nil
	}
	if err != nil {
		return err
	}
	base, token, err := loadLogin()
	if err != nil {
		return err
	}
	c := newClient(base, token)
	// The server lowers --views to its cap without saying so: refuse instead of printing a wrong count.
	// A cap is at least 1, so the default --views 1 needs no request.
	if o.views > 1 {
		if maxViews, ok := c.setting("security_secret_max_views"); ok && o.views > maxViews {
			return fmt.Errorf("this instance allows at most %d view(s) per secret", maxViews)
		}
	}

	content, err := readSecretContent(o.file, stdin, stderr)
	if err != nil {
		return err
	}
	body := map[string]any{
		"content":   content,
		"expiresAt": time.Now().Add(time.Duration(o.days) * 24 * time.Hour).UTC().Format(time.RFC3339),
		"maxViews":  o.views,
	}
	if o.password {
		// The server checks the length itself and stores nothing on refusal: no need to check first.
		if body["password"], err = askPassword(stdin, stderr); err != nil {
			return err
		}
	}

	var res struct {
		ID string `json:"id"`
	}
	if err := c.postJSON("/api/secret/upload", body, &res); err != nil {
		return err
	}
	if res.ID == "" {
		return errors.New("the instance did not return a secret id")
	}

	con := newConsole(stderr)
	link := base + "/secret/" + res.ID
	if copyToClipboard(link) {
		con.ok("Link copied to the clipboard")
	}
	con.info("%s", con.dim(secretSummary(o)))
	fmt.Fprintln(stdout, newConsole(stdout).paint("1;4", link))
	return nil
}

type secretOptions struct {
	file     string // empty: read stdin
	days     int
	views    int
	password bool
}

func parseSecretArgs(args []string, stderr io.Writer) (secretOptions, error) {
	var o secretOptions
	fs := flag.NewFlagSet("secret", flag.ContinueOnError)
	fs.SetOutput(stderr)
	expire := fs.String("expire", "1d", "expiry in days, e.g. 7d")
	// Default 1, like the web UI: left out, the server would allow as many views as the instance cap.
	fs.IntVar(&o.views, "views", 1, "how many times the secret can be opened")
	fs.BoolVar(&o.password, "password", false, "protect the link with a password (asked, or read from CRAB_PASSWORD)")

	paths, err := parsePositionals(fs, args)
	if err != nil {
		return o, err
	}
	if len(paths) > 1 {
		return o, errors.New(secretUsage)
	}
	if len(paths) == 1 {
		o.file = paths[0]
	}
	if o.days, err = parseDays(*expire); err != nil {
		return o, err
	}
	if o.views < 1 {
		return o, errors.New("--views must be at least 1")
	}
	return o, nil
}

// readSecretContent reads the secret from a file (as is), a pipe (minus the newline echo adds),
// or the terminal (one hidden line).
func readSecretContent(file string, stdin io.Reader, stderr io.Writer) (string, error) {
	var data []byte
	var err error
	switch f, isFile := stdin.(*os.File); {
	case file != "":
		data, err = readSmallFile(file)
	case isFile && newConsole(f).tty:
		fmt.Fprint(stderr, "Secret (one line, hidden): ")
		var line string
		line, err = readSecret(stdin, bufio.NewReader(stdin))
		fmt.Fprintln(stderr)
		data = []byte(line)
	default:
		data, err = readAtMost(stdin)
		data = []byte(strings.TrimSuffix(strings.TrimSuffix(string(data), "\n"), "\r"))
	}
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(string(data)) == "" {
		return "", errors.New("the secret is empty")
	}
	if !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 { // NUL is valid UTF-8, but Postgres text refuses it
		return "", errors.New("this is not text: a secret is shown in a web page; send binary files with crab send --password")
	}
	return string(data), nil
}

// readSmallFile does not trust the file size: devices (/dev/urandom) and pipes (<(cmd)) report 0.
func readSmallFile(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if info, err := f.Stat(); err == nil && info.IsDir() {
		return nil, errors.New(path + " is a folder")
	}
	return readAtMost(f)
}

// readAtMost reads up to the secret size limit, never more, so an endless input cannot fill the memory.
func readAtMost(r io.Reader) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxSecretSize+1))
	if len(data) > maxSecretSize {
		return nil, tooBigForASecret()
	}
	return data, err
}

func tooBigForASecret() error {
	return fmt.Errorf("too big for a secret (max %d kB): send it with crab send --password", maxSecretSize>>10)
}

func secretSummary(o secretOptions) string {
	s := []string{fmt.Sprintf("expires in %d day(s)", o.days), strconv.Itoa(o.views) + " view(s)"}
	if o.password {
		s = append(s, "password protected")
	}
	return strings.Join(s, " · ")
}
