package main

import (
	"bufio"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"log"
	"mime"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const maxUploadSize = int64(512 << 20)

const (
	sessionCookieName     = "hot_update_session"
	sessionLifetime       = 12 * time.Hour
	maxDownloadLogEntries = 10000
	compactDownloadLogsAt = 11000
	maxDownloadLogResults = 500
)

type releaseMetadata struct {
	ID           string    `json:"id"`
	Version      string    `json:"version"`
	ReleaseNotes string    `json:"release_notes"`
	FileName     string    `json:"file_name"`
	StoredName   string    `json:"stored_name"`
	Size         int64     `json:"size"`
	UpdatedAt    time.Time `json:"updated_at"`
}

type applicationMetadata struct {
	ID        string            `json:"id"`
	Name      string            `json:"name"`
	CreatedAt time.Time         `json:"created_at"`
	UpdatedAt time.Time         `json:"updated_at"`
	Releases  []releaseMetadata `json:"releases"`
}

type releaseCatalog struct {
	SchemaVersion int                   `json:"schema_version"`
	DefaultAppID  string                `json:"default_app_id"`
	Apps          []applicationMetadata `json:"apps"`
}

type releaseStore struct {
	dir       string
	metadata  string
	mu        sync.RWMutex
	publishMu sync.Mutex
	catalog   releaseCatalog
}

type downloadLogEntry struct {
	ID             string    `json:"id"`
	StartedAt      time.Time `json:"started_at"`
	SourceIP       string    `json:"source_ip"`
	AppID          string    `json:"app_id"`
	AppName        string    `json:"app_name"`
	Version        string    `json:"version"`
	ReleaseID      string    `json:"release_id"`
	FileName       string    `json:"file_name"`
	Category       string    `json:"category"`
	RequestPath    string    `json:"request_path"`
	StatusCode     int       `json:"status_code"`
	Success        bool      `json:"success"`
	BytesSent      int64     `json:"bytes_sent"`
	ExpectedSize   int64     `json:"expected_size"`
	DurationMillis int64     `json:"duration_ms"`
	UserAgent      string    `json:"user_agent,omitempty"`
	Error          string    `json:"error,omitempty"`
}

type downloadLogStore struct {
	path  string
	mu    sync.Mutex
	count int
}

type downloadLogFilter struct {
	AppID  string
	Result string
	Query  string
}

type adminServer struct {
	store         *releaseStore
	downloadLogs  *downloadLogStore
	credentials   string
	credentialMu  sync.RWMutex
	adminUser     string
	adminSalt     []byte
	adminPassHash []byte
	csrfToken     string
	sessionMu     sync.Mutex
	sessions      map[string]time.Time
	adminPage     *template.Template
	loginPage     *template.Template
}

type adminPageData struct {
	Apps               []adminApplicationView
	AppCount           int
	ReleaseCount       int
	Page               string
	PageTitle          string
	PageSummary        string
	Message            string
	IsError            bool
	CSRFToken          string
	PasswordHint       string
	DownloadLogs       []downloadLogEntry
	LogFilterApp       string
	LogFilterResult    string
	LogQuery           string
	LogTotal           int
	LogShown           int
	LogSuccessCount    int
	LogFailureCount    int
	LogSuccessSelected bool
	LogFailureSelected bool
}

type adminApplicationView struct {
	ID                string
	Name              string
	CreatedAt         time.Time
	HasRelease        bool
	Current           releaseMetadata
	Releases          []adminReleaseView
	VersionURL        string
	DownloadURL       string
	DirectDownloadURL string
	IsDefaultApp      bool
	LogSelected       bool
}

type downloadResponseWriter struct {
	http.ResponseWriter
	statusCode int
	bytesSent  int64
	writeErr   error
}

type adminReleaseView struct {
	releaseMetadata
	IsCurrent         bool
	DownloadURL       string
	DirectDownloadURL string
}

type loginPageData struct {
	Message   string
	CSRFToken string
}

func runServer(address, dataDir, user, password string) error {
	store, err := openReleaseStore(dataDir)
	if err != nil {
		return fmt.Errorf("打开数据目录失败: %w", err)
	}
	downloadLogs, err := openDownloadLogStore(filepath.Join(store.dir, "download-logs.jsonl"))
	if err != nil {
		return fmt.Errorf("打开下载日志失败: %w", err)
	}
	credentialsPath := filepath.Join(store.dir, "credentials.json")
	credentials, err := loadAdminCredentials(credentialsPath, user, password)
	if err != nil {
		return fmt.Errorf("打开管理员凭据失败: %w", err)
	}
	token, err := randomToken()
	if err != nil {
		return fmt.Errorf("生成安全令牌失败: %w", err)
	}
	server := &adminServer{
		store:         store,
		downloadLogs:  downloadLogs,
		credentials:   credentialsPath,
		adminUser:     credentials.Username,
		adminSalt:     credentials.Salt,
		adminPassHash: credentials.PasswordHash,
		csrfToken:     token,
		sessions:      make(map[string]time.Time),
		adminPage:     template.Must(template.New("admin").Parse(adminHTML)),
		loginPage:     template.Must(template.New("login").Parse(loginHTML)),
	}

	httpServer := &http.Server{
		Addr:              address,
		Handler:           server.routes(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      10 * time.Minute,
		IdleTimeout:       60 * time.Second,
	}
	log.Printf("管理界面: http://%s/admin/", displayAddress(address))
	log.Printf("版本 API: http://%s/api/version", displayAddress(address))
	return httpServer.ListenAndServe()
}

func (s *adminServer) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/admin/", http.StatusSeeOther)
	})
	mux.HandleFunc("GET /admin/login", s.handleLoginPage)
	mux.HandleFunc("POST /admin/login", s.handleLogin)
	mux.HandleFunc("GET /admin/", s.requireAdmin(s.handleAdmin))
	mux.HandleFunc("GET /admin/apps", s.requireAdmin(s.handleAdminApps))
	mux.HandleFunc("GET /admin/publish", s.requireAdmin(s.handleAdminPublish))
	mux.HandleFunc("GET /admin/history", s.requireAdmin(s.handleAdminHistory))
	mux.HandleFunc("GET /admin/logs", s.requireAdmin(s.handleAdminLogs))
	mux.HandleFunc("GET /admin/settings", s.requireAdmin(s.handleAdminSettings))
	mux.HandleFunc("GET /admin/assets/admin.js", s.handleAdminScript)
	mux.HandleFunc("POST /admin/apps", s.requireAdmin(s.handleCreateApp))
	mux.HandleFunc("POST /admin/publish", s.requireAdmin(s.handlePublish))
	mux.HandleFunc("POST /admin/password", s.requireAdmin(s.handlePasswordChange))
	mux.HandleFunc("POST /admin/logout", s.requireAdmin(s.handleLogout))
	mux.HandleFunc("GET /api/version", s.handleVersion)
	mux.HandleFunc("POST /api/version", s.handleVersion)
	mux.HandleFunc("GET /api/version/{appID}", s.handleVersion)
	mux.HandleFunc("POST /api/version/{appID}", s.handleVersion)
	mux.HandleFunc("GET /download/update", s.handleDownload)
	mux.HandleFunc("GET /download/{appID}", s.handleDownload)
	mux.HandleFunc("GET /download/{appID}/{releaseID}", s.handleDownload)
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		fmt.Fprintln(w, "ok")
	})
	return securityHeaders(mux)
}

func (s *adminServer) handleLoginPage(w http.ResponseWriter, r *http.Request) {
	if s.requestAuthenticated(r) {
		http.Redirect(w, r, "/admin/", http.StatusSeeOther)
		return
	}
	message := ""
	if r.URL.Query().Get("password_changed") == "1" {
		message = "密码已修改，请使用新密码登录。"
	}
	s.renderLogin(w, http.StatusOK, loginPageData{Message: message})
}

func (s *adminServer) handleLogin(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 32<<10)
	if err := r.ParseForm(); err != nil {
		s.renderLogin(w, http.StatusBadRequest, loginPageData{Message: "登录表单无效。"})
		return
	}
	if subtle.ConstantTimeCompare([]byte(r.FormValue("csrf_token")), []byte(s.csrfToken)) != 1 {
		s.renderLogin(w, http.StatusForbidden, loginPageData{Message: "页面令牌已失效，请刷新后重试。"})
		return
	}
	if !s.verifyCredentials(r.FormValue("username"), r.FormValue("password")) {
		s.renderLogin(w, http.StatusUnauthorized, loginPageData{Message: "账号或密码错误。"})
		return
	}
	token, err := s.createSession()
	if err != nil {
		s.renderLogin(w, http.StatusInternalServerError, loginPageData{Message: "创建登录会话失败。"})
		return
	}
	s.setSessionCookie(w, r, token, int(sessionLifetime/time.Second))
	http.Redirect(w, r, "/admin/", http.StatusSeeOther)
}

