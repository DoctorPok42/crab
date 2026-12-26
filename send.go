package main

import (
	"bufio"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf16"
)

const headerContentType = "Content-Type"

const sendUsage = "usage: crab send FILE|FOLDER... [--name NAME] [--expire 7d] [--max 3] [--password] [--email ADDR [--message TEXT]] [--jobs 4] [-v] [--progress json]"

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
	if o.progress == "json" {
		con.json, con.tty, con.color = true, false, false
	}

	items, ignored, err := openItems(o.paths)
	if err != nil {
		return err
	}
	if ignored > 0 {
		word := "entries"
		if ignored == 1 {
			word = "entry"
		}
		con.info("%s", con.dim(fmt.Sprintf("%d %s left out (hidden, empty, unreadable or special)", ignored, word)))
	}

	// Refuse up front what the instance would refuse mid-send.
	p, err := c.settings(policyKeys...)
	if err != nil {
		p = nil // unreadable: nothing is checked here, the server judges each file itself
	}
	mayUpload := func() bool { m, err := c.me(); return err != nil || m.IsAdmin } // unknown: let the server say
	if bad := p.check(items, o.days, mayUpload); len(bad) > 0 {
		return refusal(bad)
	}

	meta := o.meta()
	if o.password {
		minLen, _ := p.num("security_file_password_min_length")
		if meta["password"], err = checkedPassword(stdin, stderr, int(minLen)); err != nil {
			return err
		}
	}

	total, err := hashItems(con, items)
	if err != nil {
		return err
	}

	b := &batch{c: c, con: con, meta: meta, folderName: o.name, items: items, total: total, jobs: o.jobs, detailed: o.verbose || len(items) == 1}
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
	name           string // folder name shown on the link; empty = none sent, the instance falls back to the id
	verbose        bool
	jobs           int    // parts of one file sent at the same time
	progress       string // "" or "json"
}

func parseSendArgs(args []string, stderr io.Writer) (sendOptions, error) {
	var o sendOptions
	fs := flag.NewFlagSet("send", flag.ContinueOnError)
	fs.SetOutput(stderr)
	expire := fs.String("expire", "", "expiry in days, e.g. 7d (default: the instance setting)")
	fs.IntVar(&o.maxDl, "max", 0, "maximum downloads (default: the instance setting)")
	fs.StringVar(&o.name, "name", "", "name of the shared folder (default: none, the instance shows its id)")
	fs.BoolVar(&o.password, "password", false, "protect the link with a password (asked, or read from CRAB_PASSWORD)")
	fs.StringVar(&o.email, "email", "", "email the link to this address")
	fs.StringVar(&o.message, "message", "", "message added to the email (needs --email)")
	fs.BoolVar(&o.verbose, "verbose", false, "one line per file")
	fs.BoolVar(&o.verbose, "v", false, "short for --verbose")
	fs.StringVar(&o.progress, "progress", "", `"json": one JSON line per progress update on stderr, for a program to read`)
	fs.IntVar(&o.jobs, "jobs", 4, "requests in flight at once (files, parts, completions), 1 to 16")

	var err error
	if o.paths, err = parsePositionals(fs, args); err != nil {
		return o, err
	}
	if len(o.paths) == 0 {
		return o, errors.New(sendUsage)
	}
	if o.days, err = parseDays(*expire); err != nil {
		return o, err
	}
	o.name = strings.TrimSpace(o.name) // blank, e.g. an unset $VAR in CI: no name, like leaving --name out
	switch {
	case o.maxDl < 0:
		return o, errors.New("--max must be positive")
	case o.progress != "" && o.progress != "json":
		return o, fmt.Errorf("invalid --progress %q: only json", o.progress)
	case o.jobs < 1 || o.jobs > 16:
		return o, errors.New("--jobs must be between 1 and 16")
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
		if err := it.hashFile(func(n int64) { hb.set(hashed + n) }); err != nil {
			hb.abort()
			return 0, fmt.Errorf("%s: %w", it.name, err)
		}
		hashed += it.size
	}
	hb.finish("Hashed")
	return total, nil
}

