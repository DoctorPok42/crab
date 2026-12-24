package main

import (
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
	// No global timeout: part uploads can be long. Each request carries the context it needs.
	return &client{url: url, token: token, http: &http.Client{}}
}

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

func apiError(status int, body []byte) error {
	var e struct {
		Error string `json:"error"`
	}
	msg := strings.TrimSpace(string(body))
	if json.Unmarshal(body, &e) == nil && e.Error != "" {
		msg = e.Error
	}
	switch status {
	case http.StatusUnauthorized:
		return fmt.Errorf("token rejected (%s), run crab login", msg)
	case http.StatusForbidden:
		return fmt.Errorf("forbidden (%s): does the token have the write scope?", msg)
	}
	if len(msg) > 200 {
		msg = msg[:200] + "…"
	}
	return fmt.Errorf("HTTP %d: %s", status, msg)
}

type me struct {
	ID    int    `json:"id"`
	Email string `json:"email"`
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
