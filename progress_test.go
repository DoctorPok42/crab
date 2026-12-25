package main

import (
	"bytes"
	"strings"
	"testing"
	"time"
)

func TestFormatBytes(t *testing.T) {
	cases := map[int64]string{0: "0 B", 999: "999 B", 1000: "1.0 kB", 1_500_000: "1.5 MB", 300_000_000: "300.0 MB", 2_000_000_000_000: "2.0 TB"}
	for in, want := range cases {
		if got := formatBytes(in); got != want {
			t.Errorf("formatBytes(%d) = %q, want %q", in, got, want)
		}
	}
}

func TestFormatDuration(t *testing.T) {
	cases := map[time.Duration]string{0: "0s", 42 * time.Second: "42s", 90 * time.Second: "1m30s", 2*time.Hour + 5*time.Minute: "2h05m"}
	for in, want := range cases {
		if got := formatDuration(in); got != want {
			t.Errorf("formatDuration(%v) = %q, want %q", in, got, want)
		}
	}
}

// Without a terminal (CI, logs): one line per part, no \r redraws, no colors.
func TestPlainConsoleWritesLinesOnly(t *testing.T) {
	var out bytes.Buffer
	c := newConsole(&out)
	b := c.bar("send", 8, 0)
	b.set(4)
	b.plain(1, 2)
	b.set(8)
	b.plain(2, 2)
	b.finish("Sent")

	s := out.String()
	if strings.ContainsAny(s, "\r\x1b") {
		t.Errorf("plain output has redraws or colors: %q", s)
	}
	for _, want := range []string{"part 1/2 · 4 B / 8 B", "part 2/2 · 8 B / 8 B", "✓ Sent"} {
		if !strings.Contains(s, want) {
			t.Errorf("missing %q in %q", want, s)
		}
	}
}

func TestTerminalBarLine(t *testing.T) {
	c := &console{w: &bytes.Buffer{}, tty: true, fd: -1}
	b := c.bar("send", 200, 50) // 50 bytes resumed
	b.done = 100
	line := b.line()
	for _, want := range []string{"send", " 50%", "100 B / 200 B", "████████████░░░░░░░░░░░░"} {
		if !strings.Contains(line, want) {
			t.Errorf("missing %q in %q", want, line)
		}
	}
}

func TestSummary(t *testing.T) {
	if got := summary(7, 3, true, "bob@x.fr"); got != "expires in 7 day(s) · max 3 download(s) · password protected · emailed to bob@x.fr" {
		t.Errorf("summary = %q", got)
	}
	if got := summary(0, 3, false, ""); got != "max 3 download(s)" {
		t.Errorf("summary = %q", got)
	}
}

func TestBatchBarShowsRankAndTotal(t *testing.T) {
	c := &console{w: &bytes.Buffer{}, tty: true, fd: -1}
	b := c.bar("[2/3] b.bin", 200, 0).inBatch(500, 100, 100, time.Now()) // a.txt (100 B) done, c.pdf (200 B) to come
	b.done = 50
	line := b.line()
	for _, want := range []string{"[2/3] b.bin", " 25%", "50 B / 200 B", "total 150 B / 500 B"} {
		if !strings.Contains(line, want) {
			t.Errorf("missing %q in %q", want, line)
		}
	}
}

func TestBatchBarPlainLinesNameTheFile(t *testing.T) {
	var out bytes.Buffer
	b := newConsole(&out).bar("[2/3] b.bin", 8, 0).inBatch(20, 4, 4, time.Now())
	b.set(8)
	b.plain(1, 1)
	if !strings.Contains(out.String(), "[2/3] b.bin part 1/1 · 8 B / 8 B") {
		t.Errorf("plain = %q", out.String())
	}
}

// Between two files the bar must stay on screen: it is only erased when a message replaces it.
func TestQuietBarStaysUntilAMessageReplacesIt(t *testing.T) {
	var out bytes.Buffer
	c := &console{w: &out, tty: true, fd: -1}
	b := c.bar("[1/2] a.txt", 10, 0).inBatch(20, 0, 0, time.Now())
	b.quiet = true
	b.set(5)
	b.set(10) // throttled: not drawn, but finish shows it
	b.finish("Sent a.txt")
	if s := out.String(); strings.HasSuffix(s, "\r\x1b[K") || !strings.Contains(s, "100%") {
		t.Errorf("the bar was erased after the file: %q", s)
	}
	c.ok("Sent 2 files")
	if s := out.String(); !strings.HasSuffix(s, "100%  10 B / 10 B  · total 10 B / 20 B  0 B/s · … left\r\x1b[K✓ Sent 2 files\n") {
		t.Errorf("the message did not replace the bar: %q", s)
	}
}

func TestFitCutsToVisibleWidth(t *testing.T) {
	cases := []struct {
		in   string
		n    int
		want string
	}{
		{"hello", 10, "hello"},
		{"hello", 3, "hel"},
		{"\x1b[36m██\x1b[0m░░ 50%", 3, "\x1b[36m██\x1b[0m░\x1b[0m"},
		{"ab\x1b[2mcd\x1b[0m", 4, "ab\x1b[2mcd\x1b[0m"},
	}
	for _, c := range cases {
		if got := fit(c.in, c.n); got != c.want {
			t.Errorf("fit(%q, %d) = %q, want %q", c.in, c.n, got, c.want)
		}
	}
}

func TestSpinAnimatesThenLeavesAnInfoLine(t *testing.T) {
	var out bytes.Buffer
	c := &console{w: &out, tty: true, fd: -1}
	stop := c.spin(func() string { return "Resuming the previous upload" })
	time.Sleep(200 * time.Millisecond)
	stop()
	stop() // twice is fine
	got := out.String()
	if strings.Count(got, "Resuming the previous upload") < 3 || !strings.HasSuffix(got, "› Resuming the previous upload\n") {
		t.Errorf("output = %q", got)
	}

	out.Reset()
	plain := &console{w: &out, fd: -1}
	plain.spin(func() string { return "Resuming the previous upload" })()
	if out.String() != "› Resuming the previous upload\n" {
		t.Errorf("plain output = %q", out.String())
	}
}