func (s *adminServer) handleLogout(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil || subtle.ConstantTimeCompare([]byte(r.FormValue("csrf_token")), []byte(s.csrfToken)) != 1 {
		http.Error(w, "页面令牌已失效", http.StatusForbidden)
		return
	}
	if cookie, err := r.Cookie(sessionCookieName); err == nil {
		s.sessionMu.Lock()
		delete(s.sessions, cookie.Value)
		s.sessionMu.Unlock()
	}
	s.clearSessionCookie(w, r)
	http.Redirect(w, r, "/admin/login", http.StatusSeeOther)
}

func (s *adminServer) handleAdmin(w http.ResponseWriter, r *http.Request) {
	s.renderAdminPage(w, r, http.StatusOK, "dashboard", adminPageData{})
}

func (s *adminServer) handleAdminApps(w http.ResponseWriter, r *http.Request) {
	s.renderAdminPage(w, r, http.StatusOK, "apps", adminPageData{})
}

func (s *adminServer) handleAdminPublish(w http.ResponseWriter, r *http.Request) {
	s.renderAdminPage(w, r, http.StatusOK, "publish", adminPageData{})
}

func (s *adminServer) handleAdminHistory(w http.ResponseWriter, r *http.Request) {
	s.renderAdminPage(w, r, http.StatusOK, "history", adminPageData{})
}

func (s *adminServer) handleAdminLogs(w http.ResponseWriter, r *http.Request) {
	filter := downloadLogFilter{
		AppID:  strings.TrimSpace(r.URL.Query().Get("app_id")),
		Result: strings.TrimSpace(r.URL.Query().Get("result")),
		Query:  strings.TrimSpace(r.URL.Query().Get("q")),
	}
	if filter.Result != "success" && filter.Result != "failure" {
		filter.Result = ""
	}
	if len(filter.Query) > 160 {
		filter.Query = filter.Query[:160]
	}
	entries, total, successCount, failureCount, err := s.downloadLogs.query(filter, maxDownloadLogResults)
	data := adminPageData{
		DownloadLogs: entries, LogFilterApp: filter.AppID, LogFilterResult: filter.Result,
		LogQuery: filter.Query, LogTotal: total, LogShown: len(entries),
		LogSuccessCount: successCount, LogFailureCount: failureCount,
		LogSuccessSelected: filter.Result == "success", LogFailureSelected: filter.Result == "failure",
	}
	if err != nil {
		data.Message = "读取下载日志失败: " + err.Error()
		data.IsError = true
	}
	s.renderAdminPage(w, r, http.StatusOK, "logs", data)
}

func (s *adminServer) handleAdminSettings(w http.ResponseWriter, r *http.Request) {
	s.renderAdminPage(w, r, http.StatusOK, "settings", adminPageData{})
}

func (s *adminServer) handleAdminScript(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=3600")
	_, _ = io.WriteString(w, adminJavaScript)
}

func (s *adminServer) renderAdminPage(w http.ResponseWriter, r *http.Request, status int, page string, data adminPageData) {
	message := ""
	if r.URL.Query().Get("published") == "1" {
		message = "新版本已发布。"
	}
	if r.URL.Query().Get("created") == "1" {
		message = "软件更新模块已创建。"
	}
	if r.URL.Query().Get("password_changed") == "1" {
		message = "密码已修改，请使用新密码重新登录。"
	}
	if data.Message == "" {
		data.Message = message
	}
	data.Page = page
	s.renderAdmin(w, r, status, data)
}

func (s *adminServer) handleCreateApp(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 32<<10)
	if err := r.ParseForm(); err != nil {
		s.renderAdminPage(w, r, http.StatusBadRequest, "apps", adminPageData{Message: "软件表单无效。", IsError: true})
		return
	}
	if subtle.ConstantTimeCompare([]byte(r.FormValue("csrf_token")), []byte(s.csrfToken)) != 1 {
		s.renderAdminPage(w, r, http.StatusForbidden, "apps", adminPageData{Message: "页面令牌已失效，请刷新后重试。", IsError: true})
		return
	}
	if _, err := s.store.createApp(r.FormValue("app_id"), r.FormValue("app_name")); err != nil {
		s.renderAdminPage(w, r, http.StatusBadRequest, "apps", adminPageData{Message: err.Error(), IsError: true})
		return
	}
	http.Redirect(w, r, "/admin/apps?created=1", http.StatusSeeOther)
}

func (s *adminServer) handlePasswordChange(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 32<<10)
	if err := r.ParseForm(); err != nil {
		s.renderAdminPage(w, r, http.StatusBadRequest, "settings", adminPageData{Message: "密码表单无效。", IsError: true})
		return
	}
	if subtle.ConstantTimeCompare([]byte(r.FormValue("csrf_token")), []byte(s.csrfToken)) != 1 {
		s.renderAdminPage(w, r, http.StatusForbidden, "settings", adminPageData{Message: "页面令牌已失效，请刷新后重试。", IsError: true})
		return
	}
	currentPassword := r.FormValue("current_password")
	newPassword := r.FormValue("new_password")
	confirmPassword := r.FormValue("confirm_password")
	if !s.verifyPassword(currentPassword) {
		s.renderAdminPage(w, r, http.StatusUnauthorized, "settings", adminPageData{Message: "当前密码不正确。", IsError: true})
		return
	}
	if err := validateAdminPassword(newPassword); err != nil {
		s.renderAdminPage(w, r, http.StatusBadRequest, "settings", adminPageData{Message: err.Error(), IsError: true})
		return
	}
	if newPassword != confirmPassword {
		s.renderAdminPage(w, r, http.StatusBadRequest, "settings", adminPageData{Message: "两次输入的新密码不一致。", IsError: true})
		return
	}
	if subtle.ConstantTimeCompare([]byte(currentPassword), []byte(newPassword)) == 1 {
		s.renderAdminPage(w, r, http.StatusBadRequest, "settings", adminPageData{Message: "新密码不能与当前密码相同。", IsError: true})
		return
	}
	if err := s.changePassword(newPassword); err != nil {
		s.renderAdminPage(w, r, http.StatusInternalServerError, "settings", adminPageData{Message: "保存新密码失败: " + err.Error(), IsError: true})
		return
	}
	s.clearAllSessions()
	s.clearSessionCookie(w, r)
	http.Redirect(w, r, "/admin/login?password_changed=1", http.StatusSeeOther)
}

func (s *adminServer) handlePublish(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxUploadSize+(1<<20))
	if err := r.ParseMultipartForm(8 << 20); err != nil {
		s.renderAdminPage(w, r, http.StatusBadRequest, "publish", adminPageData{Message: "上传内容无效或文件超过 512 MiB。", IsError: true})
		return
	}
	if r.MultipartForm != nil {
		defer r.MultipartForm.RemoveAll()
	}
	if subtle.ConstantTimeCompare([]byte(r.FormValue("csrf_token")), []byte(s.csrfToken)) != 1 {
		s.renderAdminPage(w, r, http.StatusForbidden, "publish", adminPageData{Message: "页面令牌已失效，请刷新后重试。", IsError: true})
		return
	}
	version := strings.TrimSpace(r.FormValue("version"))
	appID := strings.TrimSpace(r.FormValue("app_id"))
	releaseNotes := strings.TrimSpace(r.FormValue("release_notes"))
	file, header, err := r.FormFile("update_file")
	if err != nil {
		s.renderAdminPage(w, r, http.StatusBadRequest, "publish", adminPageData{Message: "请选择要发布的文件。", IsError: true})
		return
	}
	defer file.Close()

	if _, err := s.store.publish(appID, version, releaseNotes, header.Filename, file); err != nil {
		s.renderAdminPage(w, r, http.StatusBadRequest, "publish", adminPageData{Message: err.Error(), IsError: true})
		return
	}
	http.Redirect(w, r, "/admin/history?published=1", http.StatusSeeOther)
}

func (s *adminServer) handleVersion(w http.ResponseWriter, r *http.Request) {
	appID := strings.TrimSpace(r.PathValue("appID"))
	if appID == "" {
		appID = strings.TrimSpace(r.URL.Query().Get("app_id"))
	}
	if appID == "" && r.Method == http.MethodPost {
		_ = r.ParseForm()
		appID = strings.TrimSpace(r.FormValue("app_id"))
	}
	legacyEndpoint := appID == ""
	app, release, ok := s.store.currentRelease(appID)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(map[string]any{"status": 0, "error": "软件不存在或尚未发布版本"})
		return
	}
	appDownloadURL := "/download/" + app.ID
	downloadURL := appDownloadURL
	if legacyEndpoint {
		downloadURL = "/download/update"
	}
	directDownloadURL := absoluteRequestURL(r, downloadURL)
	history := make([]map[string]any, 0, len(app.Releases))
	for _, item := range app.Releases {
		historyDownloadURL := appDownloadURL + "/" + item.ID
		history = append(history, map[string]any{
			"id": item.ID, "version": item.Version, "release_notes": item.ReleaseNotes,
			"file_name": item.FileName, "size": item.Size, "updated_at": item.UpdatedAt,
			"download_url": historyDownloadURL, "direct_download_url": absoluteRequestURL(r, historyDownloadURL),
		})
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"status":              1,
		"app_id":              app.ID,
		"app_name":            app.Name,
		"version":             release.Version,
		"release_notes":       release.ReleaseNotes,
		"download_url":        downloadURL,
		"direct_download_url": directDownloadURL,
		"file_name":           release.FileName,
		"size":                release.Size,
		"updated_at":          release.UpdatedAt,
		"history":             history,
		"data": map[string]any{
			"note_content":        release.Version,
			"version":             release.Version,
			"release_notes":       release.ReleaseNotes,
			"updated_at":          release.UpdatedAt,
			"download_url":        downloadURL,
			"direct_download_url": directDownloadURL,
		},
	})
}

