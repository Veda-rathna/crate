package slskd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

type Client struct {
	baseURL    string
	apiKey     string
	httpClient *http.Client

	// slskd allows only one search operation at a time (429 "Only one
	// concurrent operation is permitted") and Soulseek servers disconnect
	// clients that flood searches. searchMu serializes search starts across
	// all download jobs and manual searches, and searchGap spaces them out.
	searchMu       sync.Mutex
	lastSearchAt   time.Time
	searchGap      time.Duration
	searchBackoffs []time.Duration
}

// APIError is a non-2xx response from slskd.
type APIError struct {
	Method string
	Path   string
	Status int
	Body   string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("slskd %s %s: %d %s", e.Method, e.Path, e.Status, e.Body)
}

// IsTransient reports whether err is a temporary slskd condition rather than
// a problem with the track: slskd not connected/logged in to the Soulseek
// server (409), busy with another operation (429), a server error, or slskd
// being unreachable. Callers should retry soon without burning an attempt.
func IsTransient(err error) bool {
	if err == nil {
		return false
	}
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		switch {
		case apiErr.Status == http.StatusConflict,
			apiErr.Status == http.StatusTooManyRequests,
			apiErr.Status == http.StatusServiceUnavailable,
			apiErr.Status >= 500:
			return true
		}
		return false
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "connection refused") || strings.Contains(msg, "connection reset") ||
		strings.Contains(msg, "eof") || strings.Contains(msg, "no such host")
}

// SetSearchPacing overrides search spacing and busy-retry backoffs (tests).
func (c *Client) SetSearchPacing(gap time.Duration, backoffs ...time.Duration) {
	c.searchMu.Lock()
	defer c.searchMu.Unlock()
	c.searchGap = gap
	c.searchBackoffs = backoffs
}

// IsBusy reports slskd's "Only one concurrent operation is permitted" (429):
// slskd itself is fine, it just rejected an overlapping request.
func IsBusy(err error) bool { return isBusy(err) }

func isBusy(err error) bool {
	var apiErr *APIError
	return errors.As(err, &apiErr) && apiErr.Status == http.StatusTooManyRequests
}

func NewClient(baseURL, apiKey string) *Client {
	return &Client{
		baseURL: baseURL,
		apiKey:  apiKey,
		httpClient: &http.Client{
			Timeout: 30 * time.Second,
		},
		searchGap:      1500 * time.Millisecond,
		searchBackoffs: []time.Duration{2 * time.Second, 5 * time.Second},
	}
}

// Search

type SearchRequest struct {
	SearchText string `json:"searchText"`
	FileLimit  int    `json:"fileLimit"`
}

type SearchResponse struct {
	ID         string         `json:"id"`
	SearchText string         `json:"searchText"`
	State      string         `json:"state"`
	IsComplete bool           `json:"isComplete"`
	FileCount  int            `json:"fileCount"`
	Responses  []SearchResult `json:"responses"`
}

type SearchResult struct {
	Username          string       `json:"username"`
	UploadSpeed       int64        `json:"uploadSpeed"`
	HasFreeUploadSlot bool         `json:"hasFreeUploadSlot"`
	QueueLength       int          `json:"queueLength"`
	Files             []SearchFile `json:"files"`
}

type SearchFile struct {
	Filename   string `json:"filename"`
	Size       int64  `json:"size"`
	BitRate    int    `json:"bitRate"`
	BitDepth   int    `json:"bitDepth"`
	SampleRate int    `json:"sampleRate"`
	Length     int    `json:"length"`
	IsLocked   bool   `json:"isLocked"`
}

