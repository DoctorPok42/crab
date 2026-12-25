package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeCrabS3 implements the upload routes of CrabS3/doc/api-cli.md in memory, for several files.
// File k gets id "file-k" and upload tokens "tok-k-1" (start) then "tok-k-2", "tok-k-3"… (each resume).
type fakeCrabS3 struct {
	mu            sync.Mutex
	chunkSize     int64
	minPassword   int             // security_file_password_min_length, 0 = not exposed
	maxViews      int             // security_secret_max_views, 0 = not exposed
	duplicate     bool            // dedupe-check answers duplicate: true
	failPart      string          // "file-k:n" answers 500
	failRoute     string          // route answering 500, e.g. "multipart/complete"
	expired       map[string]bool // upload tokens the part route rejects with 401
	slow          string          // route that answers too late, e.g. "multipart/finish"
	partDelay     time.Duration   // each part takes this long, outside the lock, so parallel parts overlap
	completeDelay time.Duration   // same for each complete
	inFlight      atomic.Int32    // parts being received right now
	maxInFlight   atomic.Int32    // the most parts received at once
	files         int
	gen           map[string]int            // fileID → last token generation
	parts         map[string]map[int][]byte // fileID → part number → bytes
	names         map[string]string         // fileID → filename from start
	folders       map[string]string         // fileID → folder from start
	completed     map[string]map[string]any // fileID → complete body
	calls         []string
	finished      []string       // folderIds sent to finish
	secret        map[string]any // body sent to secret/upload
}

func newFake(t *testing.T, chunkSize int64) (*fakeCrabS3, *httptest.Server) {
	f := &fakeCrabS3{
		chunkSize: chunkSize, expired: map[string]bool{}, gen: map[string]int{},
		parts: map[string]map[int][]byte{}, names: map[string]string{}, folders: map[string]string{},
		completed: map[string]map[string]any{},
	}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	t.Setenv("CRAB_URL", srv.URL)
	t.Setenv("CRAB_TOKEN", "good")
	return f, srv
}

func (f *fakeCrabS3) token(fileID string) string {
	f.gen[fileID]++
	return fmt.Sprintf("tok-%s-%d", strings.TrimPrefix(fileID, "file-"), f.gen[fileID])
}

func (f *fakeCrabS3) uploaded(fileID string) []map[string]any {
	var up []map[string]any
	for n, b := range f.parts[fileID] {
		up = append(up, map[string]any{"PartNumber": n, "ETag": fmt.Sprintf(`"e%d"`, n), "Size": len(b)})
	}
	return up
}

func (f *fakeCrabS3) delayOf(route string) time.Duration {
	switch route {
	case "multipart/part":
		return f.partDelay
	case "multipart/complete":
		return f.completeDelay
	}
	return 0
}

// hold makes a request take d, outside the lock, and records the most requests received at once.
func (f *fakeCrabS3) hold(d time.Duration) {
	now := f.inFlight.Add(1)
	defer f.inFlight.Add(-1)
	for m := f.maxInFlight.Load(); now > m; m = f.maxInFlight.Load() {
		if f.maxInFlight.CompareAndSwap(m, now) {
			break
		}
	}
	time.Sleep(d)
}

