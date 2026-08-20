package main

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"html/template"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func newTestAdminServer(t *testing.T) *adminServer {
	t.Helper()
	store, err := openReleaseStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.createApp("default", "默认软件"); err != nil {
		t.Fatal(err)
	}
	credentials, err := newAdminCredentials("admin", "secret")
	if err != nil {
		t.Fatal(err)
	}
	downloadLogs, err := openDownloadLogStore(filepath.Join(store.dir, "download-logs.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	return &adminServer{
		store:         store,
		downloadLogs:  downloadLogs,
		credentials:   filepath.Join(store.dir, "credentials.json"),
		adminUser:     credentials.Username,
		adminSalt:     credentials.Salt,
		adminPassHash: credentials.PasswordHash,
		csrfToken:     "test-token",
		sessions:      make(map[string]time.Time),
		adminPage:     template.Must(template.New("admin").Parse(adminHTML)),
		loginPage:     template.Must(template.New("login").Parse(loginHTML)),
	}
}

func loginTestClient(t *testing.T, serverURL, password string) (*http.Client, *http.Cookie, int) {
	t.Helper()
	form := url.Values{
		"csrf_token": {"test-token"},
		"username":   {"admin"},
		"password":   {password},
	}
	request, err := http.NewRequest(http.MethodPost, serverURL+"/admin/login", strings.NewReader(form.Encode()))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	client := &http.Client{CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	response, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	var sessionCookie *http.Cookie
	for _, cookie := range response.Cookies() {
		if cookie.Name == sessionCookieName {
			sessionCookie = cookie
			break
		}
	}
	return client, sessionCookie, response.StatusCode
}

func TestAdminRequiresAuthentication(t *testing.T) {
	server := newTestAdminServer(t)
	request := httptest.NewRequest(http.MethodGet, "/admin/", nil)
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, request)
	if response.Code != http.StatusSeeOther || response.Header().Get("Location") != "/admin/login" {
		t.Fatalf("status = %d, location = %q", response.Code, response.Header().Get("Location"))
	}
}

func TestRootRedirectsToAdmin(t *testing.T) {
	server := newTestAdminServer(t)
	request := httptest.NewRequest(http.MethodGet, "/", nil)
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, request)
	if response.Code != http.StatusSeeOther || response.Header().Get("Location") != "/admin/" {
		t.Fatalf("status = %d, location = %q", response.Code, response.Header().Get("Location"))
	}
}

func TestPasswordChangePersistsAndInvalidatesOldPassword(t *testing.T) {
	admin := newTestAdminServer(t)
	server := httptest.NewServer(admin.routes())
	defer server.Close()
	client, sessionCookie, status := loginTestClient(t, server.URL, "secret")
	if status != http.StatusSeeOther || sessionCookie == nil {
		t.Fatalf("login status = %d, cookie = %v", status, sessionCookie)
	}

	form := url.Values{
		"csrf_token":       {"test-token"},
		"current_password": {"secret"},
		"new_password":     {"NewSecret123"},
		"confirm_password": {"NewSecret123"},
	}
	request, err := http.NewRequest(http.MethodPost, server.URL+"/admin/password", strings.NewReader(form.Encode()))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	request.AddCookie(sessionCookie)
	response, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusSeeOther {
		t.Fatalf("password change status = %d", response.StatusCode)
	}

	oldRequest, _ := http.NewRequest(http.MethodGet, server.URL+"/admin/", nil)
	oldRequest.AddCookie(sessionCookie)
	oldResponse, err := client.Do(oldRequest)
	if err != nil {
		t.Fatal(err)
	}
	oldResponse.Body.Close()
	if oldResponse.StatusCode != http.StatusSeeOther {
		t.Fatalf("old password status = %d", oldResponse.StatusCode)
	}

	_, oldPasswordCookie, oldPasswordStatus := loginTestClient(t, server.URL, "secret")
	if oldPasswordStatus != http.StatusUnauthorized || oldPasswordCookie != nil {
		t.Fatalf("old password login status = %d, cookie = %v", oldPasswordStatus, oldPasswordCookie)
	}
	_, newPasswordCookie, newPasswordStatus := loginTestClient(t, server.URL, "NewSecret123")
	if newPasswordStatus != http.StatusSeeOther || newPasswordCookie == nil {
		t.Fatalf("new password login status = %d, cookie = %v", newPasswordStatus, newPasswordCookie)
	}

	credentials, err := loadAdminCredentials(admin.credentials, "admin", "unused")
	if err != nil {
		t.Fatal(err)
	}
	if subtle.ConstantTimeCompare(hashAdminPassword("NewSecret123", credentials.Salt), credentials.PasswordHash) != 1 {
		t.Fatal("persisted password hash does not match new password")
	}
}

