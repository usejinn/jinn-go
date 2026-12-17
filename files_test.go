package jinn

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestFilesClientEndToEnd(t *testing.T) {
	var (
		mu          sync.Mutex
		sessions    atomic.Int32
		deletes     atomic.Int32
		activeToken string
		expireNext  bool
		files       = map[string][]byte{"/workspace/empty.txt": nil}
	)
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "POST" && (r.URL.Path == "/v1/runs/run_1/files" || r.URL.Path == "/v1/machines/mch_1/files"):
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(FilesTicket{Ticket: "tkt_1", RelayURL: srv.URL + "/files"})
		case r.Method == "POST" && r.URL.Path == "/files/sessions":
			n := sessions.Add(1)
			tok := fmt.Sprintf("fs_%d", n)
			mu.Lock()
			activeToken = tok
			mu.Unlock()
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"token": tok, "idle_seconds": 300})
		case r.Method == "DELETE" && r.URL.Path == "/files/sessions":
			deletes.Add(1)
			mu.Lock()
			activeToken = ""
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		case r.URL.Path == "/files/list" || r.URL.Path == "/files/raw" || r.URL.Path == "/files/archive":
			mu.Lock()
			tok := activeToken
			exp := expireNext
			if exp {
				expireNext = false
			}
			mu.Unlock()
			if exp || r.Header.Get("Authorization") != "Bearer "+tok {
				w.WriteHeader(http.StatusUnauthorized)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{"code": "session_expired", "message": "expired"}})
				return
			}
			switch r.URL.Path {
			case "/files/list":
				cur := r.URL.Query().Get("cursor")
				if cur == "" {
					_ = json.NewEncoder(w).Encode(RemoteFileList{
						Entries:    []RemoteFileEntry{{Name: "a.txt", Type: "file", Size: 5}},
						NextCursor: "p2",
					})
				} else {
					_ = json.NewEncoder(w).Encode(RemoteFileList{
						Entries: []RemoteFileEntry{{Name: "b.txt", Type: "file", Size: 6}},
					})
				}
			case "/files/raw":
				p := r.URL.Query().Get("path")
				if r.Method == "PUT" {
					data, _ := io.ReadAll(r.Body)
					mu.Lock()
					_, exists := files[p]
					if exists && r.URL.Query().Get("overwrite") != "1" {
						mu.Unlock()
						w.WriteHeader(http.StatusConflict)
						_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{"code": "already_exists", "message": "exists"}})
						return
					}
					files[p] = data
					mu.Unlock()
					w.WriteHeader(http.StatusNoContent)
					return
				}
				mu.Lock()
				data, ok := files[p]
				mu.Unlock()
				if !ok {
					w.WriteHeader(http.StatusNotFound)
					_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{"code": "not_found", "message": "missing"}})
					return
				}
				http.ServeContent(w, r, "f", time.Time{}, bytes.NewReader(data))
			case "/files/archive":
				var buf bytes.Buffer
				zw := zip.NewWriter(&buf)
				for _, name := range r.URL.Query()["file"] {
					fw, _ := zw.Create(name)
					mu.Lock()
					_, _ = fw.Write(files[r.URL.Query().Get("dir")+"/"+name])
					mu.Unlock()
				}
				_ = zw.Close()
				w.Header().Set("Content-Type", "application/zip")
				_, _ = w.Write(buf.Bytes())
			}
		case r.Method == "GET" && r.URL.Path == "/v1/webhooks/public-key":
			_ = json.NewEncoder(w).Encode(map[string]any{"keys": []string{"whpk_test"}})
		case r.Method == "GET" && r.URL.Path == "/v1/machines/mch_1":
			_ = json.NewEncoder(w).Encode(Machine{ID: "mch_1", State: "running"})
		case r.Method == "POST" && r.URL.Path == "/v1/functions":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			_ = json.NewEncoder(w).Encode(Version{Function: "fnc_1", Version: 1, Definition: Definition{ExternalReference: fmt.Sprint(body["external_reference"])}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := New("k")
	c.BaseURL = srv.URL
	ctx := context.Background()

	fc, err := c.MachineFiles(ctx, "mch_1", FilesRequest{User: "jinn"})
	if err != nil {
		t.Fatal(err)
	}
	entries, err := fc.ListAll(ctx, "/workspace")
	if err != nil || len(entries) != 2 || entries[0].Name != "a.txt" || entries[1].Name != "b.txt" {
		t.Fatalf("ListAll: %+v %v", entries, err)
	}

	// Range on empty file returns empty reader, not error.
	rc, err := fc.Read(ctx, "/workspace/empty.txt", 0, 1024)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(rc)
	rc.Close()
	if len(b) != 0 {
		t.Fatalf("empty read = %q", b)
	}

	// Write + 409 conflict + 401 retry with rewind + Range read + Archive.
	if err := fc.WriteBytes(ctx, "/workspace/note.txt", []byte("hello world"), false); err != nil {
		t.Fatal(err)
	}
	if err := fc.WriteBytes(ctx, "/workspace/note.txt", []byte("conflict"), false); err == nil {
		t.Fatal("expected 409 conflict")
	} else {
		var je *Error
		if !errors.As(err, &je) || je.Code != "already_exists" {
			t.Fatalf("unexpected error: %v", err)
		}
	}

	mu.Lock()
	expireNext = true
	mu.Unlock()
	if err := fc.WriteBytes(ctx, "/workspace/note.txt", []byte("rewound payload"), true); err != nil {
		t.Fatal(err)
	}
	if sessions.Load() != 2 {
		t.Fatalf("sessions = %d, want 2", sessions.Load())
	}

	rc, err = fc.Read(ctx, "/workspace/note.txt", 8, 7)
	if err != nil {
		t.Fatal(err)
	}
	part, _ := io.ReadAll(rc)
	rc.Close()
	if string(part) != "payload" {
		t.Fatalf("range read = %q, want payload", part)
	}

	arc, err := fc.Archive(ctx, "/workspace", []string{"note.txt"})
	if err != nil {
		t.Fatal(err)
	}
	zbytes, _ := io.ReadAll(arc)
	arc.Close()
	zr, err := zip.NewReader(bytes.NewReader(zbytes), int64(len(zbytes)))
	if err != nil || len(zr.File) != 1 || zr.File[0].Name != "note.txt" {
		t.Fatalf("archive invalid: %v", err)
	}

	if err := fc.Close(ctx); err != nil || deletes.Load() != 1 {
		t.Fatalf("Close: %v deletes=%d", err, deletes.Load())
	}

	// WebhookPublicKeys, WaitMachine, and Definition.ExternalReference.
	keys, err := c.WebhookPublicKeys(ctx)
	if err != nil || len(keys) != 1 || keys[0] != "whpk_test" {
		t.Fatalf("WebhookPublicKeys: %v %v", keys, err)
	}
	m, err := c.WaitMachine(ctx, "mch_1", "running")
	if err != nil || m.State != "running" {
		t.Fatalf("WaitMachine: %+v %v", m, err)
	}
	v, err := c.CreateFunction(ctx, "demo", Definition{ExternalReference: "ref-1"})
	if err != nil || v.ExternalReference != "ref-1" {
		t.Fatalf("CreateFunction ref: %+v %v", v, err)
	}
}