func (f *fakeCrabS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, "/api/upload/"), "/api/")
	if f.slow == name {
		time.Sleep(300 * time.Millisecond)
	}
	if d := f.delayOf(name); d > 0 {
		f.hold(d)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, name)
	if f.failRoute == name {
		http.Error(w, `{"error":"Internal Server Error"}`, http.StatusInternalServerError)
		return
	}
	if name != "multipart/part" && r.Header.Get("Authorization") != "Bearer good" {
		http.Error(w, `{"error":"Unauthorized"}`, http.StatusUnauthorized)
		return
	}
	var body map[string]any
	if r.Header.Get("Content-Type") == "application/json" {
		json.NewDecoder(r.Body).Decode(&body)
	}
	reply := func(v any) { json.NewEncoder(w).Encode(v) }
	fail := func(status int, msg string) { http.Error(w, `{"error":"`+msg+`"}`, status) }

	switch name {
	case "settings":
		settings := map[string]any{}
		if f.minPassword > 0 {
			settings["security_file_password_min_length"] = f.minPassword
		}
		if f.maxViews > 0 {
			settings["security_secret_max_views"] = f.maxViews
		}
		reply(map[string]any{"settings": settings})
	case "secret/upload":
		f.secret = body
		w.WriteHeader(http.StatusCreated)
		reply(map[string]any{"id": "sec-1"})
	case "dedupe-check":
		reply(map[string]any{"duplicate": f.duplicate})
	case "multipart/start":
		f.files++
		id := fmt.Sprintf("file-%d", f.files)
		f.names[id], _ = url.PathUnescape(r.Header.Get("X-Filename"))
		f.folders[id] = r.Header.Get("X-Folder-Id")
		f.parts[id] = map[int][]byte{}
		reply(map[string]any{"fileId": id, "uploadId": "up-" + id, "token": f.token(id), "chunkSize": f.chunkSize})
	case "multipart/part":
		f.servePart(r, reply, fail)
	case "multipart/resume":
		id := r.Header.Get("X-File-Id")
		switch {
		case f.parts[id] == nil:
			fail(http.StatusNotFound, "No resumable upload found")
		case f.completed[id] != nil:
			fail(http.StatusConflict, "Upload already completed")
		default:
			reply(map[string]any{"fileId": id, "uploadId": "up-" + id, "token": f.token(id), "chunkSize": f.chunkSize, "uploadedParts": f.uploaded(id)})
		}
	case "multipart/complete":
		f.completed[body["fileId"].(string)] = body
		reply(map[string]any{"folderId": body["folderId"]})
	case "multipart/finish":
		f.finished = append(f.finished, body["folderId"].(string))
		reply(map[string]any{"message": "Upload finished successfully"})
	default:
		http.NotFound(w, r)
	}
}

// servePart stores one part, authenticated by its upload token like the real route.
func (f *fakeCrabS3) servePart(r *http.Request, reply func(any), fail func(int, string)) {
	tok := r.Header.Get("X-Upload-Token")
	var k, gen int
	if _, err := fmt.Sscanf(tok, "tok-%d-%d", &k, &gen); err != nil {
		fail(http.StatusBadRequest, "Missing required headers")
		return
	}
	if f.expired[tok] {
		fail(http.StatusUnauthorized, "Invalid or expired upload token")
		return
	}
	id, n := fmt.Sprintf("file-%d", k), 0
	fmt.Sscanf(r.Header.Get("X-Part-Number"), "%d", &n)
	if f.failPart == fmt.Sprintf("%s:%d", id, n) {
		fail(http.StatusInternalServerError, "Internal Server Error")
		return
	}
	f.parts[id][n], _ = io.ReadAll(r.Body)
	reply(map[string]any{"etag": fmt.Sprintf(`"e%d"`, n)})
}

// assembled returns the bytes the server received for a file, in part order.
func (f *fakeCrabS3) assembled(fileID string) string {
	var out []byte
	for n := 1; f.parts[fileID][n] != nil; n++ {
		out = append(out, f.parts[fileID][n]...)
	}
	return string(out)
}

func (f *fakeCrabS3) meta(fileID string) map[string]any {
	return f.completed[fileID]["metadata"].(map[string]any)
}

func (f *fakeCrabS3) count(name string) int {
	c := 0
	for _, n := range f.calls {
		if n == name {
			c++
		}
	}
	return c
}