func TestPublishThenClientDownloadsRelease(t *testing.T) {
	admin := newTestAdminServer(t)
	server := httptest.NewServer(admin.routes())
	defer server.Close()
	client, sessionCookie, status := loginTestClient(t, server.URL, "secret")
	if status != http.StatusSeeOther || sessionCookie == nil {
		t.Fatalf("login status = %d, cookie = %v", status, sessionCookie)
	}

	fileContent := []byte("managed hot update")
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	if err := writer.WriteField("csrf_token", "test-token"); err != nil {
		t.Fatal(err)
	}
	if err := writer.WriteField("version", "2.0"); err != nil {
		t.Fatal(err)
	}
	if err := writer.WriteField("app_id", "default"); err != nil {
		t.Fatal(err)
	}
	if err := writer.WriteField("release_notes", "新增多软件更新能力"); err != nil {
		t.Fatal(err)
	}
	part, err := writer.CreateFormFile("update_file", "release.zip")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write(fileContent); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}

	request, err := http.NewRequest(http.MethodPost, server.URL+"/admin/publish", &body)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", writer.FormDataContentType())
	request.AddCookie(sessionCookie)
	response, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusSeeOther {
		t.Fatalf("publish status = %d", response.StatusCode)
	}

	apiResponse, err := http.Get(server.URL + "/api/version")
	if err != nil {
		t.Fatal(err)
	}
	defer apiResponse.Body.Close()
	var metadata struct {
		Status            int    `json:"status"`
		Version           string `json:"version"`
		FileName          string `json:"file_name"`
		DownloadURL       string `json:"download_url"`
		DirectDownloadURL string `json:"direct_download_url"`
	}
	if err := json.NewDecoder(apiResponse.Body).Decode(&metadata); err != nil {
		t.Fatal(err)
	}
	if metadata.Status != 1 || metadata.Version != "2.0" || metadata.FileName != "release.zip" || metadata.DownloadURL != "/download/update" {
		t.Fatalf("metadata = %+v", metadata)
	}
	if metadata.DirectDownloadURL != server.URL+"/download/update" {
		t.Fatalf("direct download URL = %q", metadata.DirectDownloadURL)
	}

	outputPath := filepath.Join(t.TempDir(), "release.zip")
	cfg := config{
		currentVersion: "1.0",
		versionURL:     server.URL + "/api/version",
		noteID:         "unused",
		outputPath:     outputPath,
		retries:        1,
	}
	if err := newUpdater(3*time.Second).run(context.Background(), cfg, io.Discard); err != nil {
		t.Fatal(err)
	}
	downloaded, err := os.ReadFile(outputPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(downloaded, fileContent) {
		t.Fatalf("downloaded = %q, want %q", downloaded, fileContent)
	}
}

func TestFailedPublishKeepsCurrentRelease(t *testing.T) {
	store, err := openReleaseStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.createApp("desktop", "桌面端"); err != nil {
		t.Fatal(err)
	}
	first, err := store.publish("desktop", "1.0", "第一个版本", "first.lrj", bytes.NewReader([]byte("first")))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.publish("desktop", "2.0", "第二个版本", "bad/name.lrj", bytes.NewReader([]byte("second"))); err == nil {
		t.Fatal("expected invalid filename error")
	}
	_, current, ok := store.currentRelease("desktop")
	if !ok || current != first {
		t.Fatalf("current = %+v, want %+v", current, first)
	}
}

