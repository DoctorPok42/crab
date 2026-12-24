package main

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

const headerContentType = "Content-Type"

const sendUsage = "usage: crab send FILE... [--expire 7d] [--max 3] [--password] [--email ADDR [--message TEXT]] [-v]"

// send uploads one or more files under a single link, following CrabS3/doc/api-cli.md.
func send(args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	o, err := parseSendArgs(args, stderr)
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
	con := newConsole(stderr)

	items, err := openItems(o.paths)
	if err != nil {
		return err
	}
	defer func() {
		for _, it := range items {
			it.f.Close()
		}
	}()

	meta := o.meta()
	if o.password {
		if meta["password"], err = c.checkedPassword(stdin, stderr); err != nil {
			return err
		}
	}

	total, err := hashItems(con, items)
	if err != nil {
		return err
	}

	b := &batch{c: c, con: con, meta: meta, items: items, total: total, detailed: o.verbose || len(items) == 1}
	folderID, err := b.run()
	if err != nil {
		return err
	}

	link := base + "/file/" + folderID
	if copyToClipboard(link) {
		con.ok("Link copied to the clipboard")
	}
	if s := summary(o.days, o.maxDl, o.password, o.email); s != "" {
		con.info("%s", con.dim(s))
	}
	fmt.Fprintln(stdout, newConsole(stdout).paint("1;4", link))
	return nil
}

// sendOptions is the command line of crab send, checked.
type sendOptions struct {
	paths          []string
	days, maxDl    int
	password       bool
	email, message string
	verbose        bool
}

func parseSendArgs(args []string, stderr io.Writer) (sendOptions, error) {
	var o sendOptions
	fs := flag.NewFlagSet("send", flag.ContinueOnError)
	fs.SetOutput(stderr)
	expire := fs.String("expire", "", "expiry in days, e.g. 7d (default: the instance setting)")
	fs.IntVar(&o.maxDl, "max", 0, "maximum downloads (default: the instance setting)")
	fs.BoolVar(&o.password, "password", false, "protect the link with a password (asked, or read from CRAB_PASSWORD)")
	fs.StringVar(&o.email, "email", "", "email the link to this address")
	fs.StringVar(&o.message, "message", "", "message added to the email (needs --email)")
	fs.BoolVar(&o.verbose, "verbose", false, "one line per file")
	fs.BoolVar(&o.verbose, "v", false, "short for --verbose")

	var err error
	if o.paths, err = parsePositionals(fs, args); err != nil {
		return o, err
	}
	if o.days, err = parseDays(*expire); err != nil {
		return o, err
	}
	switch {
	case o.maxDl < 0:
		return o, errors.New("--max must be positive")
	case o.email != "" && !strings.Contains(o.email, "@"):
		return o, fmt.Errorf("invalid --email %q", o.email)
	case o.message != "" && o.email == "":
		return o, errors.New("--message needs --email")
	}
	return o, nil
}

// meta is the metadata shared by every file of the batch.
func (o sendOptions) meta() map[string]string {
	m := map[string]string{}
	if o.days > 0 {
		m["expireAfter"] = strconv.Itoa(o.days)
	}
	if o.maxDl > 0 {
		m["maxDownloads"] = strconv.Itoa(o.maxDl)
	}
	if o.email != "" {
		m["emailRecipient"] = o.email
		m["emailMessage"] = o.message
	}
	return m
}

// hashItems fills each item's content hash behind one progress bar, and returns the batch size.
func hashItems(con *console, items []*item) (int64, error) {
	var total int64
	for _, it := range items {
		total += it.size
	}
	if len(items) == 1 {
		con.info("%s %s", items[0].name, con.dim(formatBytes(total)))
	} else {
		con.info("%d files %s", len(items), con.dim(formatBytes(total)))
	}
	hb := con.bar("hash", total, 0)
	var hashed int64
	for _, it := range items {
		var err error
		if it.hash, err = contentHash(&countingReader{r: it.f, onRead: func(n int64) { hb.set(hashed + n) }}); err != nil {
			hb.abort()
			return 0, fmt.Errorf("%s: %w", it.name, err)
		}
		hashed += it.size
	}
	hb.finish("Hashed")
	return total, nil
}

// item is one file of the batch.
type item struct {
	name string
	f    *os.File
	size int64
	hash string
}