func writeFile(t *testing.T, name, content string) string {
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func sendCmd(args ...string) (stdout string, err error) {
	var out bytes.Buffer
	err = run(append([]string{"send"}, args...), strings.NewReader(""), &out, io.Discard)
	return out.String(), err
}

func setup(t *testing.T) {
	isolate(t)
	t.Setenv("CRAB_PASSWORD", "")
	retryDelay = 0
	copyToClipboard = func(string) bool { return true }
}

func TestSendUploadsAllPartsAndPrintsLink(t *testing.T) {
	setup(t)
	f, srv := newFake(t, 4)
	path := writeFile(t, "my report.txt", "hello crab!") // 11 bytes → 3 parts of 4

	out, err := sendCmd(path, "--expire", "7d", "--max", "3") // flags after the file
	if err != nil {
		t.Fatal(err)
	}

	if got := f.assembled("file-1"); got != "hello crab!" {
		t.Errorf("server got %q", got)
	}
	if len(f.parts["file-1"]) != 3 {
		t.Errorf("sent %d parts, want 3", len(f.parts["file-1"]))
	}
	if f.names["file-1"] != "my report.txt" {
		t.Errorf("X-Filename = %q", f.names["file-1"])
	}
	meta := f.meta("file-1")
	if meta["expireAfter"] != "7" || meta["maxDownloads"] != "3" || meta["filename"] != "my report.txt" || meta["size"] != "11" {
		t.Errorf("complete metadata = %v", meta)
	}
	folder := f.folders["file-1"]
	if len(f.finished) != 1 || f.finished[0] != folder || f.completed["file-1"]["folderId"] != folder {
		t.Errorf("folder ids differ: start %q, finish %v", folder, f.finished)
	}
	want := srv.URL + "/file/" + folder + "\n"
	if out != want {
		t.Errorf("stdout = %q, want %q", out, want)
	}
	statePath, _ := statePath("any") // not XDG_CACHE_HOME: macOS keeps caches under $HOME/Library/Caches
	entries, _ := os.ReadDir(filepath.Dir(statePath))
	if len(entries) != 0 {
		t.Errorf("resume state left behind after success: %v", entries)
	}
}

func TestSendLeavesDefaultsToTheInstance(t *testing.T) {
	setup(t)
	f, _ := newFake(t, 100)
	if _, err := sendCmd(writeFile(t, "a.txt", "x")); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"expireAfter", "maxDownloads", "password", "emailRecipient"} {
		if _, ok := f.meta("file-1")[k]; ok {
			t.Errorf("%s sent without its flag: %v", k, f.meta("file-1"))
		}
	}
}

func TestSendSeveralFilesUnderOneLink(t *testing.T) {
	setup(t)
	f, srv := newFake(t, 4)
	a, b, c := writeFile(t, "a.txt", "aaaaaa"), writeFile(t, "b.txt", "bb"), writeFile(t, "c.bin", "cccccccccc")

	out, err := sendCmd(a, "--max", "2", b, c)
	if err != nil {
		t.Fatal(err)
	}
	if f.files != 3 || len(f.finished) != 1 {
		t.Fatalf("files = %d, finish calls = %d", f.files, len(f.finished))
	}
	folder := f.finished[0]
	want := map[string]string{"file-1": "aaaaaa", "file-2": "bb", "file-3": "cccccccccc"}
	for id, content := range want {
		if f.folders[id] != folder || f.assembled(id) != content || f.meta(id)["maxDownloads"] != "2" {
			t.Errorf("%s: folder %q, content %q, meta %v", id, f.folders[id], f.assembled(id), f.meta(id))
		}
	}
	if out != srv.URL+"/file/"+folder+"\n" {
		t.Errorf("stdout = %q", out)
	}
}

