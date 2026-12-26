//go:build e2e

package e2e

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

var (
	baseURL = os.Getenv("CRAB_E2E_URL")   // the CrabS3 under test, set by run.sh
	token   = os.Getenv("CRAB_E2E_TOKEN") // a WRITE token, like a real user's
	crabBin string
)

func TestMain(m *testing.M) {
	if baseURL == "" || token == "" {
		fmt.Fprintln(os.Stderr, "CRAB_E2E_URL and CRAB_E2E_TOKEN are not set: run e2e/run.sh")
		os.Exit(1)
	}
	dir, err := os.MkdirTemp("", "crab-e2e")
	if err != nil {
		panic(err)
	}
	crabBin = filepath.Join(dir, "crab")
	if out, err := exec.Command("go", "build", "-o", crabBin, "..").CombinedOutput(); err != nil {
		fmt.Fprintf(os.Stderr, "build crab: %v\n%s", err, out)
		os.Exit(1)
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

// run is one crab invocation. home holds its config and resume state, so two runs can share it.
type run struct {
	home, url, stdin string
	env              []string
}

func (r run) crab(t *testing.T, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	cmd := exec.Command(crabBin, args...)
	cmd.Env = append(os.Environ(),
		"HOME="+r.home, "XDG_CACHE_HOME="+filepath.Join(r.home, "cache"), "XDG_CONFIG_HOME="+filepath.Join(r.home, "config"),
		"CRAB_URL="+r.url, "CRAB_TOKEN="+token, "CRAB_PASSWORD=", "NO_COLOR=1")
	cmd.Env = append(cmd.Env, r.env...)
	cmd.Stdin = strings.NewReader(r.stdin)
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	err = cmd.Run()
	return strings.TrimSpace(out.String()), errOut.String(), err
}

func randomFile(t *testing.T, name string, size int) (string, []byte) {
	t.Helper()
	data := make([]byte, size)
	rand.Read(data)
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path, data
}

// download fetches a file of a share link the way a recipient does: list the link, then stream the file.
func download(t *testing.T, folderID, filename, password string) (int, []byte) {
	t.Helper()
	var list struct {
		Files []struct {
			ID       string `json:"id"`
			Filename string `json:"filename"`
		} `json:"files"`
	}
	getJSON(t, baseURL+"/api/checkfile?folderId="+url.QueryEscape(folderID), &list)
	for _, f := range list.Files {
		if f.Filename != filename {
			continue
		}
		res, err := http.Get(fmt.Sprintf("%s/api/download/%s/stream?fileId=%s&password=%s", baseURL, folderID, f.ID, url.QueryEscape(password)))
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		body, _ := io.ReadAll(res.Body)
		return res.StatusCode, body
	}
	t.Fatalf("%s is not in link %s: %+v", filename, folderID, list.Files)
	return 0, nil
}

func getJSON(t *testing.T, u string, out any) {
	t.Helper()
	res, err := http.Get(u)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if err := json.NewDecoder(res.Body).Decode(out); err != nil {
		t.Fatalf("GET %s: %v", u, err)
	}
}

func postJSON(t *testing.T, path string, body any) (int, map[string]any) {
	t.Helper()
	data, _ := json.Marshal(body)
	res, err := http.Post(baseURL+path, "application/json", bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var out map[string]any
	json.NewDecoder(res.Body).Decode(&out)
	return res.StatusCode, out
}

func lastSegment(link string) string { return link[strings.LastIndex(link, "/")+1:] }

// cutProxy forwards TCP to CrabS3. Once limit bytes went up, it drops the connection and refuses
// new ones until heal: a network cut crab's retries cannot get through.
type cutProxy struct {
	ln     net.Listener
	target string
	mu     sync.Mutex
	limit  int64
	sent   int64
	broken bool
}

func newCutProxy(t *testing.T, limit int64) *cutProxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(baseURL)
	p := &cutProxy{ln: ln, target: u.Host, limit: limit}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go p.handle(c)
		}
	}()
	return p
}

func (p *cutProxy) url() string { return "http://" + p.ln.Addr().String() }

func (p *cutProxy) heal() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.broken, p.limit = false, math.MaxInt64
}

// count adds n bytes sent up and reports whether the connection may go on.
func (p *cutProxy) count(n int) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.sent += int64(n)
	if p.sent > p.limit {
		p.broken = true
	}
	return !p.broken
}

