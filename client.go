package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// client calls the CrabS3 API described in CrabS3/doc/api-cli.md.
type client struct {
	url   string
	token string
	http  *http.Client
}

func newClient(url, token string) *client {
	// No total timeout: a big part can take long to send. But once sent, the server answers within
	// 300 s (the part route's maxDuration), so waiting longer for the reply means the connection is dead.
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.ResponseHeaderTimeout = responseTimeout
	return &client{url: url, token: token, http: &http.Client{Transport: t}}
}

var responseTimeout = 6 * time.Minute

// do sends a request with the access token and decodes a JSON answer into out (if not nil).
func (c *client) do(req *http.Request, out any) error {
	req.Header.Set("Authorization", "Bearer "+c.token)
	res, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return err
	}
	if res.StatusCode >= 300 {
		return apiError(res.StatusCode, body)
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("unexpected answer from %s (HTTP %d): is this a CrabS3 instance?", c.url, res.StatusCode)
	}
	return nil
}

// statusError is an error answer from the instance; callers check status to decide what to do.
type statusError struct {
	status int
	msg    string
}

func (e *statusError) Error() string {
	switch e.status {
	case http.StatusUnauthorized:
		return fmt.Sprintf("token rejected (%s), run crab login", e.msg)
	case http.StatusForbidden:
		return fmt.Sprintf("forbidden (%s): does the token have the write scope?", e.msg)
	}
	return fmt.Sprintf("HTTP %d: %s", e.status, e.msg)
}

func apiError(status int, body []byte) error {
	var e struct {
		Error string `json:"error"`
	}
	msg := strings.TrimSpace(string(body))
	if json.Unmarshal(body, &e) == nil && e.Error != "" {
		msg = e.Error
	}
	if len(msg) > 200 {
		msg = msg[:200] + "…"
	}
	return &statusError{status: status, msg: msg}
}

func (c *client) postJSON(path string, body, out any) error {
	data, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, _ := http.NewRequest(http.MethodPost, c.url+path, bytes.NewReader(data))
	req.Header.Set(headerContentType, "application/json")
	return c.do(req, out)
}

// settings reads instance settings in one request; a key the instance does not know is absent.
func (c *client) settings(keys ...string) (policy, error) {
	req, _ := http.NewRequest(http.MethodGet, c.url+"/api/settings?keys="+strings.Join(keys, ","), nil)
	var res struct {
		Settings policy `json:"settings"`
	}
	err := c.do(req, &res)
	return res.Settings, err
}

// setting reads a numeric instance setting; ok is false when the instance does not say, or says 0.
func (c *client) setting(key string) (int, bool) {
	p, err := c.settings(key)
	n, ok := p.num(key)
	return int(n), err == nil && ok && n > 0
}

type me struct {
	ID      int    `json:"id"`
	Email   string `json:"email"`
	IsAdmin bool   `json:"isAdmin"`
}

func (c *client) me() (me, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.url+"/api/auth/me", nil)
	if err != nil {
		return me{}, err
	}
	var m me
	err = c.do(req, &m)
	return m, err
}