func TestSendBatchResumesWhereItStopped(t *testing.T) {
	setup(t)
	f, srv := newFake(t, 4)
	a, b := writeFile(t, "a.txt", "aaaa"), writeFile(t, "b.bin", "0123456789AB") // b: 3 parts

	f.failPart = "file-2:3"
	if _, err := sendCmd(a, b); err == nil || !strings.Contains(err.Error(), "b.bin: part 3/3") || !strings.Contains(err.Error(), "run the same command again") {
		t.Fatalf("err = %v", err)
	}
	folder := f.folders["file-1"]
	// Nothing was completed, so nothing of the batch shows on the instance (Ctrl-C at 16/17 leaves no 16 files).
	if f.count("multipart/complete") != 0 || len(f.finished) != 0 {
		t.Fatalf("the interrupted batch completed files: %v", f.calls)
	}

	f.failPart, f.calls = "", nil
	out, err := sendCmd(a, b)
	if err != nil {
		t.Fatal(err)
	}
	// a.txt has all its bytes on the server: resumed, nothing re-sent. b.bin sends only its last part.
	// Then both are completed together.
	if f.count("multipart/start") != 0 || f.count("multipart/resume") != 2 || f.count("multipart/part") != 1 || f.count("multipart/complete") != 2 {
		t.Errorf("second run calls = %v", f.calls)
	}
	if f.assembled("file-1") != "aaaa" {
		t.Errorf("a.txt content %q", f.assembled("file-1"))
	}
	if f.assembled("file-2") != "0123456789AB" || len(f.finished) != 1 || f.finished[0] != folder {
		t.Errorf("content %q, finish %v, want folder %q", f.assembled("file-2"), f.finished, folder)
	}
	if out != srv.URL+"/file/"+folder+"\n" {
		t.Errorf("the link changed on resume: %q", out)
	}
}

func TestSendMarksAFileCompletedByAnInterruptedRun(t *testing.T) {
	setup(t)
	f, srv := newFake(t, 100)
	path := writeFile(t, "a.txt", "abc")
	hash, _ := contentHash(strings.NewReader("abc"))
	key := batchKey([]*item{{name: "a.txt", hash: hash}})
	f.parts["file-9"], f.completed["file-9"] = map[int][]byte{}, map[string]any{} // completed, but the run died before saving it
	saveState(key, state{URL: srv.URL, FolderID: "kept", Files: []fileState{{FileID: "file-9"}}})

	out, err := sendCmd(path)
	if err != nil {
		t.Fatal(err)
	}
	if f.count("multipart/start") != 0 || f.count("multipart/complete") != 0 || out != srv.URL+"/file/kept\n" {
		t.Errorf("calls = %v, stdout = %q", f.calls, out)
	}
}

func TestSendStartsOverWhenServerForgotTheUpload(t *testing.T) {
	setup(t)
	f, srv := newFake(t, 100)
	path := writeFile(t, "a.txt", "abc")
	hash, _ := contentHash(strings.NewReader("abc"))
	saveState(batchKey([]*item{{name: "a.txt", hash: hash}}), state{URL: srv.URL, FolderID: "old", Files: []fileState{{FileID: "gone"}}})

	if _, err := sendCmd(path); err != nil {
		t.Fatal(err)
	}
	if f.count("multipart/resume") != 1 || f.count("multipart/start") != 1 || f.assembled("file-1") != "abc" {
		t.Errorf("calls = %v", f.calls)
	}
}

func TestSendDuplicateSkipsUpload(t *testing.T) {
	setup(t)
	f, srv := newFake(t, 100)
	f.duplicate = true

	out, err := sendCmd(writeFile(t, "a.txt", "abc"))
	if err != nil {
		t.Fatal(err)
	}
	if f.count("multipart/start") != 0 || f.count("multipart/part") != 0 || len(f.finished) != 1 {
		t.Errorf("calls = %v", f.calls)
	}
	if out != srv.URL+"/file/"+f.finished[0]+"\n" {
		t.Errorf("stdout = %q", out)
	}
}

func TestSendPasswordAndEmail(t *testing.T) {
	setup(t)
	f, _ := newFake(t, 100)
	f.minPassword = 8
	t.Setenv("CRAB_PASSWORD", "correct horse")

	if _, err := sendCmd(writeFile(t, "a.txt", "abc"), "--password", "--email", "bob@x.fr", "--message", "voilà"); err != nil {
		t.Fatal(err)
	}
	meta := f.meta("file-1")
	if meta["password"] != "correct horse" || meta["emailRecipient"] != "bob@x.fr" || meta["emailMessage"] != "voilà" {
		t.Errorf("complete metadata = %v", meta)
	}
}