func (s *adminServer) handleDownload(w http.ResponseWriter, r *http.Request) {
	startedAt := time.Now()
	trackedWriter := &downloadResponseWriter{ResponseWriter: w}
	appID := strings.TrimSpace(r.PathValue("appID"))
	releaseID := strings.TrimSpace(r.PathValue("releaseID"))
	category := "当前版本"
	if r.URL.Path == "/download/update" {
		appID = ""
		category = "默认兼容"
	} else if releaseID != "" {
		category = "历史版本"
	}
	entry := downloadLogEntry{
		ID: newDownloadLogID(), StartedAt: startedAt.UTC(), SourceIP: requestSourceIP(r),
		AppID: appID, ReleaseID: releaseID, Category: category, RequestPath: r.URL.Path,
		UserAgent: truncateLogText(strings.TrimSpace(r.UserAgent()), 512),
	}
	defer func() {
		entry.StatusCode = trackedWriter.statusCode
		if entry.StatusCode == 0 {
			entry.StatusCode = http.StatusOK
		}
		entry.BytesSent = trackedWriter.bytesSent
		elapsed := time.Since(startedAt)
		entry.DurationMillis = elapsed.Milliseconds()
		if entry.DurationMillis < 1 {
			entry.DurationMillis = 1
		}
		if trackedWriter.writeErr != nil {
			entry.Error = truncateLogText(trackedWriter.writeErr.Error(), 512)
		}
		entry.Success = entry.StatusCode >= 200 && entry.StatusCode < 300 && entry.Error == ""
		if !entry.Success && entry.Error == "" {
			entry.Error = http.StatusText(entry.StatusCode)
		}
		if err := s.downloadLogs.append(entry); err != nil {
			log.Printf("append download log: %v", err)
		}
	}()

	app, release, ok := s.store.release(appID, releaseID)
	if app.ID != "" {
		entry.AppID = app.ID
		entry.AppName = app.Name
	}
	if !ok {
		entry.Error = "软件或版本不存在"
		http.Error(trackedWriter, entry.Error, http.StatusNotFound)
		return
	}
	entry.Version = release.Version
	entry.ReleaseID = release.ID
	entry.FileName = release.FileName
	entry.ExpectedSize = release.Size
	if releaseID != "" && len(app.Releases) > 0 && app.Releases[0].ID == release.ID {
		entry.Category = "当前版本"
	}
	path := filepath.Join(s.store.dir, "files", release.StoredName)
	file, err := os.Open(path)
	if err != nil {
		entry.Error = "更新文件不存在"
		http.Error(trackedWriter, entry.Error, http.StatusNotFound)
		return
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		entry.Error = "读取更新文件失败"
		http.Error(trackedWriter, entry.Error, http.StatusInternalServerError)
		return
	}
	contentType := mime.TypeByExtension(filepath.Ext(release.FileName))
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	trackedWriter.Header().Set("Content-Type", contentType)
	trackedWriter.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", asciiDownloadName(release.FileName)))
	trackedWriter.Header().Set("X-Content-Type-Options", "nosniff")
	http.ServeContent(trackedWriter, r, release.FileName, info.ModTime(), file)
}

func (w *downloadResponseWriter) WriteHeader(statusCode int) {
	if w.statusCode != 0 {
		return
	}
	w.statusCode = statusCode
	w.ResponseWriter.WriteHeader(statusCode)
}

func (w *downloadResponseWriter) Write(body []byte) (int, error) {
	if w.statusCode == 0 {
		w.WriteHeader(http.StatusOK)
	}
	written, err := w.ResponseWriter.Write(body)
	w.bytesSent += int64(written)
	if err != nil && w.writeErr == nil {
		w.writeErr = err
	}
	return written, err
}

func (s *adminServer) renderAdmin(w http.ResponseWriter, r *http.Request, status int, data adminPageData) {
	if data.Page == "" {
		data.Page = "dashboard"
	}
	switch data.Page {
	case "apps":
		data.PageTitle = "软件管理"
		data.PageSummary = "创建和查看独立的软件更新模块。"
	case "publish":
		data.PageTitle = "发布更新"
		data.PageSummary = "选择软件、填写版本信息并上传任意类型的文件。"
	case "history":
		data.PageTitle = "版本历史"
		data.PageSummary = "查看当前版本和所有历史发布记录。"
	case "logs":
		data.PageTitle = "下载日志"
		data.PageSummary = "按软件模块切换、筛选和查询全部下载记录。"
	case "settings":
		data.PageTitle = "系统设置"
		data.PageSummary = "管理后台登录安全。"
	default:
		data.Page = "dashboard"
		data.PageTitle = "概览"
		data.PageSummary = "查看软件、版本和下载服务的运行状态。"
	}
	apps, defaultAppID := s.store.listApps()
	data.AppCount = len(apps)
	for _, app := range apps {
		downloadURL := "/download/" + app.ID
		view := adminApplicationView{
			ID: app.ID, Name: app.Name, CreatedAt: app.CreatedAt,
			VersionURL:        "/api/version/" + app.ID,
			DownloadURL:       downloadURL,
			DirectDownloadURL: absoluteRequestURL(r, downloadURL),
			IsDefaultApp:      app.ID == defaultAppID,
			LogSelected:       app.ID == data.LogFilterApp,
		}
		if len(app.Releases) > 0 {
			view.HasRelease = true
			view.Current = app.Releases[0]
			data.ReleaseCount += len(app.Releases)
			view.Releases = make([]adminReleaseView, 0, len(app.Releases))
			for index, release := range app.Releases {
				releaseDownloadURL := "/download/" + app.ID + "/" + release.ID
				view.Releases = append(view.Releases, adminReleaseView{
					releaseMetadata:   release,
					IsCurrent:         index == 0,
					DownloadURL:       releaseDownloadURL,
					DirectDownloadURL: absoluteRequestURL(r, releaseDownloadURL),
				})
			}
		}
		data.Apps = append(data.Apps, view)
	}
	data.CSRFToken = s.csrfToken
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	if err := s.adminPage.Execute(w, data); err != nil {
		log.Printf("render admin: %v", err)
	}
}

func (s *adminServer) renderLogin(w http.ResponseWriter, status int, data loginPageData) {
	data.CSRFToken = s.csrfToken
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	if err := s.loginPage.Execute(w, data); err != nil {
		log.Printf("render login: %v", err)
	}
}

func (s *adminServer) requireAdmin(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.requestAuthenticated(r) {
			if r.Method == http.MethodGet {
				http.Redirect(w, r, "/admin/login", http.StatusSeeOther)
			} else {
				http.Error(w, "登录会话已失效", http.StatusUnauthorized)
			}
			return
		}
		next(w, r)
	}
}

func (s *adminServer) verifyCredentials(username, password string) bool {
	s.credentialMu.RLock()
	defer s.credentialMu.RUnlock()
	userOK := subtle.ConstantTimeCompare([]byte(username), []byte(s.adminUser)) == 1
	passOK := subtle.ConstantTimeCompare(hashAdminPassword(password, s.adminSalt), s.adminPassHash) == 1
	return userOK && passOK
}

func (s *adminServer) createSession() (string, error) {
	token, err := randomToken()
	if err != nil {
		return "", err
	}
	now := time.Now()
	s.sessionMu.Lock()
	for existingToken, expiresAt := range s.sessions {
		if !expiresAt.After(now) {
			delete(s.sessions, existingToken)
		}
	}
	s.sessions[token] = now.Add(sessionLifetime)
	s.sessionMu.Unlock()
	return token, nil
}

func (s *adminServer) requestAuthenticated(r *http.Request) bool {
	cookie, err := r.Cookie(sessionCookieName)
	if err != nil || cookie.Value == "" {
		return false
	}
	now := time.Now()
	s.sessionMu.Lock()
	expiresAt, ok := s.sessions[cookie.Value]
	if ok && !expiresAt.After(now) {
		delete(s.sessions, cookie.Value)
		ok = false
	}
	s.sessionMu.Unlock()
	return ok
}

func (s *adminServer) clearAllSessions() {
	s.sessionMu.Lock()
	s.sessions = make(map[string]time.Time)
	s.sessionMu.Unlock()
}

func (s *adminServer) setSessionCookie(w http.ResponseWriter, r *http.Request, token string, maxAge int) {
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    token,
		Path:     "/admin",
		MaxAge:   maxAge,
		HttpOnly: true,
		Secure:   r.TLS != nil,
		SameSite: http.SameSiteStrictMode,
	})
}

func (s *adminServer) clearSessionCookie(w http.ResponseWriter, r *http.Request) {
	s.setSessionCookie(w, r, "", -1)
}

