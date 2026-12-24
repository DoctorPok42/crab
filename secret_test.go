package main

import (
	"bytes"
	"io"
	"runtime"
	"strings"
	"testing"
	"time"
)

func secretCmd(stdin string, args ...string) (stdout string, err error) {
	var out bytes.Buffer
	err = run(append([]string{"secret"}, args...), strings.NewReader(stdin), &out, io.Discard)
	return out.String(), err
}

func TestSecretFromPipe(t *testing.T) {
	setup(t)
	f, srv := newFake(t, 100)

	out, err := secretCmd("hunter2\n")
	if err != nil {
		t.Fatal(err)
	}
	if out != srv.URL+"/secret/sec-1\n" {
		t.Errorf("stdout = %q", out)
	}
	// echo's newline is dropped; one view and one day by default, like the web UI.
	if f.secret["content"] != "hunter2" || f.secret["maxViews"] != float64(1) {
		t.Errorf("body = %v", f.secret)
	}
	if f.count("settings") != 0 {
		t.Errorf("one view never exceeds a cap, yet the settings were read: %v", f.calls)
	}
	exp, err := time.Parse(time.RFC3339, f.secret["expiresAt"].(string))
	if err != nil || exp.Sub(time.Now()) < 23*time.Hour || exp.Sub(time.Now()) > 25*time.Hour {
		t.Errorf("expiresAt = %v, %v", f.secret["expiresAt"], err)
	}
	if _, ok := f.secret["password"]; ok {
		t.Errorf("password sent without --password: %v", f.secret)
	}
}

func TestSecretFromFileKeepsContentAsIs(t *testing.T) {
	setup(t)
	f, _ := newFake(t, 100)
	key := "-----BEGIN OPENSSH PRIVATE KEY-----\nabc\n-----END OPENSSH PRIVATE KEY-----\n"
	path := writeFile(t, "id_ed25519", key)

	if _, err := secretCmd("", path, "--expire", "7d", "--views", "3"); err != nil {
		t.Fatal(err)
	}
	// A private key without its final newline is invalid for ssh: a file goes byte for byte.
	if f.secret["content"] != key || f.secret["maxViews"] != float64(3) {
		t.Errorf("body = %v", f.secret)
	}
	exp, _ := time.Parse(time.RFC3339, f.secret["expiresAt"].(string))
	if exp.Sub(time.Now()) < 6*24*time.Hour {
		t.Errorf("expiresAt = %v", f.secret["expiresAt"])
	}
}

func TestSecretWithPassword(t *testing.T) {
	setup(t)
	f, _ := newFake(t, 100)
	t.Setenv("CRAB_PASSWORD", "correct horse")

	if _, err := secretCmd("s3cr3t", "--password"); err != nil {
		t.Fatal(err)
	}
	if f.secret["password"] != "correct horse" {
		t.Errorf("body = %v", f.secret)
	}
}

func TestSecretRejectsBadInput(t *testing.T) {
	setup(t)
	f, _ := newFake(t, 100)
	text := writeFile(t, "a.txt", "ok")
	cases := map[string]struct {
		stdin string
		args  []string
	}{
		"empty pipe":     {"", nil},
		"blank pipe":     {"  \n", nil},
		"pipe too big":   {strings.Repeat("x", maxSecretSize+1), nil},
		"file too big":   {"", []string{writeFile(t, "big.txt", strings.Repeat("x", maxSecretSize+1))}},
		"binary file":    {"", []string{writeFile(t, "a.bin", "\xff\xfe\x00")}},
		"utf-16 file":    {"", []string{writeFile(t, "notepad.txt", "a\x00b\x00")}},
		"folder":         {"", []string{t.TempDir()}},
		"missing":        {"", []string{"/nope/missing.txt"}},
		"two files":      {"", []string{text, text}},
		"zero views":     {"x", []string{"--views", "0"}},
		"hours":          {"x", []string{"--expire", "12h"}},
		"no tty, no env": {"x", []string{"--password"}},
	}
	for name, c := range cases {
		if _, err := secretCmd(c.stdin, c.args...); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if f.secret != nil {
		t.Errorf("a refused secret reached the server: %v", f.secret)
	}
}

func TestSecretAtTheSizeLimitIsAccepted(t *testing.T) {
	setup(t)
	f, _ := newFake(t, 100)
	path := writeFile(t, "limit.txt", strings.Repeat("x", maxSecretSize))
	if _, err := secretCmd("", path); err != nil {
		t.Fatal(err)
	}
	if len(f.secret["content"].(string)) != maxSecretSize {
		t.Errorf("content length = %d", len(f.secret["content"].(string)))
	}
}

func TestSecretRefusesMoreViewsThanTheInstanceAllows(t *testing.T) {
	setup(t)
	f, _ := newFake(t, 100)
	f.maxViews = 1

	_, err := secretCmd("x", "--views", "3")
	if err == nil || !strings.Contains(err.Error(), "at most 1 view") {
		t.Fatalf("err = %v", err)
	}
	if f.secret != nil {
		t.Errorf("sent anyway: %v", f.secret)
	}
	if _, err := secretCmd("x", "--views", "1"); err != nil {
		t.Errorf("--views at the cap refused: %v", err)
	}
}

// A device reports a size of 0: reading it whole would never end.
func TestSecretStopsReadingAnEndlessFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no /dev/zero")
	}
	setup(t)
	newFake(t, 100)

	done := make(chan error, 1)
	go func() { _, err := secretCmd("", "/dev/zero"); done <- err }()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "too big") {
			t.Errorf("err = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("still reading /dev/zero after 5 s")
	}
}