func TestSendChecksPasswordLengthBeforeUploading(t *testing.T) {
	setup(t)
	f, _ := newFake(t, 100)
	f.minPassword = 8
	t.Setenv("CRAB_PASSWORD", "short")

	_, err := sendCmd(writeFile(t, "a.txt", "abc"), "--password")
	if err == nil || !strings.Contains(err.Error(), "at least 8 characters") {
		t.Fatalf("err = %v", err)
	}
	if f.count("multipart/start") != 0 || f.count("dedupe-check") != 0 {
		t.Errorf("uploaded despite a short password: %v", f.calls)
	}
}

func TestSendPasswordNeedsATerminalOrEnv(t *testing.T) {
	setup(t)
	newFake(t, 100)
	_, err := sendCmd(writeFile(t, "a.txt", "abc"), "--password") // stdin is not a terminal, no CRAB_PASSWORD
	if err == nil || !strings.Contains(err.Error(), "CRAB_PASSWORD") {
		t.Fatalf("err = %v", err)
	}
}

func TestSendRenewsAnExpiredUploadToken(t *testing.T) {
	setup(t)
	f, _ := newFake(t, 4)
	f.expired["tok-1-1"] = true // the token from start has expired; resume hands out tok-1-2

	if _, err := sendCmd(writeFile(t, "a.bin", "0123456789AB")); err != nil {
		t.Fatal(err)
	}
	if f.count("multipart/resume") != 1 || f.assembled("file-1") != "0123456789AB" {
		t.Errorf("calls = %v, content %q", f.calls, f.assembled("file-1"))
	}
}

func TestSendGivesUpWhenRenewedTokenIsRejectedToo(t *testing.T) {
	setup(t)
	f, _ := newFake(t, 4)
	f.expired["tok-1-1"], f.expired["tok-1-2"] = true, true

	_, err := sendCmd(writeFile(t, "a.bin", "0123456789AB"))
	if err == nil || !strings.Contains(err.Error(), "run the same command again") {
		t.Fatalf("err = %v", err)
	}
	if f.count("multipart/resume") != 1 {
		t.Errorf("token renewed %d times, want 1", f.count("multipart/resume"))
	}
}

func TestSendFailsInsteadOfHangingOnASilentServer(t *testing.T) {
	setup(t)
	f, _ := newFake(t, 100)
	f.slow = "multipart/finish"
	responseTimeout = 50 * time.Millisecond
	t.Cleanup(func() { responseTimeout = 6 * time.Minute })

	_, err := sendCmd(writeFile(t, "a.txt", "abc"))
	if err == nil || !strings.Contains(err.Error(), "timeout") {
		t.Fatalf("err = %v", err)
	}
}

func TestSendRejectsBadInput(t *testing.T) {
	setup(t)
	newFake(t, 100)
	file := writeFile(t, "a.txt", "abc")
	cases := map[string][]string{
		"usage":             {},
		"same name":         {file, writeFile(t, "a.txt", "other")},
		"empty":             {writeFile(t, "e.txt", "")},
		"no file in folder": {mkTree(t, "proj", map[string]string{".hidden": "x", "empty.txt": ""})},
		"same folder":       {mkTree(t, "proj", map[string]string{"a.txt": "1"}), mkTree(t, "proj", map[string]string{"a.txt": "2"})},
		"no jobs":           {file, "--jobs", "0"},
		"many jobs":         {file, "--jobs", "17"},
		"missing":           {"/nope/missing.txt"},
		"hours":             {file, "--expire", "12h"},
		"zero":              {file, "--expire", "0"},
		"negative":          {file, "--max", "-1"},
		"bad email":         {file, "--email", "bob"},
		"no email":          {file, "--message", "hi"},
		"one is bad":        {file, "/nope/missing.txt"},
	}
	for name, args := range cases {
		if _, err := sendCmd(args...); err == nil {
			t.Errorf("%s: accepted %v", name, args)
		}
	}
}

func TestNewUUIDIsV4(t *testing.T) {
	id := newUUID()
	if len(id) != 36 || id[14] != '4' || !strings.ContainsAny(id[19:20], "89ab") || id == newUUID() {
		t.Errorf("newUUID() = %q", id)
	}
}