func TestPublishAcceptsArbitraryFileTypes(t *testing.T) {
	store, err := openReleaseStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.createApp("desktop", "桌面端"); err != nil {
		t.Fatal(err)
	}
	files := []string{"program.exe", "readme.txt", "bundle.zip", "hotfix.lrj", "LICENSE"}
	for index, fileName := range files {
		content := []byte("content-" + fileName)
		release, err := store.publish("desktop", fmt.Sprintf("2.%d", index), "更新说明", fileName, bytes.NewReader(content))
		if err != nil {
			t.Fatalf("publish %s: %v", fileName, err)
		}
		if release.FileName != fileName {
			t.Fatalf("file name = %q, want %q", release.FileName, fileName)
		}
		stored, err := os.ReadFile(filepath.Join(store.dir, "files", release.StoredName))
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(stored, content) {
			t.Fatalf("stored %s = %q, want %q", fileName, stored, content)
		}
	}
}

func TestAdminSidebarPagesRenderSeparateContent(t *testing.T) {
	admin := newTestAdminServer(t)
	server := httptest.NewServer(admin.routes())
	defer server.Close()
	client, sessionCookie, status := loginTestClient(t, server.URL, "secret")
	if status != http.StatusSeeOther || sessionCookie == nil {
		t.Fatalf("login status = %d, cookie = %v", status, sessionCookie)
	}

	tests := []struct {
		path    string
		active  string
		present string
		absent  string
	}{
		{path: "/admin/", active: "概览", present: "软件状态", absent: `id="update_file"`},
		{path: "/admin/apps", active: "软件管理", present: "<h2>创建软件</h2>", absent: `id="update_file"`},
		{path: "/admin/publish", active: "发布更新", present: `id="update_file"`, absent: `accept=".lrj"`},
		{path: "/admin/history", active: "版本历史", present: "版本 API", absent: `id="current_password"`},
		{path: "/admin/logs", active: "下载日志", present: "日志筛选", absent: `id="update_file"`},
		{path: "/admin/settings", active: "系统设置", present: `id="current_password"`, absent: `id="update_file"`},
	}
	for _, tt := range tests {
		t.Run(tt.path, func(t *testing.T) {
			request, err := http.NewRequest(http.MethodGet, server.URL+tt.path, nil)
			if err != nil {
				t.Fatal(err)
			}
			request.AddCookie(sessionCookie)
			response, err := client.Do(request)
			if err != nil {
				t.Fatal(err)
			}
			body, err := io.ReadAll(response.Body)
			response.Body.Close()
			if err != nil {
				t.Fatal(err)
			}
			text := string(body)
			if response.StatusCode != http.StatusOK || !strings.Contains(text, tt.present) {
				t.Fatalf("status = %d, expected %q in page", response.StatusCode, tt.present)
			}
			activeLink := fmt.Sprintf(`aria-current="page">%s</a>`, tt.active)
			if !strings.Contains(text, activeLink) {
				t.Fatalf("active navigation %q not found", activeLink)
			}
			if strings.Contains(text, tt.absent) {
				t.Fatalf("unexpected %q in page", tt.absent)
			}
		})
	}
}

func TestAdminShowsDirectDownloadLinks(t *testing.T) {
	admin := newTestAdminServer(t)
	if _, err := admin.store.createApp("cashier", "收银客户端"); err != nil {
		t.Fatal(err)
	}
	release, err := admin.store.publish("cashier", "1.0.0", "首次发布", "cashier.lrj", bytes.NewReader([]byte("cashier-v1")))
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(admin.routes())
	defer server.Close()
	client, sessionCookie, status := loginTestClient(t, server.URL, "secret")
	if status != http.StatusSeeOther || sessionCookie == nil {
		t.Fatalf("login status = %d, cookie = %v", status, sessionCookie)
	}

	request, err := http.NewRequest(http.MethodGet, server.URL+"/admin/history", nil)
	if err != nil {
		t.Fatal(err)
	}
	request.AddCookie(sessionCookie)
	response, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(response.Body)
	response.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	page := string(body)
	for _, directURL := range []string{
		server.URL + "/download/cashier",
		server.URL + "/download/cashier/" + release.ID,
	} {
		if !strings.Contains(page, `data-copy-url="`+directURL+`"`) {
			t.Fatalf("copyable direct link %q not found", directURL)
		}
		if strings.Contains(page, `href="`+directURL+`"`) {
			t.Fatalf("direct link %q must not navigate from the admin page", directURL)
		}
	}
}