// openItems refuses folders, empty files and two files with the same name: the link only shows names.
func openItems(paths []string) ([]*item, error) {
	var items []*item
	names := map[string]bool{}
	fail := func(err error) ([]*item, error) {
		for _, it := range items {
			it.f.Close()
		}
		return nil, err
	}
	for _, p := range paths {
		name := filepath.Base(p)
		if names[name] {
			return fail(fmt.Errorf("two files are named %s: the link would show both under the same name", name))
		}
		names[name] = true
		f, err := os.Open(p)
		if err != nil {
			return fail(err)
		}
		info, err := f.Stat()
		if err == nil && info.IsDir() {
			err = errors.New(p + " is a folder: send its files (crab send " + p + "/*) or an archive")
		}
		if err == nil && info.Size() == 0 {
			err = errors.New(p + " is empty: there is nothing to send")
		}
		if err != nil {
			f.Close()
			return fail(err)
		}
		items = append(items, &item{name: name, f: f, size: info.Size()})
	}
	return items, nil
}

// askPassword reads CRAB_PASSWORD, or asks twice on a terminal so a typo does not lock the link.
func askPassword(stdin io.Reader, stderr io.Writer) (string, error) {
	if pw := os.Getenv("CRAB_PASSWORD"); pw != "" {
		return pw, nil
	}
	f, ok := stdin.(*os.File)
	if !ok || !newConsole(f).tty {
		return "", errors.New("--password needs a terminal to ask for it, or CRAB_PASSWORD")
	}
	in := bufio.NewReader(stdin)
	fmt.Fprint(stderr, "Password: ")
	pw, err := readSecret(stdin, in)
	fmt.Fprintln(stderr)
	if err != nil {
		return "", err
	}
	if pw == "" {
		return "", errors.New("empty password")
	}
	fmt.Fprint(stderr, "Again: ")
	again, err := readSecret(stdin, in)
	fmt.Fprintln(stderr)
	if err != nil {
		return "", err
	}
	if again != pw {
		return "", errors.New("the passwords do not match")
	}
	return pw, nil
}

// checkedPassword asks for the password and checks its length now: the server checks it only at complete,
// after every byte is sent.
func (c *client) checkedPassword(stdin io.Reader, stderr io.Writer) (string, error) {
	pw, err := askPassword(stdin, stderr)
	if err != nil {
		return "", err
	}
	if minLen, ok := c.passwordMinLength(); ok && len(pw) < minLen {
		return "", fmt.Errorf("the password must be at least %d characters long", minLen)
	}
	return pw, nil
}

// passwordMinLength reads the instance setting; ok is false when the instance does not say.
func (c *client) passwordMinLength() (int, bool) {
	const key = "security_file_password_min_length"
	req, _ := http.NewRequest(http.MethodGet, c.url+"/api/settings?keys="+key, nil)
	var res struct {
		Settings map[string]any `json:"settings"`
	}
	if c.do(req, &res) != nil {
		return 0, false
	}
	n, ok := res.Settings[key].(float64)
	return int(n), ok && n > 0
}

// summary describes the batch options for the last line.
func summary(days, maxDl int, password bool, email string) string {
	var s []string
	if days > 0 {
		s = append(s, fmt.Sprintf("expires in %d day(s)", days))
	}
	if maxDl > 0 {
		s = append(s, fmt.Sprintf("max %d download(s)", maxDl))
	}
	if password {
		s = append(s, "password protected")
	}
	if email != "" {
		s = append(s, "emailed to "+email)
	}
	return strings.Join(s, " · ")
}

// batch sends files under one folder, hence one link. Its state is saved as it goes, so a rerun resumes.
type batch struct {
	c     *client
	con   *console
	meta  map[string]string
	items []*item
	key   string
	st    state
	total int64 // bytes of every file, for the batch progress
	// detailed prints a line per file (one file, or --verbose); otherwise one bar and one summary for the batch.
	detailed  bool
	sent      int64     // bytes actually sent by this run
	startedAt time.Time // when this run started sending
	skipped   int       // files already sent or already on the instance
}

// state is what a rerun needs to resume, saved in the user cache dir. Files follow the command's order.
type state struct {
	URL      string      `json:"url"`
	FolderID string      `json:"folderId"`
	Files    []fileState `json:"files"`
}

type fileState struct {
	FileID string `json:"fileId,omitempty"`
	Done   bool   `json:"done,omitempty"`
}

type part struct {
	PartNumber int    `json:"PartNumber"`
	ETag       string `json:"ETag"`
}

type session struct {
	FileID        string `json:"fileId"`
	UploadID      string `json:"uploadId"`
	Token         string `json:"token"`
	ChunkSize     int64  `json:"chunkSize"`
	UploadedParts []part `json:"uploadedParts"`
}

