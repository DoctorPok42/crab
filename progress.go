package main

import (
	"fmt"
	"io"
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
	lastPlain int  // last part number printed in plain mode
	quiet     bool // one file among many, without --verbose: no summary line, no line for single-part files
	// For a file inside a batch: the whole batch size, the bytes of the files before this one, and what
	// this run sent before it since the batch started, so speed and time left do not restart at each file.
	batchTotal, batchBefore, batchSent int64
	batchStart                         time.Time
}

// inBatch adds the whole batch to the line: total progress, and a speed and time left over every file.
func (b *bar) inBatch(total, before, sent int64, start time.Time) *bar {
	b.batchTotal, b.batchBefore, b.batchSent, b.batchStart = total, before, sent, start
	return b
}

func (c *console) bar(label string, total, already int64) *bar {
	return &bar{c: c, label: label, total: total, done: already, base: already, start: time.Now()}
}

func (b *bar) set(done int64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.done = done
	if b.c.tty && time.Since(b.lastDraw) >= 100*time.Millisecond {
		b.lastDraw = time.Now()
		b.c.draw(b.line())
	}
}

// plain prints one line per finished part when there is no terminal to redraw on.
func (b *bar) plain(n, total int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.c.tty && n != b.lastPlain && !(b.quiet && total == 1) {
		b.lastPlain = n
		fmt.Fprintf(b.c.w, "  %s part %d/%d · %s / %s\n", b.label, n, total, formatBytes(b.done), formatBytes(b.total))
	}
}

// finish leaves a summary line in place of the bar. A quiet bar stays on screen until the next one draws.
func (b *bar) finish(summary string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.quiet && b.c.tty {
		b.lastDraw = time.Time{}
		b.c.draw(b.line()) // show the file at 100 % rather than its last throttled frame
	}
	if !b.quiet {
		b.c.ok("%s %s", summary, b.c.dim(throughput(b.total-b.base, b.done-b.base, time.Since(b.start))))
	}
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
		frac = float64(b.done) / float64(b.total)
	}
	filled := int(frac * width)
	speed := rate(b.done-b.base, time.Since(b.start))
	remaining, total := b.total-b.done, ""
	if b.batchTotal > 0 {
		speed = rate(b.batchSent+b.done-b.base, time.Since(b.batchStart))
		remaining = b.batchTotal - b.batchBefore - b.done
		total = fmt.Sprintf("  · total %s / %s", formatBytes(b.batchBefore+b.done), formatBytes(b.batchTotal))
	}
	eta := "…"
	if speed > 0 {
		eta = formatDuration(time.Duration(float64(remaining) / float64(speed) * float64(time.Second)))
	}
	return fmt.Sprintf("  %s %s %3d%%  %s / %s%s  %s",
		b.label,
		b.c.paint("36", strings.Repeat("█", filled))+b.c.dim(strings.Repeat("░", width-filled)),
		int(frac*100),
		formatBytes(b.done), formatBytes(b.total), total,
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