// item is one file of the batch. It is opened only while read, so a folder of thousands of files
// does not run out of file descriptors.
type item struct {
	name    string // shown on the link; "folder/sub/file" for a file found in a folder
	path    string
	size    int64
	hash    string
	modTime time.Time // when the hash was taken, to notice a file rewritten while it is sent
}

// unchanged fails when the file was rewritten since it was hashed: the bytes sent would not match the hash
// CrabS3 deduplicates on. shortcut: compares size and modification time, so a rewrite inside one clock tick
// of the file system (1-2 s on some) goes unseen; hash again after sending if that matters.
func (it *item) unchanged() error {
	info, err := os.Stat(it.path)
	if err != nil {
		return err
	}
	if info.Size() != it.size || !info.ModTime().Equal(it.modTime) {
		return errors.New("changed while it was being sent: run the command again once it stops changing")
	}
	return nil
}

func (it *item) hashFile(onRead func(int64)) error {
	f, err := os.Open(it.path)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	it.modTime = info.ModTime()
	r := &countingReader{r: f, onRead: onRead}
	if it.hash, err = contentHash(r); err != nil {
		return err
	}
	if r.n != it.size { // the hash would not match the bytes sent, and CrabS3 deduplicates on it
		return errors.New("changed while it was being read: run the command again once it stops changing")
	}
	return nil
}

// openItems lists the files to send: each FILE, and every file under each FOLDER, named by its path
// from that folder so the download ZIP rebuilds the tree. It refuses empty FILEs and two files with
// the same name. In folders it leaves out hidden, empty and special files, and returns how many.
// maxNameLen caps a name once escaped: it travels in the X-Filename header, and proxies refuse a header
// line near 4 to 8 KB. CrabS3 itself sets no limit on a name. A variable so a test can lower it: the
// file system refuses paths this long.
var maxNameLen = 4000

func openItems(paths []string) (items []*item, ignored int, err error) {
	names := map[string]bool{}
	add := func(name, path string, size int64) error {
		if len(url.PathEscape(name)) > maxNameLen {
			return fmt.Errorf("%s: the path is too long to send as a name (over %d characters once escaped)", name, maxNameLen)
		}
		if names[name] {
			return fmt.Errorf("two files are named %s: the link would show both under the same name", name)
		}
		names[name] = true
		items = append(items, &item{name: name, path: path, size: size})
		return nil
	}
	for _, p := range paths {
		skipped, err := addPath(p, add)
		if err != nil {
			return nil, 0, err
		}
		ignored += skipped
	}
	return items, ignored, nil
}

// addPath adds a file, or the files of a folder, and returns how many folder entries were left out.
func addPath(p string, add func(name, path string, size int64) error) (skipped int, err error) {
	info, err := os.Stat(p)
	if err != nil {
		return 0, err
	}
	if !info.IsDir() {
		if info.Size() == 0 {
			return 0, errors.New(p + " is empty: there is nothing to send")
		}
		return 0, add(filepath.Base(p), p, info.Size())
	}
	added, skipped, err := walkFolder(p, add)
	if err == nil && added == 0 {
		err = errors.New(p + " has no file to send")
	}
	return skipped, err
}

// walkFolder adds the regular, non-empty, non-hidden files under dir, in a stable order (the resume
// state depends on it). Symlinks are left out: they could loop or point outside the folder.
func walkFolder(dir string, add func(name, path string, size int64) error) (added, skipped int, err error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return 0, 0, err
	}
	root := filepath.Base(abs)                             // the name the person typed, even when it is a symlink
	if abs, err = filepath.EvalSymlinks(abs); err != nil { // WalkDir does not follow a symlinked root
		return 0, 0, err
	}
	err = filepath.WalkDir(abs, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if path == abs {
				return err
			}
			skipped++ // a folder we cannot read: left out, like a file we cannot read
			return nil
		}
		if path != abs && strings.HasPrefix(d.Name(), ".") { // .git, .DS_Store…
			skipped++
			return skipHidden(d)
		}
		if d.IsDir() {
			return nil
		}
		size, ok := sendable(path, d)
		if !ok {
			skipped++
			return nil
		}
		rel, _ := filepath.Rel(abs, path)
		added++
		return add(root+"/"+filepath.ToSlash(rel), path, size)
	})
	return added, skipped, err
}