// StartSearch starts a search. Calls are serialized and spaced out, and a
// "busy" (429) answer is retried briefly before giving up.
func (c *Client) StartSearch(ctx context.Context, query string) (*SearchResponse, error) {
	body, _ := json.Marshal(SearchRequest{SearchText: query, FileLimit: 100})

	c.searchMu.Lock()
	defer c.searchMu.Unlock()

	for attempt := 0; ; attempt++ {
		if wait := c.searchGap - time.Since(c.lastSearchAt); wait > 0 {
			if err := sleepCtx(ctx, wait); err != nil {
				return nil, err
			}
		}
		var resp SearchResponse
		err := c.do(ctx, "POST", "/api/v0/searches", body, &resp)
		c.lastSearchAt = time.Now()
		if err == nil {
			return &resp, nil
		}
		if !isBusy(err) || attempt >= len(c.searchBackoffs) {
			return nil, err
		}
		if err := sleepCtx(ctx, c.searchBackoffs[attempt]); err != nil {
			return nil, err
		}
	}
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func (c *Client) GetSearch(ctx context.Context, id string) (*SearchResponse, error) {
	var resp SearchResponse
	if err := c.do(ctx, "GET", "/api/v0/searches/"+id+"?includeResponses=true", nil, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

func (c *Client) DeleteSearch(ctx context.Context, id string) error {
	return c.do(ctx, "DELETE", "/api/v0/searches/"+id, nil, nil)
}

// Downloads

type DownloadRequest struct {
	Filename string `json:"filename"`
	Size     int64  `json:"size"`
}

type EnqueueResponse struct {
	Enqueued []Transfer `json:"enqueued"`
	Failed   []any      `json:"failed"`
}

type Transfer struct {
	ID               string  `json:"id"`
	Username         string  `json:"username"`
	Filename         string  `json:"filename"`
	Size             int64   `json:"size"`
	State            string  `json:"state"`
	BytesTransferred int64   `json:"bytesTransferred"`
	PercentComplete  float64 `json:"percentComplete"`
	AverageSpeed     float64 `json:"averageSpeed"`
}

type UserDownloads struct {
	Username    string              `json:"username"`
	Directories []DownloadDirectory `json:"directories"`
}

type DownloadDirectory struct {
	Directory string     `json:"directory"`
	Files     []Transfer `json:"files"`
}

func (c *Client) StartDownload(ctx context.Context, username, filename string, size int64) (*Transfer, error) {
	body, _ := json.Marshal([]DownloadRequest{{Filename: filename, Size: size}})
	var resp EnqueueResponse
	if err := c.do(ctx, "POST", "/api/v0/transfers/downloads/"+username, body, &resp); err != nil {
		return nil, err
	}
	if len(resp.Enqueued) == 0 {
		return nil, fmt.Errorf("slskd did not enqueue download")
	}
	t := resp.Enqueued[0]
	return &t, nil
}

func (c *Client) GetAllDownloads(ctx context.Context) ([]UserDownloads, error) {
	var dirs []UserDownloads
	if err := c.do(ctx, "GET", "/api/v0/transfers/downloads", nil, &dirs); err != nil {
		return nil, err
	}
	return dirs, nil
}

func (c *Client) CancelDownload(ctx context.Context, username, id string) error {
	return c.do(ctx, "DELETE", "/api/v0/transfers/downloads/"+username+"/"+id+"?remove=true", nil, nil)
}

func (c *Client) GetDownload(ctx context.Context, username, id string) (*Transfer, error) {
	var dirs []UserDownloads
	if err := c.do(ctx, "GET", "/api/v0/transfers/downloads", nil, &dirs); err != nil {
		return nil, err
	}
	for _, ud := range dirs {
		if ud.Username != username {
			continue
		}
		for _, dir := range ud.Directories {
			for _, f := range dir.Files {
				if f.ID == id {
					return &f, nil
				}
			}
		}
	}
	return nil, fmt.Errorf("transfer %s not found", id)
}

// ServerState is slskd's connection to the Soulseek server.
type ServerState struct {
	State     string `json:"state"`
	Connected bool   `json:"isConnected"`
	LoggedIn  bool   `json:"isLoggedIn"`
}

// Ready reports whether slskd is connected and logged in, i.e. searches work.
func (s *ServerState) Ready() bool {
	if s == nil {
		return false
	}
	return (s.Connected && s.LoggedIn) || strings.Contains(s.State, "LoggedIn")
}

// GetServerState reads slskd's Soulseek connection state.
func (c *Client) GetServerState(ctx context.Context) (*ServerState, error) {
	var st ServerState
	if err := c.do(ctx, "GET", "/api/v0/server", nil, &st); err != nil {
		return nil, err
	}
	return &st, nil
}

// HTTP helpers

func (c *Client) do(ctx context.Context, method, path string, body []byte, out any) error {
	var bodyReader io.Reader
	if body != nil {
		bodyReader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, bodyReader)
	if err != nil {
		return err
	}
	req.Header.Set("X-API-Key", c.apiKey)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		b, _ := io.ReadAll(resp.Body)
		return &APIError{Method: method, Path: path, Status: resp.StatusCode, Body: strings.TrimSpace(string(b))}
	}
	if out != nil && resp.StatusCode != http.StatusNoContent {
		return json.NewDecoder(resp.Body).Decode(out)
	}
	return nil
}