func TestDownloadLoggingRecordsCurrentHistoryAndFailure(t *testing.T) {
	admin := newTestAdminServer(t)
	if _, err := admin.store.createApp("cashier", "Cashier"); err != nil {
		t.Fatal(err)
	}
	first, err := admin.store.publish("cashier", "1.0.0", "Initial", "cashier-v1.zip", bytes.NewReader([]byte("version-one")))
	if err != nil {
		t.Fatal(err)
	}
	second, err := admin.store.publish("cashier", "2.0.0", "Upgrade", "cashier-v2.exe", bytes.NewReader([]byte("version-two")))
	if err != nil {
		t.Fatal(err)
	}

	handler := admin.routes()
	tests := []struct {
		path       string
		remoteAddr string
		userAgent  string
		status     int
		body       string
	}{
		{path: "/download/cashier", remoteAddr: "203.0.113.9:3210", userAgent: "log-test/current", status: http.StatusOK, body: "version-two"},
		{path: "/download/cashier/" + first.ID, remoteAddr: "[2001:db8::5]:4567", userAgent: "log-test/history", status: http.StatusOK, body: "version-one"},
		{path: "/download/cashier/" + second.ID, remoteAddr: "203.0.113.11:6543", userAgent: "log-test/current-id", status: http.StatusOK, body: "version-two"},
		{path: "/download/missing", remoteAddr: "198.51.100.10:9999", userAgent: "log-test/failure", status: http.StatusNotFound},
	}
	for _, tt := range tests {
		request := httptest.NewRequest(http.MethodGet, tt.path, nil)
		request.RemoteAddr = tt.remoteAddr
		request.Header.Set("User-Agent", tt.userAgent)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != tt.status {
			t.Fatalf("GET %s status = %d, want %d", tt.path, response.Code, tt.status)
		}
		if tt.body != "" && response.Body.String() != tt.body {
			t.Fatalf("GET %s body = %q, want %q", tt.path, response.Body.String(), tt.body)
		}
	}

	entries, total, successCount, failureCount, err := admin.downloadLogs.query(downloadLogFilter{AppID: "cashier"}, 20)
	if err != nil {
		t.Fatal(err)
	}
	if total != 3 || successCount != 3 || failureCount != 0 || len(entries) != 3 {
		t.Fatalf("cashier totals = total:%d success:%d failure:%d entries:%d", total, successCount, failureCount, len(entries))
	}
	var current, history downloadLogEntry
	for _, entry := range entries {
		switch entry.Category {
		case "当前版本":
			current = entry
		case "历史版本":
			history = entry
		}
	}
	if !current.Success || current.Category != "当前版本" || current.Version != second.Version || current.ReleaseID != second.ID || current.FileName != second.FileName {
		t.Fatalf("current log = %+v", current)
	}
	if current.SourceIP != "203.0.113.9" || current.StatusCode != http.StatusOK || current.BytesSent != int64(len("version-two")) || current.ExpectedSize != int64(len("version-two")) || current.UserAgent != "log-test/current" {
		t.Fatalf("current transfer fields = %+v", current)
	}
	if !history.Success || history.Category != "历史版本" || history.Version != first.Version || history.SourceIP != "2001:db8::5" {
		t.Fatalf("history log = %+v", history)
	}
	currentByID, total, _, _, err := admin.downloadLogs.query(downloadLogFilter{AppID: "cashier", Query: "log-test/current-id"}, 20)
	if err != nil {
		t.Fatal(err)
	}
	if total != 1 || len(currentByID) != 1 || currentByID[0].Category != "当前版本" || currentByID[0].SourceIP != "203.0.113.11" {
		t.Fatalf("current version-id log = %+v, total = %d", currentByID, total)
	}

	failures, total, successCount, failureCount, err := admin.downloadLogs.query(downloadLogFilter{Result: "failure", Query: "198.51.100.10"}, 20)
	if err != nil {
		t.Fatal(err)
	}
	if total != 1 || successCount != 0 || failureCount != 1 || len(failures) != 1 {
		t.Fatalf("failure totals = total:%d success:%d failure:%d entries:%d", total, successCount, failureCount, len(failures))
	}
	if failures[0].Success || failures[0].StatusCode != http.StatusNotFound || failures[0].Category != "当前版本" || failures[0].Error == "" {
		t.Fatalf("failure log = %+v", failures[0])
	}
	if failures[0].DurationMillis < 1 {
		t.Fatalf("failure duration = %d ms", failures[0].DurationMillis)
	}

	missingRelease, total, _, _, err := admin.downloadLogs.query(downloadLogFilter{AppID: "cashier", Result: "failure"}, 20)
	if err != nil {
		t.Fatal(err)
	}
	if total != 0 || len(missingRelease) != 0 {
		t.Fatalf("unexpected cashier failures = %+v", missingRelease)
	}
	request := httptest.NewRequest(http.MethodGet, "/download/cashier/not-a-release", nil)
	request.RemoteAddr = "198.51.100.11:9999"
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	missingRelease, total, _, _, err = admin.downloadLogs.query(downloadLogFilter{AppID: "cashier", Result: "failure"}, 20)
	if err != nil {
		t.Fatal(err)
	}
	if response.Code != http.StatusNotFound || total != 1 || len(missingRelease) != 1 || missingRelease[0].AppName != "Cashier" {
		t.Fatalf("known-app failure = status:%d total:%d entries:%+v", response.Code, total, missingRelease)
	}
}

