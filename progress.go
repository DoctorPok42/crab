package main

import (
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"strings"
	"sync"
	"time"

	"golang.org/x/term"
)

// console prints what crab is doing on stderr. On a terminal: colors and a live bar.
// Elsewhere (CI, a log file): plain lines, so logs stay readable.
type console struct {
	w     io.Writer
	tty   bool // live bar redrawn with \r
	color bool
	json  bool       // --progress=json: the bars become one JSON line each on w (see bar.event), for a program that draws its own
	mu    sync.Mutex // the HTTP transport reads request bodies, hence draws the bar, from its own goroutine
	shown bool       // a bar frame is on the current line
	fd    int        // the terminal, to fit frames to its width
}

func newConsole(w io.Writer) *console {
	f, ok := w.(*os.File)
	tty := ok && term.IsTerminal(int(f.Fd()))
	c := &console{w: w, tty: tty, color: tty && os.Getenv("NO_COLOR") == "" && os.Getenv("TERM") != "dumb", fd: -1}
	if tty {
		c.fd = int(f.Fd())
	}
	return c
}

func (c *console) paint(code, s string) string {
	if !c.color {
		return s
	}
	return "\x1b[" + code + "m" + s + "\x1b[0m"
}

func (c *console) ok(format string, a ...any)   { c.println(c.paint("32", "✓"), format, a...) }
func (c *console) info(format string, a ...any) { c.println(c.paint("36", "›"), format, a...) }
func (c *console) warn(format string, a ...any) { c.println(c.paint("33", "!"), format, a...) }

// println replaces a bar frame left on the line, so the bar only vanishes when a message takes its place.
func (c *console) println(mark, format string, a ...any) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.shown {
		fmt.Fprint(c.w, "\r\x1b[K")
		c.shown = false
	}
	fmt.Fprintf(c.w, "%s %s\n", mark, fmt.Sprintf(format, a...))
}

// draw replaces the current line with frame, cut to the terminal width: a frame that wrapped
// would leave its first lines behind, since \r only goes back to the start of the last one.
func (c *console) draw(frame string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if cols, _, err := term.GetSize(c.fd); err == nil && cols > 1 {
		frame = fit(frame, cols-1) // not the last column: some terminals wrap on it
	}
	fmt.Fprint(c.w, "\r\x1b[K"+frame)
	c.shown = true
}

func (c *console) dim(s string) string { return c.paint("2", s) }

// plainf prints one line when there is no terminal to draw a bar on; with one, it prints nothing.
func (c *console) plainf(format string, a ...any) {
	if c.tty {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	fmt.Fprintf(c.w, format+"\n", a...)
}

// spin animates text on the line until stop, which leaves its last value as an info line. text is
// read at each frame, so it can count. Without a terminal it prints the info line right away.
// stop may be called more than once.
func (c *console) spin(text func() string) (stop func()) {
	if !c.tty {
		c.info("%s", text())
		return func() {
			// nothing animates without a terminal, so there is nothing to stop
		}
	}
	quit, ended := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(ended)
		frames := []rune("⠋⠙⠹⠸⠼⠴⠦⠧⠇⠏")
		tick := time.NewTicker(80 * time.Millisecond)
		defer tick.Stop()
		for i := 0; ; i++ {
			c.draw("  " + c.paint("36", string(frames[i%len(frames)])) + " " + text())
			select {
			case <-quit:
				return
			case <-tick.C:
			}
		}
	}()
	var once sync.Once
	return func() {
		once.Do(func() {
			close(quit)
			<-ended
			c.info("%s", text())
		})
	}
}

// fit cuts s to n visible characters, color codes not counted.
// shortcut: counts runes, so wide characters (CJK, emoji) in a file name may still wrap; measure display width if that shows up.
func fit(s string, n int) string {
	var out strings.Builder
	visible, inEscape, colored := 0, false, false
	for _, r := range s {
		switch {
		case r == '\x1b':
			inEscape, colored = true, true
		case inEscape:
			inEscape = !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z')
		case visible == n:
			if colored {
				out.WriteString("\x1b[0m")
			}
			return out.String()
		default:
			visible++
		}
		out.WriteRune(r)
	}
	return out.String()
}

// bar tracks bytes through a long step (hashing, sending) and redraws at most every 100 ms.
type bar struct {
	mu        sync.Mutex // the HTTP transport reads request bodies from its own goroutine
	c         *console
	label     string
	total     int64
	done      int64
	base      int64 // bytes already done before this run (resumed parts): not counted in the speed
	start     time.Time
	lastDraw  time.Time
	lastPlain int // last part number printed in plain mode
	files     int // files finished and in the batch, for the JSON events; 0 total: not a batch
	filesAll  int
}

// inBatch adds the whole batch to the line: total progress, and a speed and time left over every file.
func (c *console) bar(label string, total, already int64) *bar {
	return &bar{c: c, label: label, total: total, done: already, base: already, start: time.Now()}
}

func (b *bar) set(done int64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.done = done
	b.redraw()
}

// add moves the bar by n bytes: parts of several files report to the same bar from their own goroutines.
func (b *bar) add(n int64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.done += n
	b.redraw()
}

