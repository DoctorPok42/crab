package main

import (
	"bytes"
	"encoding/json"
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

func TestSharedBarCountsFilesAndKeepsSkippedBytesOutOfTheSpeed(t *testing.T) {
	c := &console{w: &bytes.Buffer{}, tty: true, fd: -1}
	b := c.bar("send", 300, 0)
	b.setFiles(0, 3)
	b.skipBytes(100) // a file the instance already had
	b.add(30)
	b.add(20) // parts of two files, reported from their own goroutines
	b.setFiles(1, 3)
	line := b.line()
	for _, want := range []string{"send 1/3 files", " 50%", "150 B / 300 B"} {
		if !strings.Contains(line, want) {
			t.Errorf("missing %q in %q", want, line)
		}
	}
	if b.done-b.base != 50 {
		t.Errorf("the speed counts %d bytes, want the 50 sent by this run", b.done-b.base)
	}
}

func TestPlainfPrintsOnlyWithoutATerminal(t *testing.T) {
	var out bytes.Buffer
	(&console{w: &out, fd: -1}).plainf("  %s part %d/%d", "a.bin", 1, 2)
	(&console{w: &out, tty: true, fd: -1}).plainf("never shown")
	if out.String() != "  a.bin part 1/2\n" {
		t.Errorf("output = %q", out.String())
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

func TestBarPastItsTotalStaysAt100Percent(t *testing.T) {
	c := &console{w: &bytes.Buffer{}, tty: true, fd: -1}
	b := c.bar("hash", 10, 0)
	b.set(25) // the file grew while it was read
	if line := b.line(); !strings.Contains(line, "100%") {
		t.Errorf("line = %q", line)
	}
}

// --progress=json: the bars become JSON lines, with no redraw and no plain part lines.
func TestJSONProgressWritesOneEventPerUpdate(t *testing.T) {
	var out bytes.Buffer
	c := &console{w: &out, json: true, fd: -1}
	b := c.bar("send", 300, 0)
	b.setFiles(1, 3)
	b.set(150)
	b.plain(1, 2)
	want := `{"done":150,"files":1,"filesTotal":3,"phase":"send","total":300}` + "\n"
	if out.String() != want {
		t.Errorf("got %q, want %q", out.String(), want)
	}
	out.Reset()
	one := c.bar("hash", 8, 0)
	one.set(4)
	if want := `{"done":4,"phase":"hash","total":8}` + "\n"; out.String() != want {
		t.Errorf("single file: got %q, want %q", out.String(), want)
	}
}

func TestJSONProgressGivesSpeedAndTimeLeft(t *testing.T) {
	var out bytes.Buffer
	c := &console{w: &out, json: true, fd: -1}
	b := c.bar("send", 300, 0)
	b.start = time.Now().Add(-10 * time.Second) // 150 B in 10 s: 15 B/s, 10 s to go
	b.set(150)
	var e struct{ Rate, Eta int }
	if err := json.Unmarshal(out.Bytes(), &e); err != nil {
		t.Fatal(err)
	}
	// the clock moves a little between start and set: 15 B/s and 10 s, give or take one
	if e.Rate < 14 || e.Rate > 15 || e.Eta < 10 || e.Eta > 11 {
		t.Errorf("rate %d, eta %d, want about 15 B/s and 10 s: %s", e.Rate, e.Eta, out.String())
	}
}
