package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zalando/go-keyring"
)

// isolate gives each test empty config and cache dirs and an in-memory keychain.
func isolate(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("AppData", dir)
	t.Setenv("XDG_CACHE_HOME", dir)
	t.Setenv("LocalAppData", dir)
	t.Setenv("CRAB_URL", "")
	t.Setenv("CRAB_TOKEN", "")
	keyring.MockInit()
}

// fakeInstance answers /api/auth/me for the token "good" only, like CrabS3.
func fakeInstance(t *testing.T) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/auth/me" || r.Method != http.MethodGet {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") != "Bearer good" {
			w.WriteHeader(http.StatusUnauthorized)
			w.Write([]byte(`{"error":"Unauthorized"}`))
			return
		}
		w.Write([]byte(`{"id":1,"email":"me@test"}`))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestLoginSavesURLAndToken(t *testing.T) {
	isolate(t)
	srv := fakeInstance(t)
	var out bytes.Buffer

	err := run([]string{"login"}, strings.NewReader(srv.URL+"/\ngood\n"), &out, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "as me@test") {
		t.Errorf("output = %q", out.String())
	}

	url, token, err := loadLogin()
	if err != nil || url != srv.URL || token != "good" {
		t.Errorf("loadLogin() = %q, %q, %v", url, token, err)
	}
}

func TestLoginRejectsBadTokenAndSavesNothing(t *testing.T) {
	isolate(t)
	srv := fakeInstance(t)

	err := run([]string{"login", "--url", srv.URL}, strings.NewReader("bad\n"), &bytes.Buffer{}, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "token rejected") {
		t.Fatalf("err = %v", err)
	}
	if _, _, err := loadLogin(); err == nil {
		t.Error("a rejected token was saved")
	}
}

func TestLoginRefusesNonCrabS3Answer(t *testing.T) {
	isolate(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("<html>not crabs3</html>"))
	}))
	defer srv.Close()

	err := run([]string{"login", "--url", srv.URL}, strings.NewReader("good\n"), &bytes.Buffer{}, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "CrabS3 instance") {
		t.Fatalf("err = %v", err)
	}
}

func TestEnvOverridesSavedLogin(t *testing.T) {
	isolate(t)
	t.Setenv("CRAB_URL", "https://ci.example.com/")
	t.Setenv("CRAB_TOKEN", "ci-token")

	url, token, err := loadLogin()
	if err != nil || url != "https://ci.example.com" || token != "ci-token" {
		t.Errorf("loadLogin() = %q, %q, %v", url, token, err)
	}
}

func TestEnvNeedsBothVariables(t *testing.T) {
	isolate(t)
	t.Setenv("CRAB_TOKEN", "ci-token")

	if _, _, err := loadLogin(); err == nil || !strings.Contains(err.Error(), "CRAB_URL") {
		t.Errorf("err = %v", err)
	}
}

func TestLoginHelpIsNotAnError(t *testing.T) {
	var out bytes.Buffer
	if err := run([]string{"login", "-h"}, strings.NewReader(""), &out, io.Discard); err != nil {
		t.Errorf("err = %v", err)
	}
	if !strings.Contains(out.String(), "-url") {
		t.Errorf("help = %q", out.String())
	}
}

func TestNotLoggedIn(t *testing.T) {
	isolate(t)
	if _, _, err := loadLogin(); err == nil || !strings.Contains(err.Error(), "crab login") {
		t.Errorf("err = %v", err)
	}
}

func TestNormalizeURL(t *testing.T) {
	ok := map[string]string{
		"crabs3.example.com":            "https://crabs3.example.com",
		" https://crabs3.example.com/ ": "https://crabs3.example.com",
		"https://example.com/crab/":     "https://example.com/crab",
		"http://localhost:3000":         "http://localhost:3000",
		"http://127.0.0.1:3000/":        "http://127.0.0.1:3000",
	}
	for in, want := range ok {
		if got, err := normalizeURL(in); err != nil || got != want {
			t.Errorf("normalizeURL(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{"http://crabs3.example.com", "ftp://x", "https://", ""} {
		if _, err := normalizeURL(in); err == nil {
			t.Errorf("normalizeURL(%q) accepted", in)
		}
	}
}

func TestUnknownCommand(t *testing.T) {
	if err := run([]string{"nope"}, strings.NewReader(""), &bytes.Buffer{}, io.Discard); err == nil {
		t.Error("unknown command accepted")
	}
}

func loginWith(t *testing.T, srvURL string, args ...string) string {
	t.Helper()
	var out bytes.Buffer
	if err := run(append([]string{"login", "--url", srvURL}, args...), strings.NewReader("good\n"), &out, io.Discard); err != nil {
		t.Fatal(err)
	}
	return out.String()
}

func savedConfig(t *testing.T) (config, os.FileMode) {
	t.Helper()
	path, _ := configPath()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(path)
	var c config
	json.Unmarshal(data, &c)
	return c, info.Mode().Perm()
}

// A server, a container or an SSH session on Linux has no keychain: the token goes in the config file.
func TestLoginWithoutAKeychainKeepsTheTokenInTheConfigFile(t *testing.T) {
	isolate(t)
	keyring.MockInitWithError(errors.New("no Secret Service on the bus"))
	srv := fakeInstance(t)
	path, _ := configPath() // already there and readable by all, e.g. restored by a dotfiles tool
	os.MkdirAll(filepath.Dir(path), 0o755)
	os.WriteFile(path, []byte(`{"url":"https://old.example.com"}`), 0o644)

	out := loginWith(t, srv.URL)
	if !strings.Contains(out, "plain text") || !strings.Contains(out, "no Secret Service") {
		t.Errorf("no warning about plain text storage: %q", out)
	}
	c, perm := savedConfig(t)
	if c.Token != "good" || perm != 0o600 {
		t.Errorf("config token %q, mode %o", c.Token, perm)
	}
	if url, token, err := loadLogin(); err != nil || url != srv.URL || token != "good" {
		t.Errorf("loadLogin() = %q, %q, %v", url, token, err)
	}
}

func TestLoginInsecureStorageSkipsTheKeychainAndANormalLoginMovesBack(t *testing.T) {
	isolate(t)
	srv := fakeInstance(t)

	if out := loginWith(t, srv.URL, "--insecure-storage"); !strings.Contains(out, "--insecure-storage") {
		t.Errorf("output = %q", out)
	}
	if c, _ := savedConfig(t); c.Token != "good" {
		t.Errorf("config token %q", c.Token)
	}
	if _, err := keyring.Get(keyringService, srv.URL); err == nil {
		t.Error("--insecure-storage wrote to the keychain too")
	}

	if out := loginWith(t, srv.URL); strings.Contains(out, "plain text") {
		t.Errorf("a normal login warned: %q", out)
	}
	if c, _ := savedConfig(t); c.Token != "" {
		t.Errorf("the token stayed in the file after a keychain login: %q", c.Token)
	}
	if _, token, err := loadLogin(); err != nil || token != "good" {
		t.Errorf("loadLogin() = %q, %v", token, err)
	}
}
