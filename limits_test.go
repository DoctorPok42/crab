package main

import (
	"bytes"
	"fmt"
	"io"
	"strings"
	"testing"
)

func TestSendRefusesUpFrontWhatTheInstanceWouldRefuse(t *testing.T) {
	setup(t)
	f, _ := newFake(t, 100)
	f.policy = map[string]any{
		"upload_max_file_size":        5,
		"upload_max_files_per_folder": 2,
		"upload_blocked_extensions":   []any{"EXE "},
		"upload_expiration_days":      []any{1, 7, 14},
	}
	_, err := sendCmd(writeFile(t, "big.txt", "0123456789"), writeFile(t, "tool.exe", "x"), writeFile(t, "ok.txt", "x"), "--expire", "9d")
	if err == nil {
		t.Fatal("sent despite the instance settings")
	}
	for _, want := range []string{"3 files, over the 2", "--expire 9d is not offered here: choose 1, 7, 14 days", "big.txt: 10 B, over the 5 B limit", "tool.exe: .exe files are not accepted"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error lacks %q:\n%v", want, err)
		}
	}
	if strings.Contains(err.Error(), "ok.txt") {
		t.Errorf("a fine file is blamed:\n%v", err)
	}
	if f.count("multipart/start") != 0 || f.count("dedupe-check") != 0 {
		t.Errorf("uploaded before checking: %v", f.calls)
	}
}

func TestSendAllowedTypesFollowTheServerRule(t *testing.T) {
	setup(t)
	f, _ := newFake(t, 100)
	f.policy = map[string]any{"upload_allowed_extensions": []any{"PDF"}}
	for _, name := range []string{"Contract.PDF", "signed.pdf "} { // the server trims the name first
		if _, err := sendCmd(writeFile(t, name, "x")); err != nil {
			t.Fatalf("%q: an allowed type is refused: %v", name, err)
		}
	}
	_, err := sendCmd(writeFile(t, "README", "x"))
	if err == nil || !strings.Contains(err.Error(), "README: only .pdf accepted") {
		t.Errorf("a file without extension passed an allow list: %v", err)
	}
}

func TestSendDuringMaintenanceOnlyForAdmins(t *testing.T) {
	setup(t)
	f, _ := newFake(t, 100)
	f.policy = map[string]any{"maintenance_mode": true}
	if _, err := sendCmd(writeFile(t, "a.txt", "x")); err == nil || !strings.Contains(err.Error(), "maintenance") {
		t.Errorf("a user sent during maintenance: %v", err)
	}
	f.admin = true
	if _, err := sendCmd(writeFile(t, "a.txt", "x")); err != nil {
		t.Errorf("an admin is refused during maintenance: %v", err)
	}
}

func TestSendGoesOnWhenSettingsCannotBeRead(t *testing.T) {
	setup(t)
	f, _ := newFake(t, 100)
	f.failRoute = "settings"
	if _, err := sendCmd(writeFile(t, "a.txt", "x")); err != nil {
		t.Errorf("an unreadable settings route blocked the send: %v", err)
	}
}

func TestRefusalStaysShort(t *testing.T) {
	var bad []string
	for i := range 12 {
		bad = append(bad, fmt.Sprintf("f%d.exe: .exe files are not accepted", i))
	}
	msg := refusal(bad).Error()
	if strings.Count(msg, "\n  - ") != 10 || !strings.HasSuffix(msg, "… and 2 more") {
		t.Errorf("refusal =\n%s", msg)
	}
}

func TestLimitsShowsWhatTheInstanceSays(t *testing.T) {
	setup(t)
	f, srv := newFake(t, 100)
	f.minPassword = 8
	f.policy = map[string]any{
		"maintenance_mode":             false,
		"upload_max_file_size":         2_000_000_000,
		"upload_max_files_per_folder":  0,
		"upload_allowed_extensions":    []any{},
		"upload_blocked_extensions":    []any{"exe", ".bat"},
		"upload_expiration_days":       []any{1, 7, 14, 21, 30},
		"upload_default_expiry_days":   7,
		"upload_default_max_downloads": 0,
	}
	var out bytes.Buffer
	if err := run([]string{"limits"}, strings.NewReader(""), &out, io.Discard); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	for _, want := range []string{
		"Instance", srv.URL, "Maintenance  ", "off", "2.0 GB", "Files per transfer", "no limit", "Allowed types", "any",
		".exe, .bat", "1, 7, 14, 21, 30 days", "Default expiry", "7 days", "unlimited", "at least 8 characters",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("limits lacks %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "Secret views") {
		t.Errorf("a setting the instance did not send is shown:\n%s", got)
	}
}

func TestLimitsReportsAnUnreachableInstance(t *testing.T) {
	setup(t)
	f, _ := newFake(t, 100)
	f.failRoute = "settings"
	if err := run([]string{"limits"}, strings.NewReader(""), io.Discard, io.Discard); err == nil {
		t.Error("limits hid a failing instance")
	}
	if err := run([]string{"limits", "extra"}, strings.NewReader(""), io.Discard, io.Discard); err == nil {
		t.Error("limits accepted an argument")
	}
}