// skipHidden skips a hidden folder whole, and just passes over a hidden file.
func skipHidden(d fs.DirEntry) error {
	if d.IsDir() {
		return filepath.SkipDir
	}
	return nil
}

// sendable reports the size of a regular, non-empty, readable file; anything else (symlink, socket,
// empty, no permission, gone since the listing) is left out, so one bad file does not stop a whole folder.
func sendable(path string, d fs.DirEntry) (size int64, ok bool) {
	info, err := d.Info()
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
		return 0, false
	}
	f, err := os.Open(path)
	if err != nil {
		return 0, false
	}
	f.Close()
	return info.Size(), true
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
// minLen 0 means the instance does not say.
func checkedPassword(stdin io.Reader, stderr io.Writer, minLen int) (string, error) {
	pw, err := askPassword(stdin, stderr)
	if err != nil {
		return "", err
	}
	if minLen > 0 && len(utf16.Encode([]rune(pw))) < minLen { // JavaScript's length, as the server counts
		return "", fmt.Errorf("the password must be at least %d characters long", minLen)
	}
	return pw, nil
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
	c    *client
	con  *console
	meta map[string]string
	// folderName is sent with finish, complete and dedupe-check; empty means the field is left out.
	folderName string
	items      []*item
	key        string
	st         state
	total      int64 // bytes of every file, for the batch progress
	// jobs is how many requests are in flight at once: files are sent by min(jobs, files) workers,
	// and each worker sends partJobs parts of its file at a time, so the total stays near jobs.
	jobs, partJobs int
	mu             sync.Mutex // guards st: files are sent in parallel
	shared         *bar       // the one bar of a batch of several files; nil for a single file
	finished       atomic.Int32
	// detailed prints a line per file (one file, or --verbose); otherwise one bar and one summary for the batch.
	detailed  bool
	sent      atomic.Int64 // bytes actually sent by this run
	startedAt time.Time    // when this run started sending
	skipped   atomic.Int32 // files already sent or already on the instance
	stopSpin  func()       // ends the resume spinner, if one runs
}

// endSpin ends the resume spinner before anything else takes the line.
func (b *batch) endSpin() {
	if b.stopSpin != nil {
		b.stopSpin()
	}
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
		// Checking the files a previous run sent takes a round trip each, with nothing else on screen.
		b.stopSpin = b.con.spin(func() string { return "Resuming the previous upload" })
		defer b.endSpin()
	}
	b.st = st

	b.startedAt = time.Now()
	toComplete, err := b.sendFiles()
	if err != nil {
		return "", err
	}
	if err := b.completeAll(toComplete); err != nil {
		return "", fmt.Errorf("%w (run the same command again to finish)", err)
	}
	if len(b.items) > 1 {
		b.printSummary()
	}
	removeState(b.key)
	return b.st.FolderID, nil
}

// sendFiles sends every file, min(jobs, files) at a time, and returns the ones that still need a complete,
// in the order of the command line. A batch of several files shares one progress bar.
func (b *batch) sendFiles() ([]*pending, error) {
	workers := min(b.jobs, len(b.items))
	b.partJobs = max(1, b.jobs/workers)
	if len(b.items) > 1 {
		b.shared = b.con.bar("send", b.total, 0)
		b.shared.setFiles(0, len(b.items))
	}
	order := make([]int, len(b.items))
	for i := range order {
		order[i] = i
	}
	queued := make([]*pending, len(b.items)) // each worker fills its own index
	err := forEachParallel(workers, order, func(i int) error {
		p, err := b.sendFile(i, b.items[i])
		if err != nil {
			return b.named(b.items[i], err)
		}
		queued[i] = p
		return nil
	})
	if err != nil {
		if b.shared != nil {
			b.shared.abort()
		}
		return nil, err
	}
	var toComplete []*pending
	for _, p := range queued {
		if p != nil {
			toComplete = append(toComplete, p)
		}
	}
	return toComplete, nil
}