func (p *cutProxy) handle(client net.Conn) {
	defer client.Close()
	if !p.count(0) {
		return
	}
	server, err := net.Dial("tcp", p.target)
	if err != nil {
		return
	}
	defer server.Close()
	go io.Copy(client, server)
	buf := make([]byte, 32<<10)
	for {
		n, err := client.Read(buf)
		if n > 0 && (!p.count(n) || writeAll(server, buf[:n]) != nil) {
			return
		}
		if err != nil {
			return
		}
	}
}

func writeAll(w io.Writer, b []byte) error { _, err := w.Write(b); return err }

// The core promise of crab send: a cut in the middle does not lose the upload, and the file
// that comes out of the link is the file that went in.
func TestSendSurvivesANetworkCutAndResumes(t *testing.T) {
	// CrabS3 cuts 100 MB into 7 parts of 15 MB, and crab sends 4 at a time: the first 4 (60 MB)
	// get through, the next ones are cut.
	path, data := randomFile(t, "big.bin", 100_000_000)
	proxy := newCutProxy(t, 70_000_000)
	r := run{home: t.TempDir(), url: proxy.url()}

	_, stderr, err := r.crab(t, "send", path, "--expire", "1d")
	if err == nil || !strings.Contains(stderr, "run the same command again") {
		t.Fatalf("the cut went unnoticed: err %v\n%s", err, stderr)
	}

	proxy.heal()
	link, stderr, err := r.crab(t, "send", path, "--expire", "1d")
	if err != nil {
		t.Fatalf("resume failed: %v\n%s", err, stderr)
	}
	// How many parts were already there depends on CrabS3's part size: only check that some were kept.
	if !strings.Contains(stderr, "Resuming:") || strings.Contains(stderr, "Resuming: 0/") {
		t.Errorf("did not resume from the parts already sent:\n%s", stderr)
	}

	status, got := download(t, lastSegment(link), "big.bin", "")
	if status != http.StatusOK || !bytes.Equal(got, data) {
		t.Fatalf("download: HTTP %d, %d bytes, same content: %v", status, len(got), bytes.Equal(got, data))
	}
}

func TestSendBatchWithPassword(t *testing.T) {
	a, dataA := randomFile(t, "a.txt", 1000)
	b, _ := randomFile(t, "b.txt", 2000)
	r := run{home: t.TempDir(), url: baseURL, env: []string{"CRAB_PASSWORD=correct horse battery"}}

	link, stderr, err := r.crab(t, "send", a, b, "--password", "--expire", "1d")
	if err != nil {
		t.Fatalf("%v\n%s", err, stderr)
	}
	folder := lastSegment(link)

	if status, got := download(t, folder, "a.txt", ""); status == http.StatusOK || bytes.Equal(got, dataA) {
		t.Errorf("downloaded without the password: HTTP %d", status)
	}
	if status, got := download(t, folder, "a.txt", "correct horse battery"); status != http.StatusOK || !bytes.Equal(got, dataA) {
		t.Errorf("download with the password: HTTP %d, same content: %v", status, bytes.Equal(got, dataA))
	}
}

func TestSendNamesTheFolder(t *testing.T) {
	path, _ := randomFile(t, "a.txt", 1000)
	r := run{home: t.TempDir(), url: baseURL}

	link, stderr, err := r.crab(t, "send", path, "--name", "Rapport Q4", "--expire", "1d")
	if err != nil {
		t.Fatalf("%v\n%s", err, stderr)
	}
	var folder struct {
		Files []struct {
			FolderName string `json:"folderName"`
		} `json:"files"`
	}
	getJSON(t, baseURL+"/api/checkfile?folderId="+url.QueryEscape(lastSegment(link)), &folder)
	if len(folder.Files) != 1 || folder.Files[0].FolderName != "Rapport Q4" {
		t.Errorf("folder = %+v", folder)
	}
}

// The instance defaults block .exe and offer 1, 7, 14, 21 and 30 days: crab must read them with a user's token.
func TestSendRefusesUpFrontAndLimitsShowsTheSettings(t *testing.T) {
	path, _ := randomFile(t, "tool.exe", 1000)
	r := run{home: t.TempDir(), url: baseURL}

	_, stderr, err := r.crab(t, "send", path, "--expire", "1d")
	if err == nil || !strings.Contains(stderr, "the instance would refuse this send") || !strings.Contains(stderr, "tool.exe: .exe files are not accepted") {
		t.Errorf("err = %v, stderr:\n%s", err, stderr)
	}

	out, stderr, err := r.crab(t, "limits")
	if err != nil {
		t.Fatalf("%v\n%s", err, stderr)
	}
	for _, want := range []string{".exe", "1, 7, 14, 21, 30 days", "at least 8 characters"} {
		if !strings.Contains(out, want) {
			t.Errorf("limits lacks %q:\n%s", want, out)
		}
	}
}

