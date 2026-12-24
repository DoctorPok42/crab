package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"

	"github.com/zalando/go-keyring"
)

const keyringService = "crab"

// The URL is not secret and lives in a file; the token lives in the OS keychain.
type config struct {
	URL string `json:"url"`
}

func configPath() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "crab", "config.json"), nil
}

func saveLogin(url, token string) error {
	if err := keyring.Set(keyringService, url, token); err != nil {
		return errors.New("cannot save the token in the keychain: " + err.Error() + " (in CI, use CRAB_URL and CRAB_TOKEN)")
	}
	path, err := configPath()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	data, _ := json.Marshal(config{URL: url})
	return os.WriteFile(path, data, 0o600)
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
	token, err = keyring.Get(keyringService, c.URL)
	if err != nil {
		return "", "", errors.New("no token in the keychain, run crab login")
	}
	return c.URL, token, nil
}
