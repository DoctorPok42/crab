package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
)

const (
	limitsUsage = "usage: crab limits"
	noLimit     = "no limit"
)

// policyKeys are the instance settings that shape a send or a secret (CrabS3 types/settings.types.ts).
var policyKeys = []string{
	"upload_max_file_size", "upload_max_files_per_folder", "upload_allowed_extensions", "upload_blocked_extensions",
	"upload_expiration_days", "upload_default_expiry_days", "upload_default_max_downloads",
	"security_file_password_min_length", "security_secret_max_views", "maintenance_mode",
}

// policy is the settings as the instance sent them. A key an older instance does not send is absent:
// nothing is checked or shown for it, and the server stays the judge.
type policy map[string]any

func (p policy) num(key string) (int64, bool) {
	n, ok := p[key].(float64)
	return int64(n), ok
}

// extensions reads an extension list like lib/upload-policy.ts: strings only, trimmed, lower case, dotted.
func (p policy) extensions(key string) []string {
	raw, _ := p[key].([]any)
	var out []string
	for _, v := range raw {
		if s, ok := v.(string); ok {
			s = strings.ToLower(strings.TrimSpace(s))
			if !strings.HasPrefix(s, ".") {
				s = "." + s
			}
			out = append(out, s)
		}
	}
	return out
}

func (p policy) days(key string) []int {
	raw, _ := p[key].([]any)
	var out []int
	for _, v := range raw {
		if n, ok := v.(float64); ok {
			out = append(out, int(n))
		}
	}
	return out
}

// extensionOf is the server's rule, on the name it receives: trimmed, from the last dot, lower case.
func extensionOf(name string) string {
	name = strings.TrimSpace(name)
	i := strings.LastIndex(name, ".")
	if i < 0 {
		return ""
	}
	return strings.ToLower(name[i:])
}

// check lists what the instance would refuse in this send, so crab stops before hashing and uploading
// instead of in the middle. It mirrors checkUploadPolicy; admin is asked only during maintenance.
func (p policy) check(items []*item, days int, admin func() bool) []string {
	var bad []string
	if on, _ := p["maintenance_mode"].(bool); on && !admin() {
		bad = append(bad, "the instance is in maintenance: uploads are paused")
	}
	if maxFiles, ok := p.num("upload_max_files_per_folder"); ok && maxFiles > 0 && int64(len(items)) > maxFiles {
		bad = append(bad, fmt.Sprintf("%d files, over the %d allowed in one transfer", len(items), maxFiles))
	}
	if choices := p.days("upload_expiration_days"); days > 0 && len(choices) > 0 && !slices.Contains(choices, days) {
		bad = append(bad, fmt.Sprintf("--expire %dd is not offered here: choose %s", days, joinDays(choices)))
	}
	maxSize, _ := p.num("upload_max_file_size")
	allowed, blocked := p.extensions("upload_allowed_extensions"), p.extensions("upload_blocked_extensions")
	for _, it := range items {
		ext := extensionOf(it.name)
		switch {
		case maxSize > 0 && it.size > maxSize:
			bad = append(bad, fmt.Sprintf("%s: %s, over the %s limit", it.name, formatBytes(it.size), formatBytes(maxSize)))
		case ext != "" && slices.Contains(blocked, ext):
			bad = append(bad, fmt.Sprintf("%s: %s files are not accepted", it.name, ext))
		case len(allowed) > 0 && !slices.Contains(allowed, ext):
			bad = append(bad, fmt.Sprintf("%s: only %s accepted", it.name, strings.Join(allowed, ", ")))
		}
	}
	return bad
}

// refusal turns check's findings into one error, at most 10 lines so a big folder stays readable.
func refusal(bad []string) error {
	const show = 10
	var b strings.Builder
	b.WriteString("the instance would refuse this send (see crab limits):")
	for i, s := range bad {
		if i == show {
			fmt.Fprintf(&b, "\n  … and %d more", len(bad)-show)
			break
		}
		b.WriteString("\n  - " + s)
	}
	return errors.New(b.String())
}

func joinDays(days []int) string {
	s := make([]string, len(days))
	for i, d := range days {
		s[i] = strconv.Itoa(d)
	}
	return strings.Join(s, ", ") + " days"
}

// limits prints the instance settings that matter before a send or a secret.
func limits(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("limits", flag.ContinueOnError)
	fs.SetOutput(stderr)
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if fs.NArg() > 0 {
		return errors.New(limitsUsage)
	}
	base, token, err := loadLogin()
	if err != nil {
		return err
	}
	p, err := newClient(base, token).settings(policyKeys...)
	if err != nil {
		return err
	}
	tw := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintf(tw, "Instance\t%s\n", base)
	for _, r := range p.rows() {
		fmt.Fprintf(tw, "%s\t%s\n", r[0], r[1])
	}
	return tw.Flush()
}

// rows are the lines of crab limits, in a fixed order, for the keys the instance sent.
func (p policy) rows() [][2]string {
	var rows [][2]string
	add := func(key, label string, show func() string) {
		if _, ok := p[key]; ok {
			rows = append(rows, [2]string{label, show()})
		}
	}
	count := func(key, zero, format string) func() string {
		return func() string {
			if n, _ := p.num(key); n > 0 {
				return fmt.Sprintf(format, n)
			}
			return zero
		}
	}
	list := func(values []string, empty string) string {
		if len(values) == 0 {
			return empty
		}
		return strings.Join(values, ", ")
	}
	add("maintenance_mode", "Maintenance", func() string {
		if on, _ := p["maintenance_mode"].(bool); on {
			return "on: uploads are paused (admins excepted)"
		}
		return "off"
	})
	add("upload_max_file_size", "Max file size", func() string {
		if n, _ := p.num("upload_max_file_size"); n > 0 {
			return formatBytes(n)
		}
		return noLimit
	})
	add("upload_max_files_per_folder", "Files per transfer", count("upload_max_files_per_folder", noLimit, "up to %d"))
	add("upload_allowed_extensions", "Allowed types", func() string { return list(p.extensions("upload_allowed_extensions"), "any") })
	add("upload_blocked_extensions", "Blocked types", func() string { return list(p.extensions("upload_blocked_extensions"), "none") })
	add("upload_expiration_days", "Expiry choices (--expire)", func() string {
		if d := p.days("upload_expiration_days"); len(d) > 0 {
			return joinDays(d)
		}
		return "any number of days"
	})
	add("upload_default_expiry_days", "Default expiry", count("upload_default_expiry_days", "never", "%d days"))
	add("upload_default_max_downloads", "Default max downloads", count("upload_default_max_downloads", "unlimited", "%d"))
	add("security_file_password_min_length", "File password", count("security_file_password_min_length", "no minimum", "at least %d characters"))
	add("security_secret_max_views", "Secret views (--views)", count("security_secret_max_views", noLimit, "up to %d"))
	return rows
}
