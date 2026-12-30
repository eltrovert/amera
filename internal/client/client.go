// Package client talks to an amera server and keeps writes on disk while it cannot be reached.
package client

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	TurnsPath    = "/v1/turns"
	MemoriesPath = "/v1/memories"
	// QueueMax bounds the offline queue; beyond it the oldest writes are dropped.
	QueueMax = 1000
)

var errBusy = errors.New("another process is sending the queue")

type Client struct {
	url    string
	queue  string
	config error
	http   *http.Client
}

// authTransport adds the token to requests for the configured server and to nothing else.
type authTransport struct {
	scheme, host, token string
}

func (a authTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Scheme == a.scheme && r.URL.Host == a.host {
		r = r.Clone(r.Context())
		r.Header.Set("Authorization", "Bearer "+a.token)
	}
	return http.DefaultTransport.RoundTrip(r)
}

// New reads AMERA_URL and AMERA_TOKEN from the environment, then ~/.config/amera/env. A client
// that is not configured still queues writes, so it is returned together with the error.
func New() (*Client, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	file := map[string]string{}
	data, _ := os.ReadFile(filepath.Join(home, ".config", "amera", "env"))
	for line := range strings.Lines(string(data)) {
		key, value, ok := strings.Cut(strings.TrimPrefix(strings.TrimSpace(line), "export "), "=")
		if ok && !strings.HasPrefix(key, "#") {
			file[strings.TrimSpace(key)] = strings.Trim(strings.TrimSpace(value), `"'`)
		}
	}
	setting := func(key string) string {
		if v := os.Getenv(key); v != "" {
			return v
		}
		return file[key]
	}

	c := &Client{queue: filepath.Join(home, ".local", "state", "amera", "queue")}
	base := strings.TrimRight(setting("AMERA_URL"), "/")
	token := setting("AMERA_TOKEN")
	// An environment variable of either kind beats the config file.
	tokenFile := os.Getenv("AMERA_TOKEN_FILE")
	if tokenFile == "" && os.Getenv("AMERA_TOKEN") == "" {
		tokenFile = file["AMERA_TOKEN_FILE"]
	}
	if tokenFile != "" && os.Getenv("AMERA_TOKEN") == "" {
		if rest, ok := strings.CutPrefix(tokenFile, "~/"); ok {
			tokenFile = filepath.Join(home, rest)
		}
		data, err := os.ReadFile(tokenFile)
		if err != nil {
			c.config = fmt.Errorf("AMERA_TOKEN_FILE: %w", err)
		}
		token = strings.TrimSpace(string(data))
	}
	u, err := url.Parse(base)
	switch {
	case err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https"):
		c.config = errors.New("AMERA_URL must be an http or https URL")
	case token == "" && c.config == nil:
		c.config = errors.New("AMERA_TOKEN or AMERA_TOKEN_FILE is not set")
	}
	if c.config != nil {
		return c, c.config
	}
	c.url = base
	c.http = &http.Client{
		Transport:     authTransport{u.Scheme, u.Host, token},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	return c, nil
}

func (c *Client) do(ctx context.Context, method, path string, body []byte) (int, []byte, error) {
	if c.config != nil {
		return 0, nil, c.config
	}
	req, err := http.NewRequestWithContext(ctx, method, c.url+path, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := c.http.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, 16<<20))
	return res.StatusCode, data, err
}

func statusError(status int, body []byte) error {
	var v struct{ Error string }
	_ = json.Unmarshal(body, &v)
	return fmt.Errorf("server answered %d %s", status, v.Error)
}

// Get reads from the server.
func (c *Client) Get(ctx context.Context, path string) ([]byte, error) {
	status, data, err := c.do(ctx, http.MethodGet, path, nil)
	if err == nil && status != http.StatusOK {
		err = statusError(status, data)
	}
	return data, err
}

type rejected struct{ error }