func sendCmdStderr(args ...string) (string, error) {
	var errOut bytes.Buffer
	err := run(append([]string{"send"}, args...), strings.NewReader(""), io.Discard, &errOut)
	return errOut.String(), err
}

func TestSendBatchOutputIsShortUnlessVerbose(t *testing.T) {
	setup(t)
	newFake(t, 4)
	files := []string{writeFile(t, "a.txt", "aaaaaa"), writeFile(t, "b.txt", "bb"), writeFile(t, "c.txt", "c")}

	quiet, err := sendCmdStderr(files...)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(quiet, "✓ Sent") != 1 || !strings.Contains(quiet, "✓ Sent 3 files") || strings.Contains(quiet, "Sent a.txt") {
		t.Errorf("default batch output:\n%s", quiet)
	}
	// a.txt has 2 parts: its progress still shows in plain mode; 1-part files stay silent.
	if !strings.Contains(quiet, "[1/3] a.txt part 2/2") || strings.Contains(quiet, "b.txt part") {
		t.Errorf("plain progress lines:\n%s", quiet)
	}

	verbose, err := sendCmdStderr(append(files, "-v")...)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Sent a.txt", "Sent b.txt", "Sent c.txt", "[2/3] b.txt part 1/1"} {
		if !strings.Contains(verbose, want) {
			t.Errorf("verbose output misses %q:\n%s", want, verbose)
		}
	}
	if strings.Contains(verbose, "Sent 3 files") {
		t.Errorf("verbose output has the batch summary too:\n%s", verbose)
	}
}

func TestSendBatchSummaryCountsFilesAlreadyThere(t *testing.T) {
	setup(t)
	f, _ := newFake(t, 100)
	f.duplicate = true

	out, err := sendCmdStderr(writeFile(t, "a.txt", "a"), writeFile(t, "b.txt", "b"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "Sent 2 files") || !strings.Contains(out, "2 already there") || strings.Contains(out, "a.txt already") {
		t.Errorf("output:\n%s", out)
	}
}

func TestSendCompletesTheBatchOnlyAtTheEnd(t *testing.T) {
	setup(t)
	f, _ := newFake(t, 100)
	if _, err := sendCmd(writeFile(t, "a.txt", "a"), writeFile(t, "b.txt", "b"), writeFile(t, "c.txt", "c")); err != nil {
		t.Fatal(err)
	}
	// Every byte goes up first; completes come after the last part, then finish.
	lastPart, firstComplete := -1, -1
	for i, c := range f.calls {
		if c == "multipart/part" {
			lastPart = i
		}
		if c == "multipart/complete" && firstComplete < 0 {
			firstComplete = i
		}
	}
	if firstComplete < lastPart || f.count("multipart/complete") != 3 || f.calls[len(f.calls)-1] != "multipart/finish" {
		t.Errorf("calls = %v", f.calls)
	}
}

func TestSendFinalStepFailureSaysToRunAgain(t *testing.T) {
	for _, route := range []string{"multipart/complete", "multipart/finish"} {
		t.Run(route, func(t *testing.T) {
			setup(t)
			f, _ := newFake(t, 100)
			f.failRoute = route
			_, err := sendCmd(writeFile(t, "a.txt", "a"), writeFile(t, "b.txt", "b"))
			if err == nil || !strings.Contains(err.Error(), "run the same command again to finish") {
				t.Errorf("err = %v", err)
			}
		})
	}
}

func TestSendDoesNotClaimToResumeAnotherInstancesBatch(t *testing.T) {
	setup(t)
	newFake(t, 100)
	a, b := writeFile(t, "a.txt", "a"), writeFile(t, "b.txt", "b")
	ha, _ := contentHash(strings.NewReader("a"))
	hb, _ := contentHash(strings.NewReader("b"))
	key := batchKey([]*item{{name: "a.txt", hash: ha}, {name: "b.txt", hash: hb}})
	saveState(key, state{URL: "https://other.example.com", FolderID: "x", Files: make([]fileState, 2)})

	out, err := sendCmdStderr(a, b)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "Resuming") {
		t.Errorf("claims to resume a batch from another instance:\n%s", out)
	}
}

