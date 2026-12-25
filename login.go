package main

import (
	"bufio"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/signal"
	"strings"

	"golang.org/x/term"
)

// login asks for the instance URL and an access token, checks them against the instance, then saves them.
func login(args []string, stdin io.Reader, stdout io.Writer) error {
	fs := flag.NewFlagSet("login", flag.ContinueOnError)
	fs.SetOutput(stdout)
	rawURL := fs.String("url", "", "instance URL, e.g. https://crabs3.example.com")
	insecure := fs.Bool("insecure-storage", false, "save the token in plain text in the config file, not the keychain")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}

	in := bufio.NewReader(stdin)
	if *rawURL == "" {
		fmt.Fprint(stdout, "Instance URL: ")
		line, err := in.ReadString('\n')
		if err != nil && line == "" {
			return errors.New("no URL given")
		}
		*rawURL = line
	}
	base, err := normalizeURL(*rawURL)
	if err != nil {
		return err
	}

	fmt.Fprintf(stdout, "Access token (create one with the write scope in %s/me): ", base)
	token, err := readSecret(stdin, in)
	fmt.Fprintln(stdout)
	if err != nil {
		return err
	}
	if token == "" {
		return errors.New("no token given")
	}

	who, err := newClient(base, token).me()
	if err != nil {
		return err
	}
	plainPath, why, err := saveLogin(base, token, *insecure)
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "Logged in to %s as %s\n", base, who.Email)
	if plainPath != "" {
		fmt.Fprintf(stdout, "! The token is stored in plain text in %s (readable only by you; %s).\n", plainPath, why)
	}
	return nil
}

// readSecret reads a line without echo on a terminal, or plainly from a pipe (echo $TOKEN | crab login).
func readSecret(stdin io.Reader, buffered *bufio.Reader) (string, error) {
	if f, ok := stdin.(*os.File); ok && term.IsTerminal(int(f.Fd())) {
		fd := int(f.Fd())
		// ReadPassword turns echo off but leaves Ctrl-C on: put the terminal back before exiting.
		if state, err := term.GetState(fd); err == nil {
			sig := make(chan os.Signal, 1)
			signal.Notify(sig, os.Interrupt)
			defer func() { signal.Stop(sig); close(sig) }()
			go func() {
				if _, ok := <-sig; ok {
					term.Restore(fd, state)
					fmt.Fprintln(os.Stderr)
					os.Exit(130)
				}
			}()
		}
		b, err := term.ReadPassword(fd)
		return strings.TrimSpace(string(b)), err
	}
	line, err := buffered.ReadString('\n')
	if err != nil && line == "" {
		return "", errors.New("no token given")
	}
	return strings.TrimSpace(line), nil
}

// normalizeURL keeps scheme and host, and refuses plain HTTP outside localhost: the token would travel in clear.
func normalizeURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "", fmt.Errorf("invalid URL %q", raw)
	}
	switch u.Scheme {
	case "https":
	case "http":
		if host := u.Hostname(); host != "localhost" && !isLoopback(host) {
			return "", fmt.Errorf("refusing plain HTTP for %s: the token would be sent in clear, use https", host)
		}
	default:
		return "", fmt.Errorf("invalid URL scheme %q", u.Scheme)
	}
	return u.Scheme + "://" + u.Host + strings.TrimRight(u.Path, "/"), nil
}

func isLoopback(host string) bool {
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
