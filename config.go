package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"

	"github.com/zalando/go-keyring"
)

const keyringService = "crab"

// The URL is not secret and lives in a file; the token lives in the OS keychain. Where there is none
// (a server, a container, an SSH session on Linux), the token goes in the file too, like gh does.
type config struct {
	URL   string `json:"url"`
	Token string `json:"token,omitempty"` // only when the keychain cannot hold it
}

func configPath() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "crab", "config.json"), nil
}

// saveLogin keeps the token in the keychain, or in the config file (readable only by its owner) when
// insecure is set or there is no keychain. It returns the file path and why when the token went there.
func saveLogin(url, token string, insecure bool) (plainPath, why string, err error) {
	c := config{URL: url}
	switch {
	case insecure:
		c.Token, why = token, "--insecure-storage"
	default:
		if kerr := keyring.Set(keyringService, url, token); kerr != nil {
			c.Token, why = token, "no keychain: "+kerr.Error()
		}
	}
	path, err := configPath()
	if err != nil {
		return "", "", err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", "", err
	}
	// WriteFile sets the mode only on a new file: tighten one restored or copied as 644 before the token
	// goes in, so it is never readable by others, even for an instant.
	if err := os.Chmod(path, 0o600); err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", "", err
	}
	data, _ := json.Marshal(c)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return "", "", err
	}
	if c.Token == "" {
		return "", "", nil
	}
	return path, why, nil
}

// loadLogin returns the instance URL and token: CRAB_URL/CRAB_TOKEN first, then the saved login.
func loadLogin() (url, token string, err error) {
	switch u, t := os.Getenv("CRAB_URL"), os.Getenv("CRAB_TOKEN"); {
	case u != "" && t != "":
		u, err := normalizeURL(u)
		return u, t, err
	case u != "" || t != "":
		return "", "", errors.New("set both CRAB_URL and CRAB_TOKEN, or neither")
	}
	path, err := configPath()
	if err != nil {
		return "", "", err
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", "", errors.New("not logged in, run crab login")
	}
	if err != nil {
		return "", "", err
	}
	var c config
	if err := json.Unmarshal(data, &c); err != nil || c.URL == "" {
		return "", "", errors.New("broken config at " + path + ", run crab login again")
	}
	if c.Token != "" {
		return c.URL, c.Token, nil
	}
	token, err = keyring.Get(keyringService, c.URL)
	if err != nil {
		return "", "", errors.New("no token in the keychain, run crab login")
	}
	return c.URL, token, nil
}