// mkTree makes a folder named name holding files (relative path → content) and returns its path.
func mkTree(t *testing.T, name string, files map[string]string) string {
	root := filepath.Join(t.TempDir(), name)
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	for rel, content := range files {
		path := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func TestSendPartsInParallelUpToJobs(t *testing.T) {
	setup(t)
	content := strings.Repeat("0123456789", 4) // 40 bytes → 10 parts of 4
	for _, tc := range []struct {
		args            []string
		atLeast, atMost int32
	}{
		{nil, 2, 4}, // default --jobs 4
		{[]string{"--jobs", "1"}, 1, 1},
	} {
		f, _ := newFake(t, 4)
		f.partDelay = 20 * time.Millisecond
		if _, err := sendCmd(append([]string{writeFile(t, "a.bin", content)}, tc.args...)...); err != nil {
			t.Fatal(err)
		}
		if got := f.assembled("file-1"); got != content {
			t.Errorf("%v: server got %q", tc.args, got)
		}
		if m := f.maxInFlight.Load(); m < tc.atLeast || m > tc.atMost {
			t.Errorf("%v: %d parts at once, want %d to %d", tc.args, m, tc.atLeast, tc.atMost)
		}
	}
}

func TestSendFolderKeepsItsTree(t *testing.T) {
	setup(t)
	f, _ := newFake(t, 4)
	dir := mkTree(t, "proj", map[string]string{
		"a.txt":         "alpha",
		"sub/b.txt":     "bravo!",
		"sub/deep/c.md": "charlie",
		".git/config":   "hidden folder",
		".DS_Store":     "hidden file",
		"empty.txt":     "",
	})
	if err := os.Symlink(filepath.Join(dir, "a.txt"), filepath.Join(dir, "link.txt")); err != nil {
		t.Fatal(err)
	}
	extra := writeFile(t, "notes.txt", "loose file")

	stderr, err := sendCmdStderr(dir, extra)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for id, name := range f.names {
		got[name] = f.assembled(id)
	}
	want := map[string]string{"proj/a.txt": "alpha", "proj/sub/b.txt": "bravo!", "proj/sub/deep/c.md": "charlie", "notes.txt": "loose file"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("server got %v, want %v", got, want)
	}
	if f.count("multipart/complete") != 4 || len(f.finished) != 1 {
		t.Errorf("calls = %v", f.calls)
	}
	// .git, .DS_Store, empty.txt and link.txt
	if !strings.Contains(stderr, "4 entries left out (hidden, empty, unreadable or special)") {
		t.Errorf("stderr = %q", stderr)
	}
}

func TestSendResumeOutputNamesFilesAlreadySentAndTheFinish(t *testing.T) {
	setup(t)
	f, _ := newFake(t, 4)
	a, b := writeFile(t, "a.txt", "aaaa"), writeFile(t, "b.bin", "0123456789AB")
	f.failPart = "file-2:3"
	if _, err := sendCmd(a, b); err == nil {
		t.Fatal("the cut went unnoticed")
	}

	f.failPart = ""
	stderr, err := sendCmdStderr(a, b, "-v")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"a.txt already on the server", "Resuming: 2/3 parts", "Finishing 2 files on the instance"} {
		if !strings.Contains(stderr, want) {
			t.Errorf("stderr misses %q:\n%s", want, stderr)
		}
	}
	if strings.Contains(stderr, "0 B in") || strings.Contains(stderr, "Resuming: 1/1") {
		t.Errorf("a file already sent got a bar line:\n%s", stderr)
	}
}

func TestSendCompletesFilesInParallelAndKeepsTheState(t *testing.T) {
	setup(t)
	for _, tc := range []struct {
		args            []string
		atLeast, atMost int32
	}{
		{nil, 2, 4},
		{[]string{"--jobs", "1"}, 1, 1},
	} {
		f, _ := newFake(t, 100)
		f.completeDelay = 20 * time.Millisecond
		var args []string
		for i := range 6 {
			args = append(args, writeFile(t, fmt.Sprintf("f%d.txt", i), fmt.Sprintf("content %d", i)))
		}
		if _, err := sendCmd(append(args, tc.args...)...); err != nil {
			t.Fatal(err)
		}
		if f.count("multipart/complete") != 6 || len(f.finished) != 1 {
			t.Errorf("%v: calls = %v", tc.args, f.calls)
		}
		if m := f.maxInFlight.Load(); m < tc.atLeast || m > tc.atMost {
			t.Errorf("%v: %d completes at once, want %d to %d", tc.args, m, tc.atLeast, tc.atMost)
		}
	}
}

func TestSendFolderThroughASymlink(t *testing.T) {
	dir := mkTree(t, "real", map[string]string{"a.txt": "alpha", "sub/b.txt": "bravo"})
	link := filepath.Join(t.TempDir(), "photos")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}
	items, _, err := openItems([]string{link})
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, it := range items {
		names = append(names, it.name)
	}
	if fmt.Sprint(names) != "[photos/a.txt photos/sub/b.txt]" { // the name the person typed, not the target's
		t.Errorf("names = %v", names)
	}
}