func TestDownloadLogStorePersistsAndFilters(t *testing.T) {
	path := filepath.Join(t.TempDir(), "download-logs.jsonl")
	store, err := openDownloadLogStore(path)
	if err != nil {
		t.Fatal(err)
	}
	want := []downloadLogEntry{
		{ID: "one", StartedAt: time.Unix(1, 0).UTC(), SourceIP: "192.0.2.1", AppID: "alpha", AppName: "Alpha", Version: "1.0", FileName: "alpha.zip", StatusCode: 200, Success: true},
		{ID: "two", StartedAt: time.Unix(2, 0).UTC(), SourceIP: "192.0.2.2", AppID: "beta", AppName: "Beta", Version: "2.0", FileName: "beta.exe", StatusCode: 500, Success: false, Error: "read failure"},
	}
	for _, entry := range want {
		if err := store.append(entry); err != nil {
			t.Fatal(err)
		}
	}
	reopened, err := openDownloadLogStore(path)
	if err != nil {
		t.Fatal(err)
	}
	entries, total, successCount, failureCount, err := reopened.query(downloadLogFilter{AppID: "beta", Result: "failure", Query: "BETA.EXE"}, 10)
	if err != nil {
		t.Fatal(err)
	}
	if total != 1 || successCount != 0 || failureCount != 1 || len(entries) != 1 || entries[0].ID != "two" {
		t.Fatalf("query result = %+v, total:%d success:%d failure:%d", entries, total, successCount, failureCount)
	}
}

func TestDownloadLogCompactionReplacesExistingFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "download-logs.jsonl")
	store, err := openDownloadLogStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.append(downloadLogEntry{ID: "old", Success: true}); err != nil {
		t.Fatal(err)
	}
	store.mu.Lock()
	err = store.compactLocked([]downloadLogEntry{{ID: "new", Success: true}})
	store.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	reopened, err := openDownloadLogStore(path)
	if err != nil {
		t.Fatal(err)
	}
	entries, total, _, _, err := reopened.query(downloadLogFilter{}, 10)
	if err != nil {
		t.Fatal(err)
	}
	if total != 1 || len(entries) != 1 || entries[0].ID != "new" {
		t.Fatalf("compacted entries = %+v, total = %d", entries, total)
	}
}

func TestAdminDownloadLogsPageAndScript(t *testing.T) {
	admin := newTestAdminServer(t)
	if _, err := admin.store.createApp("cashier", "Cashier"); err != nil {
		t.Fatal(err)
	}
	if err := admin.downloadLogs.append(downloadLogEntry{
		ID: "visible", StartedAt: time.Now().UTC(), SourceIP: "203.0.113.88", AppID: "cashier", AppName: "Cashier",
		Version: "4.2", Category: "当前版本", FileName: "cashier.exe", StatusCode: http.StatusOK, Success: true, BytesSent: 42, ExpectedSize: 42,
	}); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(admin.routes())
	defer server.Close()
	client, sessionCookie, status := loginTestClient(t, server.URL, "secret")
	if status != http.StatusSeeOther || sessionCookie == nil {
		t.Fatalf("login status = %d, cookie = %v", status, sessionCookie)
	}

	request, _ := http.NewRequest(http.MethodGet, server.URL+"/admin/logs?app_id=cashier&result=success&q=203.0.113.88", nil)
	request.AddCookie(sessionCookie)
	response, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(response.Body)
	response.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	page := string(body)
	for _, expected := range []string{"下载日志", "203.0.113.88", "Cashier", "4.2", `value="cashier" selected`, `value="success" selected`} {
		if !strings.Contains(page, expected) {
			t.Fatalf("logs page missing %q", expected)
		}
	}

	scriptResponse, err := http.Get(server.URL + "/admin/assets/admin.js")
	if err != nil {
		t.Fatal(err)
	}
	script, err := io.ReadAll(scriptResponse.Body)
	scriptResponse.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if scriptResponse.StatusCode != http.StatusOK || !strings.Contains(string(script), "navigator.clipboard.writeText") || !strings.Contains(string(script), "data-copy-url") {
		t.Fatalf("admin script status = %d, body = %q", scriptResponse.StatusCode, script)
	}
}