// post delivers one write. A rejected error means sending it again cannot help.
func (c *Client) post(ctx context.Context, path string, body []byte) ([]byte, error) {
	status, data, err := c.do(ctx, http.MethodPost, path, body)
	if err != nil {
		return nil, err
	}
	switch {
	case status >= 200 && status < 300:
		// A captive portal also answers 200; only a reply from amera may delete the queued file.
		var v struct {
			ID     int64
			Queued bool
		}
		if json.Unmarshal(data, &v) != nil || (v.ID == 0 && !v.Queued) {
			return nil, errors.New("the reply did not come from amera")
		}
		return data, nil
	case status >= 400 && status < 500 && status != 401 && status != 408 && status != 429:
		return nil, rejected{statusError(status, data)}
	}
	return nil, statusError(status, data)
}

type queued struct {
	Path string          `json:"path"`
	Body json.RawMessage `json:"body"`
}

// Send posts a write. When the server cannot take it now it is saved, reply is nil and the
// reason is returned as deferred. err means the write is neither delivered nor saved.
func (c *Client) Send(ctx context.Context, path string, body []byte) (reply []byte, deferred, err error) {
	// Older writes go first, so a session's turns arrive in order.
	if len(c.pending()) > 0 {
		if _, _, err := c.Flush(ctx); err != nil && !errors.Is(err, errBusy) {
			return nil, err, c.save(path, body)
		}
	}
	reply, err = c.post(ctx, path, body)
	var no rejected
	if err == nil || errors.As(err, &no) {
		return reply, nil, err
	}
	return nil, err, c.save(path, body)
}

func (c *Client) save(path string, body []byte) error {
	if err := os.MkdirAll(c.queue, 0o700); err != nil {
		return err
	}
	// A queue that is never sent must not grow without end: drop the oldest first.
	if names := c.pending(); len(names) >= QueueMax {
		for _, name := range names[:len(names)-QueueMax+1] {
			_ = os.Remove(filepath.Join(c.queue, name))
		}
	}
	data, err := json.Marshal(queued{path, body})
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(c.queue, ".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	// The name sorts by time of saving.
	name := fmt.Sprintf("%020d-%s.json", time.Now().UnixNano(), rand.Text())
	return os.Rename(f.Name(), filepath.Join(c.queue, name))
}

func (c *Client) pending() []string {
	entries, _ := os.ReadDir(c.queue)
	var names []string
	for _, e := range entries {
		if name := e.Name(); !e.IsDir() && !strings.HasPrefix(name, ".") && strings.HasSuffix(name, ".json") {
			names = append(names, name)
		}
	}
	return names
}

// Flush sends the queue oldest first and stops at the first write the server cannot take now.
func (c *Client) Flush(ctx context.Context) (sent, refused int, err error) {
	if len(c.pending()) == 0 {
		return 0, 0, nil
	}
	lock, err := os.OpenFile(filepath.Join(c.queue, ".lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return 0, 0, err
	}
	defer lock.Close()
	if err := tryLock(lock); err != nil {
		return 0, 0, errBusy
	}
	// Listed again under the lock: the previous holder may have sent some.
	for _, name := range c.pending() {
		file := filepath.Join(c.queue, name)
		data, err := os.ReadFile(file)
		if err != nil {
			return sent, refused, err
		}
		var q queued
		if json.Unmarshal(data, &q) == nil && (q.Path == TurnsPath || q.Path == MemoriesPath) {
			_, err = c.post(ctx, q.Path, q.Body)
		} else {
			err = rejected{errors.New("unreadable queue file")}
		}
		var no rejected
		switch {
		case err == nil:
			if err := os.Remove(file); err != nil {
				return sent, refused, err
			}
			sent++
		case errors.As(err, &no):
			dir := filepath.Join(c.queue, "rejected")
			if err := os.MkdirAll(dir, 0o700); err != nil {
				return sent, refused, err
			}
			if err := os.Rename(file, filepath.Join(dir, name)); err != nil {
				return sent, refused, err
			}
			refused++
		default:
			return sent, refused, err
		}
	}
	return sent, refused, nil
}