// batchKey names the state file: the same files in the same order are the same batch.
func batchKey(items []*item) string {
	h := sha256.New()
	for _, it := range items {
		fmt.Fprintf(h, "%s\x00%s\x00", it.hash, it.name)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func (b *batch) run() (folderID string, err error) {
	b.key = batchKey(b.items)
	st, ok := loadState(b.key)
	resumed := ok && st.URL == b.c.url && len(st.Files) == len(b.items)
	if !resumed {
		st = state{URL: b.c.url, FolderID: newUUID(), Files: make([]fileState, len(b.items))}
	}
	if resumed && !b.detailed {
		b.con.info("Resuming the previous upload")
	}
	b.st = st

	b.startedAt = time.Now()
	var before int64 // bytes of the files already handled, done or skipped
	var toComplete []*pending
	for i, it := range b.items {
		p, err := b.sendFile(i, it, before)
		before += it.size
		if err != nil {
			return "", b.named(it, err)
		}
		if p != nil {
			toComplete = append(toComplete, p)
		}
	}
	if err := b.completeAll(toComplete); err != nil {
		return "", fmt.Errorf("%w (run the same command again to finish)", err)
	}
	if !b.detailed {
		b.printSummary()
	}
	removeState(b.key)
	return b.st.FolderID, nil
}

// completeAll makes the batch show up on the instance, only now that every byte is sent:
// a Ctrl-C before leaves nothing visible, and a rerun resumes.
func (b *batch) completeAll(toComplete []*pending) error {
	for _, p := range toComplete {
		if err := b.complete(p); err != nil {
			return b.named(b.items[p.i], err)
		}
	}
	return b.postJSON("/api/upload/multipart/finish", map[string]any{"folderId": b.st.FolderID}, nil)
}

// printSummary is the one line a batch leaves without --verbose.
func (b *batch) printSummary() {
	line := fmt.Sprintf("Sent %d files %s", len(b.items), b.con.dim(throughput(b.sent, b.sent, time.Since(b.startedAt))))
	if b.skipped > 0 {
		line += b.con.dim(fmt.Sprintf(" · %d already there", b.skipped))
	}
	b.con.ok("%s", line)
}

// named prefixes an error with the file name when the batch has several files.
func (b *batch) named(it *item, err error) error {
	if len(b.items) > 1 {
		return fmt.Errorf("%s: %w", it.name, err)
	}
	return err
}

func (b *batch) save() {
	if err := saveState(b.key, b.st); err != nil {
		b.con.warn("cannot save resume state: %v", err)
	}
}

func (b *batch) metaFor(it *item) map[string]string {
	m := map[string]string{"filename": it.name, "size": strconv.FormatInt(it.size, 10)}
	for k, v := range b.meta {
		m[k] = v
	}
	return m
}

// pending is a file whose bytes are all on the server, waiting for complete.
type pending struct {
	i        int
	uploadID string
	parts    []part
}

// sendFile sends the bytes of one file, picking up where a previous run stopped. It does not complete it:
// a file appears on the instance only once completed, and run completes the whole batch at the end.
// It returns nil when the file needs no complete (already done, or deduplicated).
func (b *batch) sendFile(i int, it *item, before int64) (*pending, error) {
	fst := &b.st.Files[i]
	if fst.Done {
		b.skip("%s already sent", it.name)
		return nil, nil
	}

	var sess session
	if fst.FileID != "" {
		var err error
		sess, err = b.fetchSession(fst.FileID)
		var se *statusError
		switch {
		case errors.As(err, &se) && se.status == http.StatusConflict: // completed, but the run stopped before saving it
			b.skipped++
			fst.Done = true
			b.save()
			return nil, nil
		case errors.As(err, &se) && (se.status == http.StatusNotFound || se.status == http.StatusGone):
			fst.FileID = "" // the server forgot it: start this file over
		case err != nil:
			return nil, err
		}
	}

	if fst.FileID == "" {
		dup, err := b.dedupe(it)
		if err != nil {
			return nil, err
		}
		if dup {
			b.skip("%s already on the instance: linked, nothing re-sent", it.name)
			fst.Done = true
			b.save()
			return nil, nil
		}
		if sess, err = b.start(it); err != nil {
			return nil, err
		}
		fst.FileID = sess.FileID
		b.save()
	}

	parts, err := b.sendParts(it, fst.FileID, sess, i, before)
	if err != nil {
		return nil, fmt.Errorf("%w (run the same command again to resume)", err)
	}
	return &pending{i: i, uploadID: sess.UploadID, parts: parts}, nil
}

// complete turns a sent file into a real file on the instance, and records it so a rerun skips it.
func (b *batch) complete(p *pending) error {
	it, fst := b.items[p.i], &b.st.Files[p.i]
	if err := b.postJSON("/api/upload/multipart/complete", map[string]any{
		"fileId": fst.FileID, "folderId": b.st.FolderID, "uploadId": p.uploadID, "parts": p.parts, "metadata": b.metaFor(it),
	}, nil); err != nil {
		return err
	}
	fst.Done = true
	b.save()
	return nil
}

// skip counts a file that needs no upload, and names it when the output is detailed.
func (b *batch) skip(format string, a ...any) {
	b.skipped++
	if b.detailed {
		b.con.ok(format, a...)
	}
}

// fetchSession asks the server where an upload stands; it also hands out a fresh upload token.
func (b *batch) fetchSession(fileID string) (session, error) {
	req, _ := http.NewRequest(http.MethodPost, b.c.url+"/api/upload/multipart/resume", nil)
	req.Header.Set("X-File-Id", fileID)
	var sess session
	return sess, b.c.do(req, &sess)
}

func (b *batch) dedupe(it *item) (bool, error) {
	var res struct {
		Duplicate bool `json:"duplicate"`
	}
	err := b.postJSON("/api/upload/dedupe-check", map[string]any{"hash": it.hash, "folderId": b.st.FolderID, "metadata": b.metaFor(it)}, &res)
	return res.Duplicate, err
}

func (b *batch) start(it *item) (session, error) {
	req, _ := http.NewRequest(http.MethodPost, b.c.url+"/api/upload/multipart/start", nil)
	req.Header.Set("X-Filename", url.PathEscape(it.name))
	req.Header.Set("X-File-Size", strconv.FormatInt(it.size, 10))
	req.Header.Set("X-Folder-Id", b.st.FolderID)
	req.Header.Set("X-Content-Hash", it.hash)
	ct := mime.TypeByExtension(filepath.Ext(it.name))
	if ct == "" {
		ct = "application/octet-stream"
	}
	req.Header.Set(headerContentType, ct)
	var sess session
	return sess, b.c.do(req, &sess)
}

// shortcut: parts go one at a time. Upgrade to parallel parts if large files over fast links are common.
func (b *batch) sendParts(it *item, fileID string, sess session, i int, before int64) ([]part, error) {
	if sess.ChunkSize <= 0 {
		return nil, fmt.Errorf("server sent an invalid part size %d", sess.ChunkSize)
	}
	onServer := map[int]string{} // part number → ETag of the parts a previous run sent
	for _, p := range sess.UploadedParts {
		onServer[p.PartNumber] = p.ETag
	}
	total := int((it.size + sess.ChunkSize - 1) / sess.ChunkSize)
	partSize := func(n int) int64 { return min(sess.ChunkSize, it.size-int64(n-1)*sess.ChunkSize) }
	var sent int64
	for n := range onServer {
		sent += partSize(n)
	}
	if len(onServer) > 0 && b.detailed {
		b.con.info("Resuming: %d/%d parts already on the server", len(onServer), total)
	}
	already := sent
	bar := b.partsBar(it, i, before, sent)

	parts := make([]part, 0, total)
	for n := 1; n <= total; n++ {
		etag, ok := onServer[n]
		if !ok {
			body := io.NewSectionReader(it.f, int64(n-1)*sess.ChunkSize, partSize(n))
			var err error
			if etag, err = b.sendPartRenewing(&sess, fileID, n, body, func(read int64) { bar.set(sent + read) }); err != nil {
				bar.abort()
				return nil, fmt.Errorf("part %d/%d: %w", n, total, err)
			}
			sent += partSize(n)
			bar.set(sent)
			bar.plain(n, total)
		}
		parts = append(parts, part{PartNumber: n, ETag: etag})
	}
	bar.finish("Sent " + it.name)
	b.sent += it.size - already
	return parts, nil
}

// partsBar is the progress bar of one file; inside a batch it also shows the whole batch.
func (b *batch) partsBar(it *item, i int, before, sent int64) *bar {
	if len(b.items) == 1 {
		return b.con.bar("send", it.size, sent)
	}
	bar := b.con.bar(fmt.Sprintf("[%d/%d] %s", i+1, len(b.items), it.name), it.size, sent).inBatch(b.total, before, b.sent, b.startedAt)
	bar.quiet = !b.detailed
	return bar
}

// sendPartRenewing sends one part; the upload token lasts 6 h, so on a 401 it gets a new one and retries once.
func (b *batch) sendPartRenewing(sess *session, fileID string, n int, body *io.SectionReader, onRead func(int64)) (string, error) {
	etag, err := b.sendPart(sess.Token, n, body, onRead)
	var se *statusError
	if !errors.As(err, &se) || se.status != http.StatusUnauthorized {
		return etag, err
	}
	fresh, err := b.fetchSession(fileID)
	if err != nil {
		return "", err
	}
	sess.Token = fresh.Token
	body.Seek(0, io.SeekStart)
	return b.sendPart(sess.Token, n, body, onRead)
}

// sendPart retries network errors and 5xx a few times; a 4xx will not get better.
func (b *batch) sendPart(token string, n int, body *io.SectionReader, onRead func(int64)) (string, error) {
	var err error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			time.Sleep(time.Duration(attempt) * retryDelay)
			body.Seek(0, io.SeekStart)
		}
		req, _ := http.NewRequest(http.MethodPost, b.c.url+"/api/upload/multipart/part", &countingReader{r: body, onRead: onRead})
		req.ContentLength = body.Size()
		req.Header.Set(headerContentType, "application/octet-stream")
		req.Header.Set("X-Upload-Token", token)
		req.Header.Set("X-Part-Number", strconv.Itoa(n))
		var res struct {
			ETag string `json:"etag"`
		}
		if err = b.c.do(req, &res); err == nil {
			return res.ETag, nil
		}
		var se *statusError
		if errors.As(err, &se) && se.status < 500 {
			return "", err
		}
	}
	return "", err
}