func TestSendFolderKeepsItsTree(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "proj")
	files := map[string][]byte{"a.txt": []byte("alpha"), "sub/b.bin": make([]byte, 3000)}
	rand.Read(files["sub/b.bin"])
	for rel, data := range files {
		path := filepath.Join(dir, filepath.FromSlash(rel))
		os.MkdirAll(filepath.Dir(path), 0o700)
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	r := run{home: t.TempDir(), url: baseURL}

	link, stderr, err := r.crab(t, "send", dir, "--expire", "1d")
	if err != nil {
		t.Fatalf("%v\n%s", err, stderr)
	}
	for rel, data := range files {
		if status, got := download(t, lastSegment(link), "proj/"+rel, ""); status != http.StatusOK || !bytes.Equal(got, data) {
			t.Errorf("proj/%s: HTTP %d, same content: %v", rel, status, bytes.Equal(got, data))
		}
	}
}

func TestSendManyFilesInParallel(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "photos")
	os.MkdirAll(dir, 0o700)
	files := map[string][]byte{}
	for i := range 12 {
		name := fmt.Sprintf("img%02d.jpg", i)
		path, data := randomFile(t, name, 1000+i*777)
		os.Rename(path, filepath.Join(dir, name))
		files["photos/"+name] = data
	}
	r := run{home: t.TempDir(), url: baseURL}

	link, stderr, err := r.crab(t, "send", dir, "--expire", "1d")
	if err != nil {
		t.Fatalf("%v\n%s", err, stderr)
	}
	for name, data := range files {
		if status, got := download(t, lastSegment(link), name, ""); status != http.StatusOK || !bytes.Equal(got, data) {
			t.Errorf("%s: HTTP %d, same content: %v", name, status, bytes.Equal(got, data))
		}
	}
}

func TestSecretOpensOnceAndKeepsAFileAsIs(t *testing.T) {
	key := "-----BEGIN OPENSSH PRIVATE KEY-----\nabc\n-----END OPENSSH PRIVATE KEY-----\n"
	path := filepath.Join(t.TempDir(), "id_ed25519")
	os.WriteFile(path, []byte(key), 0o600)
	r := run{home: t.TempDir(), url: baseURL}

	link, stderr, err := r.crab(t, "secret", path)
	if err != nil {
		t.Fatalf("%v\n%s", err, stderr)
	}
	id := lastSegment(link)
	if status, body := postJSON(t, "/api/secret/get", map[string]any{"secretId": id}); status != http.StatusOK || body["content"] != key {
		t.Fatalf("first read: HTTP %d, %v", status, body)
	}
	// After its last view CrabS3 deletes the secret: the second read finds nothing (404).
	if status, body := postJSON(t, "/api/secret/get", map[string]any{"secretId": id}); status == http.StatusOK || body["content"] != nil {
		t.Errorf("second read: HTTP %d, %v", status, body)
	}
}

func TestSecretWithPasswordFromAPipe(t *testing.T) {
	r := run{home: t.TempDir(), url: baseURL, stdin: "db password\n", env: []string{"CRAB_PASSWORD=correct horse battery"}}
	link, stderr, err := r.crab(t, "secret", "--password")
	if err != nil {
		t.Fatalf("%v\n%s", err, stderr)
	}
	id := lastSegment(link)
	if status, _ := postJSON(t, "/api/secret/get", map[string]any{"secretId": id}); status == http.StatusOK {
		t.Errorf("read without the password")
	}
	status, body := postJSON(t, "/api/secret/get", map[string]any{"secretId": id, "password": "correct horse battery"})
	if status != http.StatusOK || body["content"] != "db password" {
		t.Errorf("read with the password: HTTP %d, %v", status, body)
	}
}

func TestARejectedTokenSaysSo(t *testing.T) {
	r := run{home: t.TempDir(), url: baseURL, stdin: "x", env: []string{"CRAB_TOKEN=not-a-token"}}
	if _, stderr, err := r.crab(t, "secret"); err == nil || !strings.Contains(stderr, "token rejected") {
		t.Errorf("err %v\n%s", err, stderr)
	}
}
