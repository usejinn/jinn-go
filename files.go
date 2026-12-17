package jinn

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
)

// RemoteFileEntry is one entry returned by the direct files relay (GET /files/list).
type RemoteFileEntry struct {
	Name   string `json:"name"`
	Type   string `json:"type"` // file, directory, symlink
	Size   int64  `json:"size,omitempty"`
	Target string `json:"target,omitempty"`
}

// RemoteFileList is one page of a directory listing from the direct files relay.
type RemoteFileList struct {
	Entries    []RemoteFileEntry `json:"entries"`
	NextCursor string            `json:"next_cursor,omitempty"`
}

// FilesClient talks directly to Jinn's SFTP-backed files relay (ssh.usejinn.com/files)
// over a persistent session. It is safe for concurrent use and transparently
// reconnects once if the relay session expires (HTTP 401). Call Close when done
// to release the VM's activity lease immediately.
type FilesClient struct {
	open     func(context.Context) (FilesTicket, error)
	ctrlHTTP *http.Client
	dataHTTP *http.Client

	mu       sync.Mutex
	relayURL string
	token    string
}

// RunFiles opens a direct SFTP-backed files session for an active run.
func (c *Client) RunFiles(ctx context.Context, run string, req FilesRequest) (*FilesClient, error) {
	return c.connectFiles(ctx, func(ctx context.Context) (FilesTicket, error) {
		return c.OpenFilesWith(ctx, run, req)
	})
}

// MachineFiles opens a direct SFTP-backed files session for a running machine.
func (c *Client) MachineFiles(ctx context.Context, machine string, req FilesRequest) (*FilesClient, error) {
	return c.connectFiles(ctx, func(ctx context.Context) (FilesTicket, error) {
		return c.OpenMachineFilesWith(ctx, machine, req)
	})
}

func (c *Client) connectFiles(ctx context.Context, open func(context.Context) (FilesTicket, error)) (*FilesClient, error) {
	ctrl := c.HTTP
	if ctrl == nil {
		ctrl = http.DefaultClient
	}
	fc := &FilesClient{
		open:     open,
		ctrlHTTP: ctrl,
		dataHTTP: &http.Client{}, // no client timeout: transfers may be large; ctx bounds them
	}
	if _, _, err := fc.ensureSession(ctx, ""); err != nil {
		return nil, err
	}
	return fc, nil
}