func (s *adminServer) verifyPassword(password string) bool {
	s.credentialMu.RLock()
	defer s.credentialMu.RUnlock()
	return subtle.ConstantTimeCompare(hashAdminPassword(password, s.adminSalt), s.adminPassHash) == 1
}

func (s *adminServer) changePassword(password string) error {
	s.credentialMu.Lock()
	defer s.credentialMu.Unlock()
	salt := make([]byte, 32)
	if _, err := rand.Read(salt); err != nil {
		return err
	}
	credentials := adminCredentials{
		Username:     s.adminUser,
		Salt:         salt,
		PasswordHash: hashAdminPassword(password, salt),
		UpdatedAt:    time.Now().UTC(),
	}
	if err := writeJSONAtomic(s.credentials, credentials); err != nil {
		return err
	}
	s.adminSalt = salt
	s.adminPassHash = credentials.PasswordHash
	return nil
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; script-src 'self'; form-action 'self'; base-uri 'none'; frame-ancestors 'none'")
		next.ServeHTTP(w, r)
	})
}

func openDownloadLogStore(path string) (*downloadLogStore, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o640)
	if err != nil {
		return nil, err
	}
	if err := file.Close(); err != nil {
		return nil, err
	}
	store := &downloadLogStore{path: path}
	store.mu.Lock()
	entries, err := store.readAllLocked()
	if err == nil {
		store.count = len(entries)
		if store.count > maxDownloadLogEntries {
			err = store.compactLocked(entries)
		}
	}
	store.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return store, nil
}

func (s *downloadLogStore) append(entry downloadLogEntry) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	body, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	file, err := os.OpenFile(s.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o640)
	if err != nil {
		return err
	}
	if _, err := file.Write(append(body, '\n')); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	s.count++
	if s.count >= compactDownloadLogsAt {
		entries, err := s.readAllLocked()
		if err != nil {
			return err
		}
		return s.compactLocked(entries)
	}
	return nil
}

func (s *downloadLogStore) query(filter downloadLogFilter, limit int) ([]downloadLogEntry, int, int, int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entries, err := s.readAllLocked()
	if err != nil {
		return nil, 0, 0, 0, err
	}
	if limit <= 0 || limit > maxDownloadLogResults {
		limit = maxDownloadLogResults
	}
	query := strings.ToLower(strings.TrimSpace(filter.Query))
	results := make([]downloadLogEntry, 0, min(limit, len(entries)))
	total := 0
	successCount := 0
	failureCount := 0
	for index := len(entries) - 1; index >= 0; index-- {
		entry := entries[index]
		if filter.AppID != "" && entry.AppID != filter.AppID {
			continue
		}
		if query != "" && !downloadLogContains(entry, query) {
			continue
		}
		if entry.Success {
			successCount++
		} else {
			failureCount++
		}
		if filter.Result == "success" && !entry.Success {
			continue
		}
		if filter.Result == "failure" && entry.Success {
			continue
		}
		total++
		if len(results) < limit {
			results = append(results, entry)
		}
	}
	return results, total, successCount, failureCount, nil
}

func (s *downloadLogStore) readAllLocked() ([]downloadLogEntry, error) {
	file, err := os.Open(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer file.Close()
	entries := make([]downloadLogEntry, 0, s.count)
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 64<<10), 1<<20)
	for scanner.Scan() {
		var entry downloadLogEntry
		if err := json.Unmarshal(scanner.Bytes(), &entry); err != nil {
			continue
		}
		entries = append(entries, entry)
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return entries, nil
}

func (s *downloadLogStore) compactLocked(entries []downloadLogEntry) error {
	if len(entries) > maxDownloadLogEntries {
		entries = entries[len(entries)-maxDownloadLogEntries:]
	}
	temporaryPath := s.path + ".tmp"
	file, err := os.OpenFile(temporaryPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o640)
	if err != nil {
		return err
	}
	encoder := json.NewEncoder(file)
	for _, entry := range entries {
		if err := encoder.Encode(entry); err != nil {
			_ = file.Close()
			_ = os.Remove(temporaryPath)
			return err
		}
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		_ = os.Remove(temporaryPath)
		return err
	}
	if err := file.Close(); err != nil {
		_ = os.Remove(temporaryPath)
		return err
	}
	if err := replaceFile(temporaryPath, s.path); err != nil {
		_ = os.Remove(temporaryPath)
		return err
	}
	s.count = len(entries)
	return nil
}

func downloadLogContains(entry downloadLogEntry, query string) bool {
	fields := []string{
		entry.SourceIP, entry.AppID, entry.AppName, entry.Version, entry.ReleaseID,
		entry.FileName, entry.Category, entry.RequestPath, entry.UserAgent, entry.Error,
		strconv.Itoa(entry.StatusCode),
	}
	for _, field := range fields {
		if strings.Contains(strings.ToLower(field), query) {
			return true
		}
	}
	return false
}

func truncateLogText(value string, limit int) string {
	if limit <= 0 || len(value) <= limit {
		return value
	}
	return value[:limit]
}

func requestSourceIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(strings.TrimSpace(r.RemoteAddr))
	if err == nil && host != "" {
		return host
	}
	return strings.TrimSpace(r.RemoteAddr)
}

func newDownloadLogID() string {
	token, err := randomToken()
	if err == nil {
		return token[:16]
	}
	return strconv.FormatInt(time.Now().UnixNano(), 10)
}

func openReleaseStore(dir string) (*releaseStore, error) {
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Join(absDir, "files"), 0o755); err != nil {
		return nil, err
	}
	store := &releaseStore{
		dir:      absDir,
		metadata: filepath.Join(absDir, "catalog.json"),
		catalog:  releaseCatalog{SchemaVersion: 1, Apps: make([]applicationMetadata, 0)},
	}
	body, err := os.ReadFile(store.metadata)
	if errors.Is(err, os.ErrNotExist) {
		legacyPath := filepath.Join(absDir, "release.json")
		legacyBody, legacyErr := os.ReadFile(legacyPath)
		if errors.Is(legacyErr, os.ErrNotExist) {
			return store, nil
		}
		if legacyErr != nil {
			return nil, legacyErr
		}
		var legacy releaseMetadata
		if err := json.Unmarshal(legacyBody, &legacy); err != nil {
			return nil, fmt.Errorf("release.json 格式错误: %w", err)
		}
		if legacy.Version == "" || legacy.StoredName == "" {
			return nil, errors.New("release.json 缺少版本或文件信息")
		}
		if legacy.ID == "" {
			legacy.ID = legacyReleaseID(legacy)
		}
		now := legacy.UpdatedAt
		if now.IsZero() {
			now = time.Now().UTC()
			legacy.UpdatedAt = now
		}
		store.catalog.DefaultAppID = "default"
		store.catalog.Apps = append(store.catalog.Apps, applicationMetadata{
			ID: "default", Name: "默认软件", CreatedAt: now, UpdatedAt: now,
			Releases: []releaseMetadata{legacy},
		})
		if err := writeJSONAtomic(store.metadata, store.catalog); err != nil {
			return nil, fmt.Errorf("迁移 release.json 失败: %w", err)
		}
		return store, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(body, &store.catalog); err != nil {
		return nil, fmt.Errorf("catalog.json 格式错误: %w", err)
	}
	if err := validateCatalog(store.catalog); err != nil {
		return nil, fmt.Errorf("catalog.json 内容无效: %w", err)
	}
	return store, nil
}

func legacyReleaseID(release releaseMetadata) string {
	if !release.UpdatedAt.IsZero() {
		return strconv.FormatInt(release.UpdatedAt.UnixNano(), 10)
	}
	sum := sha256.Sum256([]byte(release.StoredName))
	return hex.EncodeToString(sum[:8])
}

func validateCatalog(catalog releaseCatalog) error {
	if catalog.SchemaVersion != 1 {
		return fmt.Errorf("不支持的数据版本 %d", catalog.SchemaVersion)
	}
	seenApps := make(map[string]bool, len(catalog.Apps))
	defaultFound := catalog.DefaultAppID == ""
	for _, app := range catalog.Apps {
		if err := validateAppID(app.ID); err != nil {
			return err
		}
		if strings.TrimSpace(app.Name) == "" {
			return fmt.Errorf("软件 %q 缺少名称", app.ID)
		}
		if seenApps[app.ID] {
			return fmt.Errorf("软件标识 %q 重复", app.ID)
		}
		seenApps[app.ID] = true
		if app.ID == catalog.DefaultAppID {
			defaultFound = true
		}
		seenReleases := make(map[string]bool, len(app.Releases))
		for _, release := range app.Releases {
			if release.ID == "" || release.Version == "" || release.StoredName == "" {
				return fmt.Errorf("软件 %q 存在字段不完整的版本", app.ID)
			}
			if seenReleases[release.ID] {
				return fmt.Errorf("软件 %q 的版本记录 %q 重复", app.ID, release.ID)
			}
			seenReleases[release.ID] = true
		}
	}
	if !defaultFound {
		return fmt.Errorf("默认软件 %q 不存在", catalog.DefaultAppID)
	}
	return nil
}