func TestSendFolderLeavesUnreadableFilesOut(t *testing.T) {
	if os.Getuid() == 0 || runtime.GOOS == "windows" {
		t.Skip("file permissions do not stop this user")
	}
	dir := mkTree(t, "proj", map[string]string{"ok.txt": "fine", "secret.txt": "no"})
	if err := os.Chmod(filepath.Join(dir, "secret.txt"), 0); err != nil {
		t.Fatal(err)
	}
	items, ignored, err := openItems([]string{dir})
	if err != nil || len(items) != 1 || items[0].name != "proj/ok.txt" || ignored != 1 {
		t.Errorf("items %v, ignored %d, err %v", items, ignored, err)
	}
}

func TestSendRefusesAPathTooLongForTheHeader(t *testing.T) {
	maxNameLen = 20
	t.Cleanup(func() { maxNameLen = 4000 })
	dir := mkTree(t, "proj", map[string]string{"a-file-with-a-long-name.txt": "x"})
	if _, _, err := openItems([]string{dir}); err == nil || !strings.Contains(err.Error(), "too long") {
		t.Fatalf("err = %v", err)
	}
}

func TestSendFolderLeavesUnreadableFoldersOut(t *testing.T) {
	if os.Getuid() == 0 || runtime.GOOS == "windows" {
		t.Skip("file permissions do not stop this user")
	}
	dir := mkTree(t, "proj", map[string]string{"ok/a.txt": "fine", "locked/b.txt": "no"})
	locked := filepath.Join(dir, "locked")
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(locked, 0o700) }) // so the temp dir can be removed
	items, ignored, err := openItems([]string{dir})
	if err != nil || len(items) != 1 || items[0].name != "proj/ok/a.txt" || ignored != 1 {
		t.Errorf("items %v, ignored %d, err %v", items, ignored, err)
	}
}

func TestSaveStateReplacesTheFileWithoutLeavingATemporaryOne(t *testing.T) {
	setup(t)
	for _, folder := range []string{"first", "second"} {
		if err := saveState("k", state{URL: "u", FolderID: folder}); err != nil {
			t.Fatal(err)
		}
	}
	if st, ok := loadState("k"); !ok || st.FolderID != "second" {
		t.Errorf("state = %+v, %v", st, ok)
	}
	path, _ := statePath("k") // not XDG_CACHE_HOME: macOS keeps caches under $HOME/Library/Caches
	cacheFiles := func() int { entries, _ := os.ReadDir(filepath.Dir(path)); return len(entries) }
	if n := cacheFiles(); n != 1 {
		t.Errorf("cache holds %d files, want only the state", n)
	}

	os.WriteFile(path+".tmp", []byte("cut"), 0o600) // a run killed while saving
	removeState("k")
	if n := cacheFiles(); n != 0 {
		t.Errorf("removeState left %d files behind", n)
	}
}