// fileDone counts a file on the shared bar; credit is the bytes of the file that no part reported.
func (b *batch) fileDone(credit int64) {
	if b.shared != nil {
		b.shared.skipBytes(credit)
		b.shared.setFiles(int(b.finished.Add(1)), len(b.items))
	}
}

// mark records a change to one file's state and saves it. Files are sent in parallel, so under the lock.
func (b *batch) mark(i int, set func(*fileState)) {
	b.mu.Lock()
	defer b.mu.Unlock()
	set(&b.st.Files[i])
	b.save()
}

// completeAll makes the batch show up on the instance, only now that every byte is sent:
// a Ctrl-C before leaves nothing visible, and a rerun resumes.
// Each complete is a round trip, so a batch of many files shows a counter meanwhile.
func (b *batch) completeAll(toComplete []*pending) error {
	b.endSpin()
	var done atomic.Int32
	b.con.finishEvent(0, len(toComplete))
	if n := len(toComplete); n > 1 {
		defer b.con.spin(func() string {
			switch k := int(done.Load()); k {
			case 0:
				return fmt.Sprintf("Finishing %d files on the instance", n)
			case n:
				return fmt.Sprintf("Finished %d files on the instance", n)
			default:
				return fmt.Sprintf("Finishing on the instance %d/%d", k, n)
			}
		})()
	}
	err := forEachParallel(b.jobs, toComplete, func(p *pending) error {
		if err := b.complete(p); err != nil {
			return b.named(b.items[p.i], err)
		}
		b.con.finishEvent(int(done.Add(1)), len(toComplete))
		return nil
	})
	if err != nil {
		return err
	}
	return b.c.postJSON("/api/upload/multipart/finish", b.withName(map[string]any{"folderId": b.st.FolderID}), nil)
}