func (f *FilesClient) ensureSession(ctx context.Context, staleToken string) (string, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.token != "" && f.token != staleToken {
		return f.relayURL, f.token, nil
	}
	tkt, err := f.open(ctx)
	if err != nil {
		return "", "", err
	}
	base := strings.TrimRight(tkt.RelayURL, "/")
	body, _ := json.Marshal(map[string]string{"ticket": tkt.Ticket})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/sessions", bytes.NewReader(body))
	if err != nil {
		return "", "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "jinn-go")
	resp, err := f.ctrlHTTP.Do(req)
	if err != nil {
		return "", "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return "", "", filesRelayError(resp)
	}
	var out struct {
		Token string `json:"token"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return "", "", err
	}
	if out.Token == "" {
		return "", "", fmt.Errorf("jinn: files relay returned no session token")
	}
	f.relayURL = base
	f.token = out.Token
	return f.relayURL, f.token, nil
}

// Close ends the relay session and releases the VM's activity lease.
func (f *FilesClient) Close(ctx context.Context) error {
	f.mu.Lock()
	base, token := f.relayURL, f.token
	f.relayURL, f.token = "", ""
	f.mu.Unlock()
	if base == "" || token == "" {
		return nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, base+"/sessions", nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("User-Agent", "jinn-go")
	resp, err := f.ctrlHTTP.Do(req)
	if err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	return nil
}

// List returns one page of entries in absPath.
func (f *FilesClient) List(ctx context.Context, absPath, cursor string, limit int) (RemoteFileList, error) {
	q := url.Values{"path": {absPath}}
	if cursor != "" {
		q.Set("cursor", cursor)
	}
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	var stale string
	for attempt := range 2 {
		base, token, err := f.ensureSession(ctx, stale)
		if err != nil {
			return RemoteFileList{}, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/list?"+q.Encode(), nil)
		if err != nil {
			return RemoteFileList{}, err
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("User-Agent", "jinn-go")
		resp, err := f.ctrlHTTP.Do(req)
		if err != nil {
			return RemoteFileList{}, err
		}
		if resp.StatusCode == http.StatusUnauthorized && attempt == 0 {
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			stale = token
			continue
		}
		defer resp.Body.Close()
		if resp.StatusCode >= 300 {
			return RemoteFileList{}, filesRelayError(resp)
		}
		var out RemoteFileList
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			return RemoteFileList{}, err
		}
		return out, nil
	}
	return RemoteFileList{}, &Error{Status: http.StatusUnauthorized, Code: "session_expired", Message: "files session expired"}
}

// ListAll returns every entry in absPath across all pages.
func (f *FilesClient) ListAll(ctx context.Context, absPath string) ([]RemoteFileEntry, error) {
	var all []RemoteFileEntry
	cursor := ""
	for {
		page, err := f.List(ctx, absPath, cursor, 0)
		if err != nil {
			return nil, err
		}
		all = append(all, page.Entries...)
		if cursor = page.NextCursor; cursor == "" {
			return all, nil
		}
	}
}

// Read streams absPath from the VM. Pass offset=0, length=0 for the full file;
// positive length requests a byte range via HTTP Range.
func (f *FilesClient) Read(ctx context.Context, absPath string, offset, length int64) (io.ReadCloser, error) {
	q := url.Values{"path": {absPath}}
	var rangeHeader string
	switch {
	case length > 0:
		rangeHeader = fmt.Sprintf("bytes=%d-%d", offset, offset+length-1)
	case offset > 0:
		rangeHeader = fmt.Sprintf("bytes=%d-", offset)
	}
	var stale string
	for attempt := range 2 {
		base, token, err := f.ensureSession(ctx, stale)
		if err != nil {
			return nil, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/raw?"+q.Encode(), nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("User-Agent", "jinn-go")
		if rangeHeader != "" {
			req.Header.Set("Range", rangeHeader)
		}
		resp, err := f.dataHTTP.Do(req)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode == http.StatusUnauthorized && attempt == 0 {
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			stale = token
			continue
		}
		if resp.StatusCode == http.StatusRequestedRangeNotSatisfiable && rangeHeader != "" {
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			return io.NopCloser(bytes.NewReader(nil)), nil
		}
		if resp.StatusCode >= 300 {
			err := filesRelayError(resp)
			resp.Body.Close()
			return nil, err
		}
		return resp.Body, nil
	}
	return nil, &Error{Status: http.StatusUnauthorized, Code: "session_expired", Message: "files session expired"}
}

// ReadAll downloads absPath in full.
func (f *FilesClient) ReadAll(ctx context.Context, absPath string) ([]byte, error) {
	rc, err := f.Read(ctx, absPath, 0, 0)
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	return io.ReadAll(rc)
}

// Write streams size bytes from body to absPath. When overwrite is true, the
// relay writes atomically and replaces any existing regular file.
func (f *FilesClient) Write(ctx context.Context, absPath string, body io.ReadSeeker, size int64, overwrite bool) error {
	q := url.Values{"path": {absPath}}
	if overwrite {
		q.Set("overwrite", "1")
	}
	var stale string
	for attempt := range 2 {
		if attempt > 0 {
			if _, err := body.Seek(0, io.SeekStart); err != nil {
				return err
			}
		}
		base, token, err := f.ensureSession(ctx, stale)
		if err != nil {
			return err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPut, base+"/raw?"+q.Encode(), body)
		if err != nil {
			return err
		}
		req.ContentLength = size
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("User-Agent", "jinn-go")
		resp, err := f.dataHTTP.Do(req)
		if err != nil {
			return err
		}
		if resp.StatusCode == http.StatusUnauthorized && attempt == 0 {
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			stale = token
			continue
		}
		if resp.StatusCode >= 300 {
			err := filesRelayError(resp)
			resp.Body.Close()
			return err
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		return nil
	}
	return &Error{Status: http.StatusUnauthorized, Code: "session_expired", Message: "files session expired"}
}

// WriteBytes writes data to absPath.
func (f *FilesClient) WriteBytes(ctx context.Context, absPath string, data []byte, overwrite bool) error {
	return f.Write(ctx, absPath, bytes.NewReader(data), int64(len(data)), overwrite)
}

// Archive streams a zip archive of the named files in absDir.
func (f *FilesClient) Archive(ctx context.Context, absDir string, files []string) (io.ReadCloser, error) {
	q := url.Values{"dir": {absDir}}
	for _, name := range files {
		q.Add("file", name)
	}
	var stale string
	for attempt := range 2 {
		base, token, err := f.ensureSession(ctx, stale)
		if err != nil {
			return nil, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/archive?"+q.Encode(), nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("User-Agent", "jinn-go")
		resp, err := f.dataHTTP.Do(req)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode == http.StatusUnauthorized && attempt == 0 {
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			stale = token
			continue
		}
		if resp.StatusCode >= 300 {
			err := filesRelayError(resp)
			resp.Body.Close()
			return nil, err
		}
		return resp.Body, nil
	}
	return nil, &Error{Status: http.StatusUnauthorized, Code: "session_expired", Message: "files session expired"}
}

func filesRelayError(resp *http.Response) error {
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	var nested struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(raw, &nested) == nil && (nested.Error.Code != "" || nested.Error.Message != "") {
		return &Error{Status: resp.StatusCode, Code: nested.Error.Code, Message: nested.Error.Message}
	}
	var flat struct {
		Code  string `json:"code"`
		Error string `json:"error"`
	}
	if json.Unmarshal(raw, &flat) == nil && (flat.Code != "" || flat.Error != "") {
		return &Error{Status: resp.StatusCode, Code: flat.Code, Message: flat.Error}
	}
	msg := strings.TrimSpace(string(raw))
	if msg == "" {
		msg = resp.Status
	}
	return &Error{Status: resp.StatusCode, Message: msg}
}