var retryDelay = 2 * time.Second

func (b *batch) postJSON(path string, body, out any) error {
	data, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, _ := http.NewRequest(http.MethodPost, b.c.url+path, bytes.NewReader(data))
	req.Header.Set(headerContentType, "application/json")
	return b.c.do(req, out)
}

// parsePositionals lets flags come before or after the files: crab send a.zip b.pdf --expire 7d.
func parsePositionals(fs *flag.FlagSet, args []string) ([]string, error) {
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		if fs.NArg() == 0 {
			break
		}
		pos = append(pos, fs.Arg(0))
		args = fs.Args()[1:]
	}
	if len(pos) == 0 {
		return nil, errors.New(sendUsage)
	}
	return pos, nil
}

// parseDays accepts "7" or "7d". CrabS3 counts expiry in whole days.
func parseDays(s string) (int, error) {
	if s == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(strings.TrimSuffix(s, "d"))
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("invalid --expire %q: use whole days, e.g. 7d", s)
	}
	return n, nil
}

func newUUID() string {
	b := make([]byte, 16)
	rand.Read(b)
	b[6] = b[6]&0x0f | 0x40 // version 4
	b[8] = b[8]&0x3f | 0x80 // RFC 4122 variant
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}

func statePath(key string) (string, error) {
	dir, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "crab", key+".json"), nil
}