func TestAdminCreatesMultipleSoftwareModules(t *testing.T) {
	admin := newTestAdminServer(t)
	server := httptest.NewServer(admin.routes())
	defer server.Close()
	client, sessionCookie, status := loginTestClient(t, server.URL, "secret")
	if status != http.StatusSeeOther || sessionCookie == nil {
		t.Fatalf("login status = %d, cookie = %v", status, sessionCookie)
	}

	for _, item := range []struct{ id, name string }{{"cashier", "收银客户端"}, {"inventory", "库存客户端"}} {
		form := url.Values{"csrf_token": {"test-token"}, "app_id": {item.id}, "app_name": {item.name}}
		request, err := http.NewRequest(http.MethodPost, server.URL+"/admin/apps", strings.NewReader(form.Encode()))
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		request.AddCookie(sessionCookie)
		response, err := client.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		if response.StatusCode != http.StatusSeeOther {
			t.Fatalf("create %s status = %d", item.id, response.StatusCode)
		}
	}

	apps, _ := admin.store.listApps()
	if len(apps) != 3 || apps[1].ID != "cashier" || apps[2].ID != "inventory" {
		t.Fatalf("apps = %+v", apps)
	}
}

func TestMultipleAppsKeepIndependentReleaseHistory(t *testing.T) {
	admin := newTestAdminServer(t)
	if _, err := admin.store.createApp("cashier", "收银客户端"); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.store.createApp("inventory", "库存客户端"); err != nil {
		t.Fatal(err)
	}
	first, err := admin.store.publish("cashier", "1.0.0", "首次发布", "cashier.lrj", bytes.NewReader([]byte("cashier-v1")))
	if err != nil {
		t.Fatal(err)
	}
	second, err := admin.store.publish("cashier", "1.1.0", "修复支付流程\n增加交班日志", "cashier.lrj", bytes.NewReader([]byte("cashier-v2")))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := admin.store.publish("inventory", "3.0.0", "库存盘点升级", "inventory.lrj", bytes.NewReader([]byte("inventory-v3"))); err != nil {
		t.Fatal(err)
	}

	server := httptest.NewServer(admin.routes())
	defer server.Close()
	response, err := http.Get(server.URL + "/api/version/cashier")
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	var result struct {
		Status            int       `json:"status"`
		AppID             string    `json:"app_id"`
		AppName           string    `json:"app_name"`
		Version           string    `json:"version"`
		ReleaseNotes      string    `json:"release_notes"`
		UpdatedAt         time.Time `json:"updated_at"`
		DownloadURL       string    `json:"download_url"`
		DirectDownloadURL string    `json:"direct_download_url"`
		History           []struct {
			ID                string    `json:"id"`
			Version           string    `json:"version"`
			ReleaseNotes      string    `json:"release_notes"`
			UpdatedAt         time.Time `json:"updated_at"`
			DownloadURL       string    `json:"download_url"`
			DirectDownloadURL string    `json:"direct_download_url"`
		} `json:"history"`
		Data struct {
			Version           string    `json:"version"`
			ReleaseNotes      string    `json:"release_notes"`
			UpdatedAt         time.Time `json:"updated_at"`
			DirectDownloadURL string    `json:"direct_download_url"`
		} `json:"data"`
	}
	if err := json.NewDecoder(response.Body).Decode(&result); err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != http.StatusOK || result.Status != 1 || result.AppID != "cashier" || result.AppName != "收银客户端" {
		t.Fatalf("response status = %d, result = %+v", response.StatusCode, result)
	}
	if result.Version != second.Version || result.ReleaseNotes != second.ReleaseNotes || result.UpdatedAt.IsZero() || result.DownloadURL != "/download/cashier" {
		t.Fatalf("current release = %+v", result)
	}
	if result.DirectDownloadURL != server.URL+"/download/cashier" || result.Data.DirectDownloadURL != server.URL+"/download/cashier" {
		t.Fatalf("direct current URLs = top %q, data %q", result.DirectDownloadURL, result.Data.DirectDownloadURL)
	}
	if result.Data.Version != second.Version || result.Data.ReleaseNotes != second.ReleaseNotes || result.Data.UpdatedAt.IsZero() {
		t.Fatalf("data = %+v", result.Data)
	}
	if len(result.History) != 2 || result.History[0].ID != second.ID || result.History[1].ID != first.ID || result.History[1].ReleaseNotes != "首次发布" {
		t.Fatalf("history = %+v", result.History)
	}
	if result.History[1].DirectDownloadURL != server.URL+"/download/cashier/"+first.ID {
		t.Fatalf("history direct URL = %q", result.History[1].DirectDownloadURL)
	}

	historyResponse, err := http.Get(server.URL + result.History[1].DownloadURL)
	if err != nil {
		t.Fatal(err)
	}
	historyBody, err := io.ReadAll(historyResponse.Body)
	historyResponse.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if historyResponse.StatusCode != http.StatusOK || string(historyBody) != "cashier-v1" {
		t.Fatalf("history status = %d, body = %q", historyResponse.StatusCode, historyBody)
	}

	inventoryResponse, err := http.Get(server.URL + "/api/version/inventory")
	if err != nil {
		t.Fatal(err)
	}
	defer inventoryResponse.Body.Close()
	var inventory struct {
		Version string `json:"version"`
	}
	if err := json.NewDecoder(inventoryResponse.Body).Decode(&inventory); err != nil {
		t.Fatal(err)
	}
	if inventory.Version != "3.0.0" {
		t.Fatalf("inventory version = %q", inventory.Version)
	}

	reopened, err := openReleaseStore(admin.store.dir)
	if err != nil {
		t.Fatal(err)
	}
	reopenedApp, reopenedCurrent, ok := reopened.currentRelease("cashier")
	if !ok || reopenedCurrent.ID != second.ID || len(reopenedApp.Releases) != 2 || reopenedApp.Releases[1].ID != first.ID {
		t.Fatalf("reopened app = %+v, current = %+v, ok = %v", reopenedApp, reopenedCurrent, ok)
	}
	for _, release := range reopenedApp.Releases {
		if _, err := os.Stat(filepath.Join(reopened.dir, "files", release.StoredName)); err != nil {
			t.Fatalf("release file %s: %v", release.StoredName, err)
		}
	}
}

