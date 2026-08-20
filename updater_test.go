package main

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func testConfig(serverURL, output string) config {
	return config{
		currentVersion: "1.0",
		versionURL:     serverURL + "/version",
		noteID:         "test-note",
		downloadURL:    serverURL + "/file",
		outputPath:     output,
		retries:        1,
	}
}

func TestRunLatestVersionDoesNotDownload(t *testing.T) {
	var downloads atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/version":
			if r.Method != http.MethodPost {
				t.Fatalf("method = %s", r.Method)
			}
			_ = r.ParseForm()
			if r.Form.Get("note_id") != "test-note" {
				t.Fatalf("note_id = %q", r.Form.Get("note_id"))
			}
			fmt.Fprint(w, `{"status":1,"data":{"note_content":"1.0"}}`)
		case "/file":
			downloads.Add(1)
			fmt.Fprint(w, "should not download")
		}
	}))
	defer server.Close()

	var output bytes.Buffer
	path := filepath.Join(t.TempDir(), "update.lrj")
	if err := newUpdater(time.Second).run(context.Background(), testConfig(server.URL, path), &output); err != nil {
		t.Fatal(err)
	}
	if downloads.Load() != 0 {
		t.Fatalf("downloads = %d", downloads.Load())
	}
	if !strings.Contains(output.String(), "已经是最新版本") {
		t.Fatalf("output = %q", output.String())
	}
}

func TestRunDownloadsAndReplacesFile(t *testing.T) {
	want := []byte("new update content")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/version":
			fmt.Fprint(w, `{"status":1,"version":"2.0","release_notes":"修复启动问题","updated_at":"2026-08-20T01:02:03Z","data":{"note_content":"2.0"}}`)
		case "/file":
			w.Header().Set("Content-Length", fmt.Sprint(len(want)))
			_, _ = w.Write(want)
		}
	}))
	defer server.Close()

	path := filepath.Join(t.TempDir(), "update.lrj")
	if err := os.WriteFile(path, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	if err := newUpdater(time.Second).run(context.Background(), testConfig(server.URL, path), &output); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("file = %q, want %q", got, want)
	}
	if !strings.Contains(output.String(), "更新下载完成") {
		t.Fatalf("output = %q", output.String())
	}
	if !strings.Contains(output.String(), "修复启动问题") || !strings.Contains(output.String(), "2026-08-20T01:02:03Z") {
		t.Fatalf("output does not include release details: %q", output.String())
	}
}

func TestVersionFailures(t *testing.T) {
	tests := []struct {
		name string
		code int
		body string
		want string
	}{
		{name: "http", code: http.StatusBadGateway, body: "bad gateway", want: "HTTP 502"},
		{name: "invalid json", code: http.StatusOK, body: "not-json", want: "有效 JSON"},
		{name: "api status", code: http.StatusOK, body: `{"status":0,"error":"服务器繁忙"}`, want: "服务器繁忙"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tt.code)
				fmt.Fprint(w, tt.body)
			}))
			defer server.Close()
			cfg := testConfig(server.URL, filepath.Join(t.TempDir(), "update.lrj"))
			_, err := newUpdater(time.Second).fetchRemoteVersion(context.Background(), cfg)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("error = %v, want containing %q", err, tt.want)
			}
		})
	}
}

func TestVersionCheckRetries(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) < 3 {
			fmt.Fprint(w, `{"status":0,"error":"服务器繁忙"}`)
			return
		}
		fmt.Fprint(w, `{"status":1,"data":{"note_content":"2.0"}}`)
	}))
	defer server.Close()

	cfg := testConfig(server.URL, filepath.Join(t.TempDir(), "update.lrj"))
	cfg.retries = 3
	cfg.retryDelay = 0
	version, err := newUpdater(time.Second).fetchRemoteVersion(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if version != "2.0" || calls.Load() != 3 {
		t.Fatalf("version = %q, calls = %d", version, calls.Load())
	}
}

func TestTruncatedDownloadKeepsExistingFile(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "100")
		_, _ = w.Write([]byte("short"))
	}))
	defer server.Close()

	path := filepath.Join(t.TempDir(), "update.lrj")
	if err := os.WriteFile(path, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := newUpdater(time.Second).download(context.Background(), server.URL, path)
	if err == nil {
		t.Fatal("expected truncated download error")
	}
	got, readErr := os.ReadFile(path)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if string(got) != "old" {
		t.Fatalf("existing file changed to %q", got)
	}
}