// skipBytes counts bytes that were already on the instance: they fill the bar but not the speed.
func (b *bar) skipBytes(n int64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.done += n
	b.base += n
}

// setFiles counts a finished file on the batch bar.
func (b *bar) setFiles(done, total int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.files, b.filesAll = done, total
	b.label = fmt.Sprintf("send %d/%d files", done, total)
}

// redraw repaints at most every 100 ms; the caller holds b.mu.
func (b *bar) redraw() {
	if (b.c.tty || b.c.json) && time.Since(b.lastDraw) >= 100*time.Millisecond {
		b.lastDraw = time.Now()
		if b.c.json {
			b.event()
		} else {
			b.c.draw(b.line())
		}
	}
}

// event writes the bar as one JSON line: {"phase":"send","done":10,"total":40,"files":1,"filesTotal":4,"rate":5,"eta":6}.
// rate (bytes a second) and eta (seconds left) appear once the speed can be measured.
// phase is "hash" or "send" (finish has its own event); files and filesTotal appear for a batch only. The text lines around it stay as they are.
func (b *bar) event() {
	e := map[string]any{"phase": strings.Fields(b.label)[0], "done": b.done, "total": b.total}
	if b.filesAll > 0 {
		e["files"], e["filesTotal"] = b.files, b.filesAll
	}
	if speed := rate(b.done-b.base, time.Since(b.start)); speed > 0 { // same figures as the terminal bar, once measurable
		e["rate"] = speed
		e["eta"] = int(math.Round(float64(max(0, b.total-b.done)) / float64(speed)))
	}
	b.c.emit(e)
}

// emit writes one JSON progress line.
func (c *console) emit(e map[string]any) {
	line, _ := json.Marshal(e)
	c.mu.Lock()
	defer c.mu.Unlock()
	fmt.Fprintf(c.w, "%s\n", line)
}

// finishEvent reports the files completed on the instance once every byte is sent (--progress json only).
func (c *console) finishEvent(done, total int) {
	if c.json {
		c.emit(map[string]any{"phase": "finish", "done": done, "total": total})
	}
}

// plain prints one line per finished part when there is no terminal to redraw on.
func (b *bar) plain(n, total int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.c.tty && !b.c.json && n != b.lastPlain {
		b.lastPlain = n
		fmt.Fprintf(b.c.w, "  %s part %d/%d · %s / %s\n", b.label, n, total, formatBytes(b.done), formatBytes(b.total))
	}
}

// finish leaves a summary line in place of the bar.
func (b *bar) finish(summary string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.c.ok("%s %s", summary, b.c.dim(throughput(b.total-b.base, b.done-b.base, time.Since(b.start))))
}

// throughput reads "12.0 MB in 3s · 4.0 MB/s"; the speed is left out when too short to measure.
func throughput(size, moved int64, elapsed time.Duration) string {
	s := fmt.Sprintf("%s in %s", formatBytes(size), formatDuration(elapsed))
	if r := rate(moved, elapsed); r > 0 {
		s += fmt.Sprintf(" · %s/s", formatBytes(r))
	}
	return s
}

// abort ends the bar line so an error message starts on a fresh line.
func (b *bar) abort() {
	b.c.mu.Lock()
	defer b.c.mu.Unlock()
	if b.c.shown {
		fmt.Fprintln(b.c.w)
		b.c.shown = false
	}
}

func (b *bar) line() string {
	const width = 24
	frac := 0.0
	if b.total > 0 {
		frac = min(1, float64(b.done)/float64(b.total)) // a file that grew while read goes past its size
	}
	filled := int(frac * width)
	speed := rate(b.done-b.base, time.Since(b.start))
	eta := "…"
	if speed > 0 {
		eta = formatDuration(time.Duration(float64(max(0, b.total-b.done)) / float64(speed) * float64(time.Second)))
	}
	return fmt.Sprintf("  %s %s %3d%%  %s / %s  %s",
		b.label,
		b.c.paint("36", strings.Repeat("█", filled))+b.c.dim(strings.Repeat("░", width-filled)),
		int(frac*100),
		formatBytes(b.done), formatBytes(b.total),
		b.c.dim(fmt.Sprintf("%s/s · %s left", formatBytes(speed), eta)))
}

func rate(bytes int64, d time.Duration) int64 {
	if d < 100*time.Millisecond {
		return 0
	}
	return int64(float64(bytes) / d.Seconds())
}

func formatBytes(n int64) string {
	const unit = 1000
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	v, i := float64(n), -1
	for v >= unit && i < 4 {
		v /= unit
		i++
	}
	return fmt.Sprintf("%.1f %cB", v, "kMGTP"[i])
}

func formatDuration(d time.Duration) string {
	d = d.Round(time.Second)
	if d < time.Minute {
		return fmt.Sprintf("%ds", int(d.Seconds()))
	}
	if d < time.Hour {
		return fmt.Sprintf("%dm%02ds", int(d.Minutes()), int(d.Seconds())%60)
	}
	return fmt.Sprintf("%dh%02dm", int(d.Hours()), int(d.Minutes())%60)
}

// countingReader reports how many bytes went through it, for the bar.
type countingReader struct {
	r      io.Reader
	n      int64
	onRead func(n int64)
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	c.onRead(c.n)
	return n, err
}