// printSummary is the one line a batch leaves without --verbose.
func (b *batch) printSummary() {
	line := fmt.Sprintf("Sent %d files %s", len(b.items), b.con.dim(throughput(b.sent.Load(), b.sent.Load(), time.Since(b.startedAt))))
	if n := b.skipped.Load(); n > 0 {
		line += b.con.dim(fmt.Sprintf(" · %d already there", n))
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

// withName adds folderName to a request body, only when --name was given.
func (b *batch) withName(body map[string]any) map[string]any {
	if b.folderName != "" {
		body["folderName"] = b.folderName
	}
	return body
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
func (b *batch) sendFile(i int, it *item) (*pending, error) {
	fst := &b.st.Files[i]
	if fst.Done {
		b.skip(it, "already sent")
		return nil, nil
	}

	var sess session
	if fst.FileID != "" {
		var skip bool
		var err error
		if sess, skip, err = b.resumeSession(i, it); skip || err != nil {
			return nil, err
		}
	}

	if fst.FileID == "" {
		dup, err := b.dedupe(it)
		if err != nil {
			return nil, err
		}
		if dup {
			b.mark(i, markDone)
			b.skip(it, "already on the instance: linked, nothing re-sent")
			return nil, nil
		}
		if sess, err = b.start(it); err != nil {
			return nil, err
		}
		b.mark(i, func(f *fileState) { f.FileID = sess.FileID })
	}

	parts, err := b.sendParts(it, fst.FileID, sess)
	if err != nil {
		return nil, fmt.Errorf("%w (run the same command again to resume)", err)
	}
	if err := it.unchanged(); err != nil {
		return nil, err
	}
	return &pending{i: i, uploadID: sess.UploadID, parts: parts}, nil
}

func markDone(f *fileState) { f.Done = true }

// resumeSession asks where an earlier upload of the file stands. skip is true when it needs nothing more;
// when the server forgot the upload, the file's id is cleared so the caller starts it over.
func (b *batch) resumeSession(i int, it *item) (sess session, skip bool, err error) {
	sess, err = b.fetchSession(b.st.Files[i].FileID)
	var se *statusError
	switch {
	case errors.As(err, &se) && se.status == http.StatusConflict: // completed, but the run stopped before saving it
		b.mark(i, markDone)
		b.skip(it, "")
		return sess, true, nil
	case errors.As(err, &se) && (se.status == http.StatusNotFound || se.status == http.StatusGone):
		b.mark(i, func(f *fileState) { f.FileID = "" })
		return sess, false, nil
	}
	return sess, false, err
}

// complete turns a sent file into a real file on the instance, and records it so a rerun skips it.
func (b *batch) complete(p *pending) error {
	it := b.items[p.i]
	if err := b.c.postJSON("/api/upload/multipart/complete", b.withName(map[string]any{
		"fileId": b.st.Files[p.i].FileID, "folderId": b.st.FolderID, "uploadId": p.uploadID, "parts": p.parts, "metadata": b.metaFor(it),
	}), nil); err != nil {
		return err
	}
	b.mark(p.i, markDone)
	return nil
}

// skip counts a file that needs no upload, and names it when the output is detailed.
func (b *batch) skip(it *item, why string) {
	b.skipped.Add(1)
	if b.detailed && why != "" {
		b.con.ok("%s %s", it.name, why)
	}
	b.fileDone(it.size)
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
	err := b.c.postJSON("/api/upload/dedupe-check", b.withName(map[string]any{"hash": it.hash, "folderId": b.st.FolderID, "metadata": b.metaFor(it)}), &res)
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

// partPlan is the parts of one file, and which of them the server already has.
type partPlan struct {
	size, chunk int64
	total       int
	etags       []string // index = part number; empty = not on the server yet
}

func newPartPlan(it *item, sess session) *partPlan {
	p := &partPlan{size: it.size, chunk: sess.ChunkSize, total: int((it.size + sess.ChunkSize - 1) / sess.ChunkSize)}
	p.etags = make([]string, p.total+1)
	for _, up := range sess.UploadedParts { // the parts a previous run sent
		if up.PartNumber >= 1 && up.PartNumber <= p.total {
			p.etags[up.PartNumber] = up.ETag
		}
	}
	return p
}

func (p *partPlan) partSize(n int) int64 { return min(p.chunk, p.size-int64(n-1)*p.chunk) }

// missing lists the part numbers to send, and sent is the bytes the server already has.
func (p *partPlan) missing() (todo []int, sent int64) {
	for n := 1; n <= p.total; n++ {
		if p.etags[n] == "" {
			todo = append(todo, n)
		} else {
			sent += p.partSize(n)
		}
	}
	return todo, sent
}

func (p *partPlan) parts() []part {
	parts := make([]part, 0, p.total)
	for n := 1; n <= p.total; n++ {
		parts = append(parts, part{PartNumber: n, ETag: p.etags[n]})
	}
	return parts
}

// sendParts sends the parts the server does not have yet, b.partJobs at a time, and returns them all in order.
func (b *batch) sendParts(it *item, fileID string, sess session) ([]part, error) {
	if sess.ChunkSize <= 0 {
		return nil, fmt.Errorf("server sent an invalid part size %d", sess.ChunkSize)
	}
	f, err := os.Open(it.path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	plan := newPartPlan(it, sess)
	todo, already := plan.missing()
	if len(todo) == 0 { // a previous run sent every byte: nothing to show but one line
		if b.detailed {
			b.con.ok("%s already on the server", it.name)
		}
		b.fileDone(it.size)
		return plan.parts(), nil
	}
	if len(todo) < plan.total && b.detailed {
		b.con.info("Resuming: %d/%d parts already on the server", plan.total-len(todo), plan.total)
	}
	bar := b.partsBar(it, already)
	if err := b.uploadParts(it, f, fileID, sess.Token, plan, todo, bar); err != nil {
		if b.shared == nil {
			bar.abort()
		}
		return nil, err
	}
	switch {
	case b.shared == nil:
		bar.finish("Sent " + it.name)
	case b.detailed:
		b.con.ok("Sent %s %s", it.name, b.con.dim(formatBytes(it.size)))
	}
	b.sent.Add(it.size - already)
	b.fileDone(0)
	return plan.parts(), nil
}

// uploadParts sends the parts in todo, b.partJobs at a time, and stores their ETags in the plan.
func (b *batch) uploadParts(it *item, f *os.File, fileID, token string, plan *partPlan, todo []int, bar *bar) error {
	var (
		done atomic.Int32 // parts finished, for the plain output
		tok  = &uploadToken{value: token}
	)
	return forEachParallel(b.partJobs, todo, func(n int) error {
		var counted int64 // this part's bytes already on the bar; a retry reads from 0 again and takes them back
		body := io.NewSectionReader(f, int64(n-1)*plan.chunk, plan.partSize(n))
		etag, err := b.sendPartRenewing(tok, fileID, n, body, func(read int64) {
			bar.add(read - counted)
			counted = read
		})
		if err != nil {
			return fmt.Errorf("part %d/%d: %w", n, plan.total, err)
		}
		plan.etags[n] = etag // each worker writes its own index
		bar.add(plan.partSize(n) - counted)
		sent := int(done.Add(1)) + plan.total - len(todo)
		if b.shared == nil {
			bar.plain(sent, plan.total)
		} else if plan.total > 1 || b.detailed { // one-part files stay silent without --verbose
			b.con.plainf("  %s part %d/%d", it.name, sent, plan.total)
		}
		return nil
	})
}

// forEachParallel runs fn on every item with up to jobs goroutines. The first error stops new items
// from starting and is the one returned; the items already running finish.
func forEachParallel[T any](jobs int, items []T, fn func(T) error) error {
	var (
		wg       sync.WaitGroup
		failed   atomic.Bool
		errOnce  sync.Once
		firstErr error
		queue    = make(chan T)
	)
	for range min(jobs, len(items)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for item := range queue {
				if failed.Load() {
					continue
				}
				if err := fn(item); err != nil {
					errOnce.Do(func() { firstErr = err })
					failed.Store(true)
				}
			}
		}()
	}
	for _, item := range items {
		if failed.Load() {
			break
		}
		queue <- item
	}
	close(queue)
	wg.Wait()
	return firstErr
}

// partsBar is the progress bar a file reports to: its own, or the batch's when there are several files.
func (b *batch) partsBar(it *item, already int64) *bar {
	b.endSpin()
	if b.shared != nil {
		b.shared.skipBytes(already)
		return b.shared
	}
	return b.con.bar("send", it.size, already)
}

// uploadToken is the upload token the parts of one file share; a renewal replaces it for all of them.
type uploadToken struct {
	mu        sync.Mutex
	value     string
	renewedAt time.Time
}

// sendPartRenewing sends one part; the upload token lasts 6 h, so on a 401 it gets a new one and retries once.
// Parts sent at the same time all see the 401: the first renews, the others retry with its token.
func (b *batch) sendPartRenewing(tok *uploadToken, fileID string, n int, body *io.SectionReader, onRead func(int64)) (string, error) {
	tok.mu.Lock()
	used := tok.value
	tok.mu.Unlock()
	etag, err := b.sendPart(used, n, body, onRead)
	var se *statusError
	if !errors.As(err, &se) || se.status != http.StatusUnauthorized {
		return etag, err
	}

	tok.mu.Lock()
	if tok.value == used {
		// A token renewed a moment ago and refused already will not be helped by another one.
		if time.Since(tok.renewedAt) < time.Minute {
			tok.mu.Unlock()
			return "", err
		}
		fresh, ferr := b.fetchSession(fileID)
		if ferr != nil {
			tok.mu.Unlock()
			return "", ferr
		}
		tok.value, tok.renewedAt = fresh.Token, time.Now()
	}
	current := tok.value
	tok.mu.Unlock()
	body.Seek(0, io.SeekStart)
	return b.sendPart(current, n, body, onRead)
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

// parsePositionals lets flags come before or after the files: crab send a.zip b.pdf --expire 7d.
// The caller checks how many it expects.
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
	// Written aside then renamed: a Ctrl-C in the middle leaves the old state, not a cut file
	// that would make the next run start over.
	if err := os.WriteFile(path+".tmp", data, 0o600); err != nil {
		return err
	}
	return os.Rename(path+".tmp", path)
}

func removeState(key string) {
	if path, err := statePath(key); err == nil {
		os.Remove(path)
		os.Remove(path + ".tmp") // left by a run killed while saving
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