func TestOpenReleaseStoreMigratesLegacyMetadata(t *testing.T) {
	dir := t.TempDir()
	legacy := []byte(`{
  "version": "1.5.0",
  "file_name": "legacy.lrj",
  "stored_name": "legacy-update.bin",
  "size": 7,
  "updated_at": "2026-08-19T00:16:50Z"
}`)
	if err := os.WriteFile(filepath.Join(dir, "release.json"), legacy, 0o644); err != nil {
		t.Fatal(err)
	}
	store, err := openReleaseStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	app, release, ok := store.currentRelease("")
	if !ok || app.ID != "default" || app.Name != "默认软件" || release.Version != "1.5.0" || release.ID == "" {
		t.Fatalf("app = %+v, release = %+v, ok = %v", app, release, ok)
	}
	unchanged, err := os.ReadFile(filepath.Join(dir, "release.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(unchanged, legacy) {
		t.Fatal("legacy release.json was changed during migration")
	}
	if _, err := os.Stat(filepath.Join(dir, "catalog.json")); err != nil {
		t.Fatalf("catalog.json: %v", err)
	}
	reopened, err := openReleaseStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	apps, defaultAppID := reopened.listApps()
	if len(apps) != 1 || defaultAppID != "default" || len(apps[0].Releases) != 1 {
		t.Fatalf("reopened apps = %+v, default = %q", apps, defaultAppID)
	}
}