type adminCredentials struct {
	Username     string    `json:"username"`
	Salt         []byte    `json:"salt"`
	PasswordHash []byte    `json:"password_hash"`
	UpdatedAt    time.Time `json:"updated_at"`
}

func loadAdminCredentials(path, username, password string) (adminCredentials, error) {
	body, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		if err := validateAdminPassword(password); err != nil {
			return adminCredentials{}, fmt.Errorf("初始密码无效: %w", err)
		}
		credentials, err := newAdminCredentials(username, password)
		if err != nil {
			return adminCredentials{}, err
		}
		if err := writeJSONAtomic(path, credentials); err != nil {
			return adminCredentials{}, err
		}
		return credentials, nil
	}
	if err != nil {
		return adminCredentials{}, err
	}
	var credentials adminCredentials
	if err := json.Unmarshal(body, &credentials); err != nil {
		return adminCredentials{}, fmt.Errorf("credentials.json 格式错误: %w", err)
	}
	if credentials.Username == "" || len(credentials.Salt) < 16 || len(credentials.PasswordHash) != sha256.Size {
		return adminCredentials{}, errors.New("credentials.json 凭据字段无效")
	}
	return credentials, nil
}

func newAdminCredentials(username, password string) (adminCredentials, error) {
	if strings.TrimSpace(username) == "" {
		return adminCredentials{}, errors.New("管理员账号不能为空")
	}
	salt := make([]byte, 32)
	if _, err := rand.Read(salt); err != nil {
		return adminCredentials{}, err
	}
	return adminCredentials{
		Username:     username,
		Salt:         salt,
		PasswordHash: hashAdminPassword(password, salt),
		UpdatedAt:    time.Now().UTC(),
	}, nil
}

func hashAdminPassword(password string, salt []byte) []byte {
	hash := sha256.New()
	_, _ = hash.Write(salt)
	_, _ = hash.Write([]byte(password))
	return hash.Sum(nil)
}

func validateAdminPassword(password string) error {
	if len(password) < 8 {
		return errors.New("密码至少需要 8 个字符")
	}
	if len(password) > 128 {
		return errors.New("密码不能超过 128 个字符")
	}
	if strings.ContainsAny(password, "\r\n") {
		return errors.New("密码不能包含换行")
	}
	return nil
}

func (s *releaseStore) listApps() ([]applicationMetadata, string) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	apps := make([]applicationMetadata, len(s.catalog.Apps))
	for index, app := range s.catalog.Apps {
		apps[index] = app
		apps[index].Releases = append([]releaseMetadata(nil), app.Releases...)
	}
	return apps, s.catalog.DefaultAppID
}

func (s *releaseStore) createApp(appID, name string) (applicationMetadata, error) {
	appID = strings.ToLower(strings.TrimSpace(appID))
	name = strings.TrimSpace(name)
	if err := validateAppID(appID); err != nil {
		return applicationMetadata{}, err
	}
	if name == "" || len([]rune(name)) > 80 || strings.ContainsAny(name, "\r\n") {
		return applicationMetadata{}, errors.New("软件名称不能为空、换行或超过 80 个字符")
	}

	s.publishMu.Lock()
	defer s.publishMu.Unlock()
	s.mu.RLock()
	updated := cloneCatalog(s.catalog)
	s.mu.RUnlock()
	for _, app := range updated.Apps {
		if app.ID == appID {
			return applicationMetadata{}, fmt.Errorf("软件标识 %q 已存在", appID)
		}
	}
	now := time.Now().UTC()
	app := applicationMetadata{ID: appID, Name: name, CreatedAt: now, UpdatedAt: now, Releases: make([]releaseMetadata, 0)}
	updated.Apps = append(updated.Apps, app)
	if updated.DefaultAppID == "" {
		updated.DefaultAppID = appID
	}
	if err := writeJSONAtomic(s.metadata, updated); err != nil {
		return applicationMetadata{}, fmt.Errorf("保存软件信息失败: %w", err)
	}
	s.mu.Lock()
	s.catalog = updated
	s.mu.Unlock()
	return app, nil
}

func validateAppID(appID string) error {
	if appID == "" || len(appID) > 64 {
		return errors.New("软件标识不能为空或超过 64 个字符")
	}
	if appID == "update" {
		return errors.New("软件标识 update 为系统保留值")
	}
	for index, r := range appID {
		valid := r >= 'a' && r <= 'z' || r >= '0' && r <= '9'
		if index > 0 {
			valid = valid || r == '-' || r == '_'
		}
		if !valid {
			return errors.New("软件标识只能使用小写字母、数字、连字符和下划线，且必须以字母或数字开头")
		}
	}
	return nil
}

func cloneCatalog(catalog releaseCatalog) releaseCatalog {
	result := catalog
	result.Apps = make([]applicationMetadata, len(catalog.Apps))
	for index, app := range catalog.Apps {
		result.Apps[index] = app
		result.Apps[index].Releases = append([]releaseMetadata(nil), app.Releases...)
	}
	return result
}

func (s *releaseStore) resolveAppIDLocked(appID string) string {
	appID = strings.ToLower(strings.TrimSpace(appID))
	if appID == "" {
		return s.catalog.DefaultAppID
	}
	return appID
}

func (s *releaseStore) currentRelease(appID string) (applicationMetadata, releaseMetadata, bool) {
	return s.release(appID, "")
}

func (s *releaseStore) release(appID, releaseID string) (applicationMetadata, releaseMetadata, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	appID = s.resolveAppIDLocked(appID)
	for _, app := range s.catalog.Apps {
		if app.ID != appID {
			continue
		}
		if len(app.Releases) == 0 {
			return app, releaseMetadata{}, false
		}
		if releaseID == "" {
			return app, app.Releases[0], true
		}
		for _, release := range app.Releases {
			if release.ID == releaseID {
				return app, release, true
			}
		}
		return app, releaseMetadata{}, false
	}
	return applicationMetadata{}, releaseMetadata{}, false
}

func (s *releaseStore) publish(appID, version, releaseNotes, fileName string, source io.Reader) (releaseMetadata, error) {
	appID = strings.ToLower(strings.TrimSpace(appID))
	if version == "" || len(version) > 64 || strings.ContainsAny(version, "\r\n") {
		return releaseMetadata{}, errors.New("版本号不能为空、换行或超过 64 个字符")
	}
	releaseNotes = strings.TrimSpace(releaseNotes)
	if releaseNotes == "" || len([]byte(releaseNotes)) > 16<<10 {
		return releaseMetadata{}, errors.New("更新说明不能为空或超过 16 KiB")
	}
	fileName = strings.TrimSpace(fileName)
	if fileName == "" || strings.ContainsAny(fileName, "/\\") || fileName == "." || fileName == ".." {
		return releaseMetadata{}, errors.New("更新文件名无效")
	}
	s.publishMu.Lock()
	defer s.publishMu.Unlock()
	s.mu.RLock()
	updated := cloneCatalog(s.catalog)
	resolvedAppID := s.resolveAppIDLocked(appID)
	s.mu.RUnlock()
	appIndex := -1
	for index, app := range updated.Apps {
		if app.ID == resolvedAppID {
			appIndex = index
			break
		}
	}
	if appIndex < 0 {
		return releaseMetadata{}, errors.New("请选择已创建的软件")
	}
	filesDir := filepath.Join(s.dir, "files")
	temp, err := os.CreateTemp(filesDir, ".upload-*")
	if err != nil {
		return releaseMetadata{}, fmt.Errorf("创建临时文件失败: %w", err)
	}
	tempPath := temp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tempPath)
		}
	}()

	written, err := io.Copy(temp, io.LimitReader(source, maxUploadSize+1))
	if err != nil {
		_ = temp.Close()
		return releaseMetadata{}, fmt.Errorf("保存上传文件失败: %w", err)
	}
	if written == 0 {
		_ = temp.Close()
		return releaseMetadata{}, errors.New("更新文件不能为空")
	}
	if written > maxUploadSize {
		_ = temp.Close()
		return releaseMetadata{}, errors.New("更新文件不能超过 512 MiB")
	}
	if err := temp.Sync(); err != nil {
		_ = temp.Close()
		return releaseMetadata{}, err
	}
	if err := temp.Close(); err != nil {
		return releaseMetadata{}, err
	}

	now := time.Now().UTC()
	releaseID := strconv.FormatInt(now.UnixNano(), 10)
	storedName := resolvedAppID + "-" + releaseID + "-update.bin"
	storedPath := filepath.Join(filesDir, storedName)
	if err := os.Rename(tempPath, storedPath); err != nil {
		return releaseMetadata{}, fmt.Errorf("提交上传文件失败: %w", err)
	}
	cleanup = false
	newRelease := releaseMetadata{
		ID: releaseID, Version: version, ReleaseNotes: releaseNotes,
		FileName: fileName, StoredName: storedName, Size: written, UpdatedAt: now,
	}
	updated.Apps[appIndex].UpdatedAt = now
	updated.Apps[appIndex].Releases = append([]releaseMetadata{newRelease}, updated.Apps[appIndex].Releases...)
	if err := writeJSONAtomic(s.metadata, updated); err != nil {
		_ = os.Remove(storedPath)
		return releaseMetadata{}, fmt.Errorf("保存版本信息失败: %w", err)
	}
	s.mu.Lock()
	s.catalog = updated
	s.mu.Unlock()
	return newRelease, nil
}