func loadState(key string) (state, bool) {
	var st state
	path, err := statePath(key)
	if err != nil {
		return st, false
	}
	data, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(data, &st) != nil || st.FolderID == "" {
		return st, false
	}
	return st, true
}

func saveState(key string, st state) error {
	path, err := statePath(key)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	data, _ := json.Marshal(st)
	return os.WriteFile(path, data, 0o600)
}

func removeState(key string) {
	if path, err := statePath(key); err == nil {
		os.Remove(path)
	}
}

// copyToClipboard is best effort: no clipboard tool (a server, CI) is not an error.
// The tools are run from fixed system folders, never looked up in PATH.
var copyToClipboard = func(text string) bool {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("/usr/bin/pbcopy")
	case "windows":
		cmd = exec.Command(`C:\Windows\System32\clip.exe`)
	default:
		if tool := linuxClipboardTool(); tool != nil {
			cmd = exec.Command(tool[0], tool[1:]...)
		}
	}
	if cmd == nil {
		return false
	}
	cmd.Stdin = strings.NewReader(text)
	return cmd.Run() == nil
}

// linuxClipboardTool finds wl-copy (Wayland) or xclip (X11) in the usual system folders, NixOS included.
func linuxClipboardTool() []string {
	var name string
	var args []string
	switch {
	case os.Getenv("WAYLAND_DISPLAY") != "":
		name = "wl-copy"
	case os.Getenv("DISPLAY") != "":
		name, args = "xclip", []string{"-selection", "clipboard"}
	default:
		return nil
	}
	for _, dir := range []string{"/usr/bin", "/bin", "/usr/local/bin", "/run/current-system/sw/bin"} {
		if path := filepath.Join(dir, name); fileExists(path) {
			return append([]string{path}, args...)
		}
	}
	return nil
}

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}