func writeJSONAtomic(path string, value any) error {
	temp, err := os.CreateTemp(filepath.Dir(path), ".release-*.json")
	if err != nil {
		return err
	}
	tempPath := temp.Name()
	cleanup := true
	defer func() {
		_ = temp.Close()
		if cleanup {
			_ = os.Remove(tempPath)
		}
	}()
	encoder := json.NewEncoder(temp)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(value); err != nil {
		return err
	}
	if err := temp.Sync(); err != nil {
		return err
	}
	if err := temp.Close(); err != nil {
		return err
	}
	if err := replaceFile(tempPath, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func randomToken() (string, error) {
	value := make([]byte, 32)
	if _, err := rand.Read(value); err != nil {
		return "", err
	}
	return hex.EncodeToString(value), nil
}

func displayAddress(address string) string {
	if strings.HasPrefix(address, ":") {
		return "127.0.0.1" + address
	}
	return address
}

func absoluteRequestURL(r *http.Request, path string) string {
	host := strings.TrimSpace(r.Host)
	if host == "" {
		return path
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	return scheme + "://" + host + path
}

func asciiDownloadName(name string) string {
	var result strings.Builder
	for _, r := range name {
		if r >= 32 && r <= 126 && r != '"' && r != '\\' {
			result.WriteRune(r)
		} else {
			result.WriteByte('_')
		}
	}
	if result.Len() == 0 {
		return "update.bin"
	}
	return result.String()
}

const adminHTML = `<!doctype html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<title>{{.PageTitle}} - 下载更新管理</title>
<style>
*{box-sizing:border-box}html,body{margin:0;min-height:100%;background:#f3f5f7;color:#20252b;font:14px/1.55 system-ui,-apple-system,"Segoe UI","Microsoft YaHei",sans-serif;letter-spacing:0}.shell{min-height:100vh;display:grid;grid-template-columns:236px minmax(0,1fr)}.sidebar{position:sticky;top:0;height:100vh;background:#20252b;color:#fff;padding:24px 16px 18px;display:flex;flex-direction:column}.brand{padding:0 10px 22px;border-bottom:1px solid #394149}.brand strong{display:block;font-size:17px}.brand span{display:block;color:#aeb7bf;font-size:12px;margin-top:3px}.nav{display:grid;gap:5px;padding:20px 0}.nav a{display:block;color:#cbd2d8;text-decoration:none;font-weight:600;padding:10px 12px;border-left:3px solid transparent;border-radius:3px}.nav a:hover{background:#2b3239;color:#fff}.nav a.active{background:#303a3f;color:#fff;border-left-color:#4caf8d}.sidebar-foot{margin-top:auto;border-top:1px solid #394149;padding-top:16px}.service{color:#aeb7bf;font-size:12px;margin:0 10px 13px}.service b{color:#8cd3bb}.logout{width:100%;border:1px solid #59646d;background:transparent;color:#fff;border-radius:4px;padding:10px 12px;font:600 13px/1 inherit;cursor:pointer}.logout:hover{background:#303840}.content{min-width:0}.topbar{min-height:82px;background:#fff;border-bottom:1px solid #dce1e6;padding:18px 30px;display:flex;align-items:center}.topbar h1{font-size:21px;margin:0}.topbar p{margin:3px 0 0;color:#68727d}.workspace{width:min(1160px,calc(100% - 48px));margin:24px auto 48px}.summary{display:grid;grid-template-columns:repeat(3,minmax(0,1fr));border:1px solid #dce1e6;background:#fff;border-radius:6px;margin-bottom:20px}.metric{padding:17px 19px;border-right:1px solid #e6eaee}.metric:last-child{border:0}.label{display:block;color:#68727d;font-size:12px;margin-bottom:4px}.value{font-size:20px;font-weight:700;overflow-wrap:anywhere}.panel,.app{background:#fff;border:1px solid #dce1e6;border-radius:6px;padding:21px;margin-bottom:20px}.panel-head{display:flex;align-items:flex-start;justify-content:space-between;gap:18px;margin-bottom:18px}.panel h2{font-size:17px;margin:0}.sub{margin:3px 0 0;color:#68727d}.form-grid{display:grid;grid-template-columns:1fr 1fr;gap:0 18px}.field{margin:0 0 16px}.field.full{grid-column:1/-1}label{font-weight:650;display:block;margin-bottom:6px}input[type=text],input[type=search],input[type=password],input[type=file],select,textarea{width:100%;min-height:42px;border:1px solid #bfc7cf;border-radius:4px;background:#fff;padding:9px 11px;font:inherit}textarea{min-height:118px;resize:vertical}input:focus,select:focus,textarea:focus{outline:2px solid #2a8068;outline-offset:1px;border-color:#2a8068}.help{font-size:12px;color:#747e88;margin-top:5px}.actions{display:flex;align-items:center;gap:10px;margin-top:5px;flex-wrap:wrap}.button,button.primary{display:inline-block;border:0;border-radius:4px;background:#23715d;color:#fff;text-decoration:none;font:650 14px/1 inherit;padding:12px 18px;cursor:pointer}.button:hover,button.primary:hover{background:#195b4a}.button.secondary{background:#4a5660}.button.secondary:hover{background:#35414a}button:disabled{background:#9ca6ae;cursor:not-allowed}.copy-button{border:1px solid #8aa89f;border-radius:4px;background:#fff;color:#176a58;padding:6px 9px;font:650 12px/1 inherit;cursor:pointer;white-space:nowrap}.copy-button:hover{background:#edf7f4}.copy-status{font-size:12px;color:#23715d;min-height:18px}.notice{border-left:4px solid #23715d;background:#edf7f4;padding:11px 13px;margin-bottom:18px}.notice.error{border-color:#b54242;background:#fff0f0;color:#8c2e2e}.app{padding:0;overflow:hidden}.app-head{padding:16px 18px;background:#f8f9fa;border-bottom:1px solid #e2e6ea;display:flex;justify-content:space-between;gap:16px}.app-title{font-size:16px;font-weight:700}.app-id{color:#68727d;font-size:12px;margin-top:2px}.tag{display:inline-block;border:1px solid #8ba99f;color:#205f50;border-radius:3px;padding:2px 6px;font-size:11px;margin-left:7px;vertical-align:2px}.app-body{padding:17px 18px}.current{display:grid;grid-template-columns:110px minmax(150px,1fr) 130px 160px;gap:14px;border-bottom:1px solid #e6eaee;padding-bottom:15px;margin-bottom:15px}.datum strong{display:block;overflow-wrap:anywhere}.notes{white-space:pre-wrap;overflow-wrap:anywhere}.endpoints{display:flex;align-items:center;gap:18px;flex-wrap:wrap;margin-bottom:15px}.endpoints code{background:#eef1f4;border-radius:3px;padding:3px 6px;overflow-wrap:anywhere}.table-wrap{overflow-x:auto}table{width:100%;border-collapse:collapse;font-size:13px}th,td{text-align:left;padding:10px 9px;border-bottom:1px solid #e6eaee;vertical-align:top}th{color:#5e6872;background:#f8f9fa;font-weight:650;white-space:nowrap}tr:last-child td{border-bottom:0}td.note{max-width:330px;white-space:pre-wrap;overflow-wrap:anywhere}a{color:#176a58;font-weight:650}a:hover{text-decoration:none}.empty{color:#7d8791;padding:12px 0}.password-fields{display:grid;grid-template-columns:repeat(3,minmax(0,1fr));gap:18px}.quick-actions{display:flex;gap:10px;flex-wrap:wrap}.status{display:inline-block;color:#205f50;background:#e8f5f0;border:1px solid #b6d9cd;border-radius:3px;padding:2px 7px;font-size:12px}.status.failure{color:#8c2e2e;background:#fff0f0;border-color:#e1b1b1}.muted{color:#7d8791}.log-filter{display:grid;grid-template-columns:minmax(180px,1fr) minmax(150px,.7fr) minmax(230px,1.5fr) auto;gap:14px;align-items:end}.log-filter .field{margin:0}.log-filter .actions{margin:0}.log-meta{white-space:nowrap;color:#68727d;font-size:12px}.log-error{max-width:240px;color:#8c2e2e;overflow-wrap:anywhere}.log-source{white-space:nowrap}.log-source .label{white-space:normal;max-width:220px;overflow-wrap:anywhere}@media(max-width:920px){.log-filter{grid-template-columns:1fr 1fr}.log-filter .actions{grid-column:1/-1}}@media(max-width:820px){.shell{grid-template-columns:minmax(0,1fr)}.sidebar{position:sticky;z-index:2;height:auto;padding:12px 16px}.brand{padding:0 0 11px;border:0}.brand span,.service{display:none}.nav{display:flex;overflow-x:auto;padding:0;gap:3px}.nav a{white-space:nowrap;border-left:0;border-bottom:3px solid transparent;padding:9px 11px}.nav a.active{border-left:0;border-bottom-color:#4caf8d}.sidebar-foot{position:absolute;right:16px;top:12px;border:0;padding:0;margin:0}.logout{width:auto;padding:8px 11px}.topbar{min-height:70px;padding:14px 20px}.workspace{width:min(100% - 28px,1160px);margin-top:18px}.summary,.form-grid,.password-fields{grid-template-columns:1fr}.metric{border-right:0;border-bottom:1px solid #e6eaee}.field.full{grid-column:auto}.current{grid-template-columns:1fr 1fr}.panel{padding:18px}.app-head{align-items:flex-start;flex-direction:column}.brand strong{padding-right:92px}}@media(max-width:460px){.topbar p{display:none}.current{grid-template-columns:1fr}.panel-head{display:block}.panel-head .button{margin-top:12px}.log-filter{grid-template-columns:1fr}.log-filter .actions{grid-column:auto}.nav{overflow-x:auto;justify-content:flex-start}.nav a{padding:9px 8px;font-size:13px}}
</style>
</head>
<body>
<div class="shell">
  <aside class="sidebar">
    <div class="brand"><strong>下载更新管理</strong><span>多软件发布中心</span></div>
    <nav class="nav" aria-label="管理菜单">
      <a href="/admin/"{{if eq .Page "dashboard"}} class="active" aria-current="page"{{end}}>概览</a>
      <a href="/admin/apps"{{if eq .Page "apps"}} class="active" aria-current="page"{{end}}>软件管理</a>
      <a href="/admin/publish"{{if eq .Page "publish"}} class="active" aria-current="page"{{end}}>发布更新</a>
      <a href="/admin/history"{{if eq .Page "history"}} class="active" aria-current="page"{{end}}>版本历史</a>
      <a href="/admin/logs"{{if eq .Page "logs"}} class="active" aria-current="page"{{end}}>下载日志</a>
      <a href="/admin/settings"{{if eq .Page "settings"}} class="active" aria-current="page"{{end}}>系统设置</a>
    </nav>
    <div class="sidebar-foot"><div class="service"><b>服务正常</b><br>文件类型不受限制</div><form method="post" action="/admin/logout"><input type="hidden" name="csrf_token" value="{{.CSRFToken}}"><button class="logout" type="submit">退出登录</button></form></div>
  </aside>
  <div class="content">
    <header class="topbar"><div><h1>{{.PageTitle}}</h1><p>{{.PageSummary}}</p></div></header>
    <main class="workspace">
      {{if .Message}}<div class="notice{{if .IsError}} error{{end}}">{{.Message}}</div>{{end}}

      {{if eq .Page "dashboard"}}
      <section class="summary">
        <div class="metric"><span class="label">软件数量</span><div class="value">{{.AppCount}}</div></div>
        <div class="metric"><span class="label">版本记录</span><div class="value">{{.ReleaseCount}}</div></div>
        <div class="metric"><span class="label">单文件上限</span><div class="value">512 MiB</div></div>
      </section>
      <section class="panel">
        <div class="panel-head"><div><h2>软件状态</h2><p class="sub">当前已配置的软件和发布状态。</p></div><div class="quick-actions"><a class="button secondary" href="/admin/apps">管理软件</a><a class="button" href="/admin/publish">发布更新</a></div></div>
        <div class="table-wrap"><table><thead><tr><th>软件</th><th>标识</th><th>当前版本</th><th>当前文件</th><th>版本 API</th><th>直连</th></tr></thead><tbody>{{range .Apps}}<tr><td><strong>{{.Name}}</strong>{{if .IsDefaultApp}} <span class="tag">默认</span>{{end}}</td><td>{{.ID}}</td><td>{{if .HasRelease}}{{.Current.Version}}{{else}}<span class="muted">尚未发布</span>{{end}}</td><td>{{if .HasRelease}}{{.Current.FileName}}{{else}}<span class="muted">无</span>{{end}}</td><td><code>{{.VersionURL}}</code></td><td>{{if .HasRelease}}<button class="copy-button" type="button" data-copy-url="{{.DirectDownloadURL}}" title="复制当前版本直连">复制直连</button>{{else}}<span class="muted">尚未发布</span>{{end}}</td></tr>{{else}}<tr><td colspan="6" class="empty">还没有软件更新模块。</td></tr>{{end}}</tbody></table></div>
      </section>
      {{end}}

      {{if eq .Page "apps"}}
      <section class="panel">
        <div class="panel-head"><div><h2>创建软件</h2><p class="sub">每个软件拥有独立版本接口、文件和历史记录。</p></div></div>
        <form method="post" action="/admin/apps">
          <input type="hidden" name="csrf_token" value="{{.CSRFToken}}">
          <div class="form-grid"><div class="field"><label for="app_name">软件名称</label><input id="app_name" name="app_name" type="text" maxlength="80" required placeholder="例如 收银客户端"></div><div class="field"><label for="app_id">软件标识</label><input id="app_id" name="app_id" type="text" maxlength="64" pattern="[a-z0-9][a-z0-9_-]*" required placeholder="例如 cashier"><div class="help">只能使用小写字母、数字、- 和 _。</div></div></div>
          <div class="actions"><button class="primary" type="submit">创建软件</button></div>
        </form>
      </section>
      <section class="panel">
        <div class="panel-head"><div><h2>已有软件</h2><p class="sub">共 {{.AppCount}} 个软件更新模块。</p></div></div>
        <div class="table-wrap"><table><thead><tr><th>名称</th><th>标识</th><th>当前版本</th><th>版本 API</th><th>下载地址</th><th>直连</th></tr></thead><tbody>{{range .Apps}}<tr><td><strong>{{.Name}}</strong>{{if .IsDefaultApp}} <span class="tag">默认</span>{{end}}</td><td>{{.ID}}</td><td>{{if .HasRelease}}{{.Current.Version}}{{else}}<span class="muted">尚未发布</span>{{end}}</td><td><code>{{.VersionURL}}</code></td><td><code>{{.DownloadURL}}</code></td><td>{{if .HasRelease}}<button class="copy-button" type="button" data-copy-url="{{.DirectDownloadURL}}" title="复制当前版本直连">复制直连</button>{{else}}<span class="muted">尚未发布</span>{{end}}</td></tr>{{else}}<tr><td colspan="6" class="empty">还没有软件更新模块。</td></tr>{{end}}</tbody></table></div>
      </section>
      {{end}}

      {{if eq .Page "publish"}}
      <section class="panel">
        <div class="panel-head"><div><h2>发布新版本</h2><p class="sub">上传后的文件会成为所选软件的当前下载文件。</p></div></div>
        <form method="post" action="/admin/publish" enctype="multipart/form-data">
          <input type="hidden" name="csrf_token" value="{{.CSRFToken}}">
          <div class="form-grid">
            <div class="field"><label for="publish_app_id">目标软件</label><select id="publish_app_id" name="app_id" required {{if not .Apps}}disabled{{end}}><option value="">请选择软件</option>{{range .Apps}}<option value="{{.ID}}">{{.Name}} ({{.ID}})</option>{{end}}</select></div>
            <div class="field"><label for="version">版本号</label><input id="version" name="version" type="text" maxlength="64" required placeholder="例如 1.1.0"></div>
            <div class="field full"><label for="release_notes">更新说明</label><textarea id="release_notes" name="release_notes" maxlength="16384" required placeholder="填写本次新增、修复和变更内容"></textarea></div>
            <div class="field full"><label for="update_file">发布文件</label><input id="update_file" name="update_file" type="file" required><div class="help">支持 exe、txt、zip、7z、lrj 及其他任意文件，最大 512 MiB。</div></div>
          </div>
          <div class="actions"><button class="primary" type="submit" {{if not .Apps}}disabled{{end}}>上传并发布</button>{{if not .Apps}}<a class="button secondary" href="/admin/apps">先创建软件</a>{{end}}</div>
        </form>
      </section>
      {{end}}

      {{if eq .Page "history"}}
      {{range .Apps}}
      <section class="app">
        <div class="app-head"><div><div class="app-title">{{.Name}}{{if .IsDefaultApp}}<span class="tag">默认兼容入口</span>{{end}}</div><div class="app-id">标识：{{.ID}}</div></div><div>{{if .HasRelease}}当前版本 <strong>{{.Current.Version}}</strong>{{else}}<span class="muted">尚未发布</span>{{end}}</div></div>
        <div class="app-body">
          <div class="endpoints"><span>版本 API <code>{{.VersionURL}}</code></span><span>当前下载 <code>{{.DownloadURL}}</code></span>{{if .HasRelease}}<span>直连下载 <button class="copy-button" type="button" data-copy-url="{{.DirectDownloadURL}}" title="复制当前版本直连">复制直连</button></span>{{end}}</div>
          {{if .HasRelease}}
          <div class="current"><div class="datum"><span class="label">当前版本</span><strong>{{.Current.Version}}</strong></div><div class="datum"><span class="label">当前文件</span><strong>{{.Current.FileName}}</strong></div><div class="datum"><span class="label">文件大小</span><strong>{{.Current.Size}} 字节</strong></div><div class="datum"><span class="label">更新时间 (UTC)</span><strong>{{.Current.UpdatedAt.Format "2006-01-02 15:04:05"}}</strong></div></div>
          <div class="datum" style="margin-bottom:15px"><span class="label">当前更新说明</span><div class="notes">{{.Current.ReleaseNotes}}</div></div>
          <div class="table-wrap"><table><thead><tr><th>状态</th><th>版本</th><th>更新说明</th><th>更新时间 (UTC)</th><th>文件</th><th>直连</th></tr></thead><tbody>{{range .Releases}}<tr><td>{{if .IsCurrent}}<span class="status">当前</span>{{else}}历史{{end}}</td><td><strong>{{.Version}}</strong></td><td class="note">{{.ReleaseNotes}}</td><td>{{.UpdatedAt.Format "2006-01-02 15:04:05"}}</td><td>{{.FileName}}<br><span class="label">{{.Size}} 字节</span></td><td><button class="copy-button" type="button" data-copy-url="{{.DirectDownloadURL}}" title="复制该版本直连">复制直连</button></td></tr>{{end}}</tbody></table></div>
          {{else}}<div class="empty">该软件还没有版本记录。</div>{{end}}
        </div>
      </section>
      {{else}}<section class="panel"><div class="empty">还没有软件，请先到“软件管理”创建。</div></section>{{end}}
      {{end}}

      {{if eq .Page "logs"}}
      <section class="panel">
        <div class="panel-head"><div><h2>日志筛选</h2><p class="sub">切换软件模块后只查看该目录的下载记录。</p></div><div id="copy-status" class="copy-status" role="status" aria-live="polite"></div></div>
        <form class="log-filter" method="get" action="/admin/logs">
          <div class="field"><label for="log_app_id">软件模块</label><select id="log_app_id" name="app_id"><option value=""{{if not .LogFilterApp}} selected{{end}}>全部软件</option>{{range .Apps}}<option value="{{.ID}}"{{if .LogSelected}} selected{{end}}>{{.Name}} ({{.ID}})</option>{{end}}</select></div>
          <div class="field"><label for="log_result">下载结果</label><select id="log_result" name="result"><option value=""{{if not .LogFilterResult}} selected{{end}}>全部结果</option><option value="success"{{if .LogSuccessSelected}} selected{{end}}>成功</option><option value="failure"{{if .LogFailureSelected}} selected{{end}}>失败</option></select></div>
          <div class="field"><label for="log_query">关键词</label><input id="log_query" name="q" type="search" maxlength="160" value="{{.LogQuery}}" placeholder="IP、版本、文件、状态码"></div>
          <div class="actions"><button class="primary" type="submit">查询</button><a class="button secondary" href="/admin/logs">重置</a></div>
        </form>
      </section>
      <section class="summary">
        <div class="metric"><span class="label">匹配记录</span><div class="value">{{.LogTotal}}</div><div class="log-meta">当前显示 {{.LogShown}} 条</div></div>
        <div class="metric"><span class="label">成功记录</span><div class="value">{{.LogSuccessCount}}</div></div>
        <div class="metric"><span class="label">失败记录</span><div class="value">{{.LogFailureCount}}</div></div>
      </section>
      <section class="panel">
        <div class="panel-head"><div><h2>下载记录</h2><p class="sub">日志按最新时间排列，时间为 UTC。</p></div></div>
        <div class="table-wrap"><table><thead><tr><th>结果</th><th>时间</th><th>软件分类</th><th>版本/入口</th><th>来源 IP</th><th>HTTP/流量</th><th>耗时</th><th>详情</th></tr></thead><tbody>{{range .DownloadLogs}}<tr><td>{{if .Success}}<span class="status">成功</span>{{else}}<span class="status failure">失败</span>{{end}}</td><td>{{.StartedAt.Format "2006-01-02 15:04:05"}}</td><td><strong>{{if .AppName}}{{.AppName}}{{else}}{{.AppID}}{{end}}</strong><br><span class="label">标识 {{.AppID}}</span></td><td><strong>{{if .Version}}{{.Version}}{{else}}未知{{end}}</strong><br><span class="label">{{.Category}}</span></td><td class="log-source">{{.SourceIP}}<span class="label">{{.UserAgent}}</span></td><td>HTTP {{.StatusCode}}<br><span class="label">{{.BytesSent}} / {{.ExpectedSize}} 字节</span></td><td>{{.DurationMillis}} ms</td><td class="log-error">{{if .Error}}{{.Error}}{{else}}{{.FileName}}{{end}}</td></tr>{{else}}<tr><td colspan="8" class="empty">没有符合条件的下载日志。</td></tr>{{end}}</tbody></table></div>
      </section>
      {{end}}

      {{if eq .Page "settings"}}
      <section class="panel">
        <div class="panel-head"><div><h2>修改登录密码</h2><p class="sub">修改后所有现有登录会话会失效。</p></div></div>
        <form method="post" action="/admin/password">
          <input type="hidden" name="csrf_token" value="{{.CSRFToken}}">
          <div class="password-fields"><div class="field"><label for="current_password">当前密码</label><input id="current_password" name="current_password" type="password" autocomplete="current-password" required></div><div class="field"><label for="new_password">新密码</label><input id="new_password" name="new_password" type="password" minlength="8" maxlength="128" autocomplete="new-password" required></div><div class="field"><label for="confirm_password">确认新密码</label><input id="confirm_password" name="confirm_password" type="password" minlength="8" maxlength="128" autocomplete="new-password" required></div></div>
          <div class="actions"><button class="primary" type="submit">修改密码</button></div>
        </form>
      </section>
      {{end}}
    </main>
  </div>
</div>
<script src="/admin/assets/admin.js" defer></script>
</body>
</html>`

const adminJavaScript = `(function () {
  function fallbackCopy(text) {
    var input = document.createElement("textarea");
    input.value = text;
    input.setAttribute("readonly", "");
    input.style.position = "fixed";
    input.style.opacity = "0";
    document.body.appendChild(input);
    input.select();
    var copied = document.execCommand("copy");
    document.body.removeChild(input);
    return copied;
  }

  function showResult(button, copied) {
    var original = button.getAttribute("data-original-label") || button.textContent;
    button.setAttribute("data-original-label", original);
    button.textContent = copied ? "已复制" : "复制失败";
    var status = document.getElementById("copy-status");
    if (status) status.textContent = copied ? "直连已复制到剪贴板" : "复制失败，请重试";
    window.setTimeout(function () { button.textContent = original; }, 1600);
  }

  document.addEventListener("click", function (event) {
    var button = event.target.closest("[data-copy-url]");
    if (!button) return;
    var text = button.getAttribute("data-copy-url") || "";
    if (!text) return;
    if (navigator.clipboard && navigator.clipboard.writeText) {
      navigator.clipboard.writeText(text).then(function () {
        showResult(button, true);
      }).catch(function () {
        showResult(button, fallbackCopy(text));
      });
      return;
    }
    showResult(button, fallbackCopy(text));
  });
})();`

const loginHTML = `<!doctype html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<title>登录 - 热更新管理</title>
<style>
*{box-sizing:border-box}body{margin:0;min-height:100vh;background:#f4f6f8;color:#20252b;font:14px/1.5 system-ui,-apple-system,"Segoe UI","Microsoft YaHei",sans-serif;letter-spacing:0;display:grid;place-items:center}.login{width:min(390px,calc(100% - 32px));background:#fff;border:1px solid #dce1e6;border-radius:6px;padding:26px}.brand{font-size:19px;font-weight:700;margin:0 0 5px}.sub{color:#68727d;margin:0 0 22px}.field{margin-bottom:17px}label{display:block;font-weight:650;margin-bottom:7px}input{width:100%;min-height:43px;border:1px solid #bfc7cf;border-radius:4px;padding:9px 11px;font:inherit}input:focus{outline:2px solid #2a8068;outline-offset:1px;border-color:#2a8068}button{width:100%;border:0;border-radius:4px;background:#23715d;color:#fff;font:650 14px/1 inherit;padding:13px 18px;cursor:pointer}button:hover{background:#195b4a}.notice{border-left:4px solid #b54242;background:#fff0f0;color:#8c2e2e;padding:11px 13px;margin-bottom:18px}.notice.ok{border-color:#23715d;background:#edf7f4;color:#205f50}
</style>
</head>
<body>
<main class="login">
  <h1 class="brand">热更新管理</h1>
  <p class="sub">管理员登录</p>
  {{if .Message}}<div class="notice{{if eq .Message "密码已修改，请使用新密码登录。"}} ok{{end}}">{{.Message}}</div>{{end}}
  <form method="post" action="/admin/login">
    <input type="hidden" name="csrf_token" value="{{.CSRFToken}}">
    <div class="field"><label for="username">账号</label><input id="username" name="username" type="text" autocomplete="username" required autofocus></div>
    <div class="field"><label for="password">密码</label><input id="password" name="password" type="password" autocomplete="current-password" required></div>
    <button type="submit">登录</button>
  </form>
</main>
</body>
</html>`
