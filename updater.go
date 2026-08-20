package main

import (
	"context"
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

const maxVersionResponseSize = 1 << 20

type config struct {
	currentVersion string
	versionURL     string
	noteID         string
	downloadURL    string
	outputPath     string
	retries        int
	retryDelay     time.Duration
}

type updater struct {
	client *http.Client
	sleep  func(time.Duration)
}

type noteResponse struct {
	Status       int    `json:"status"`
	Error        string `json:"error"`
	Version      string `json:"version"`
	ReleaseNotes string `json:"release_notes"`
	UpdatedAt    string `json:"updated_at"`
	DownloadURL  string `json:"download_url"`
	Data         struct {
		NoteContent  string `json:"note_content"`
		ReleaseNotes string `json:"release_notes"`
		UpdatedAt    string `json:"updated_at"`
		DownloadURL  string `json:"download_url"`
	} `json:"data"`
}

type remoteRelease struct {
	version      string
	releaseNotes string
	updatedAt    string
	downloadURL  string
}

func newUpdater(timeout time.Duration) *updater {
	return &updater{
		client: &http.Client{Timeout: timeout},
		sleep:  time.Sleep,
	}
}

func (u *updater) run(ctx context.Context, cfg config, output io.Writer) error {
	release, err := u.fetchRemoteRelease(ctx, cfg)
	if err != nil {
		return fmt.Errorf("检查版本失败: %w", err)
	}

	fmt.Fprintf(output, "当前版本: %s\n远程版本: %s\n", cfg.currentVersion, release.version)
	if release.releaseNotes != "" {
		fmt.Fprintf(output, "更新说明:\n%s\n", release.releaseNotes)
	}
	if release.updatedAt != "" {
		fmt.Fprintf(output, "更新时间: %s\n", release.updatedAt)
	}
	if cfg.currentVersion == release.version {
		fmt.Fprintln(output, "已经是最新版本，无需下载。")
		return nil
	}

	downloadURL := cfg.downloadURL
	if release.downloadURL != "" {
		downloadURL, err = resolveURL(cfg.versionURL, release.downloadURL)
		if err != nil {
			return fmt.Errorf("服务器返回的下载地址无效: %w", err)
		}
	}
	if downloadURL == "" {
		return errors.New("下载更新失败: 没有可用的下载地址")
	}
	size, err := u.download(ctx, downloadURL, cfg.outputPath)
	if err != nil {
		return fmt.Errorf("下载更新失败: %w", err)
	}

	absPath, err := filepath.Abs(cfg.outputPath)
	if err != nil {
		absPath = cfg.outputPath
	}
	fmt.Fprintf(output, "更新下载完成: %s (%d 字节)\n", absPath, size)
	return nil
}

func (u *updater) fetchRemoteVersion(ctx context.Context, cfg config) (string, error) {
	release, err := u.fetchRemoteRelease(ctx, cfg)
	return release.version, err
}

func (u *updater) fetchRemoteRelease(ctx context.Context, cfg config) (remoteRelease, error) {
	if cfg.retries < 1 {
		cfg.retries = 1
	}

	var lastErr error
	for attempt := 1; attempt <= cfg.retries; attempt++ {
		release, err := u.fetchRemoteReleaseOnce(ctx, cfg.versionURL, cfg.noteID)
		if err == nil {
			return release, nil
		}
		lastErr = err
		if attempt < cfg.retries {
			if err := sleepContext(ctx, cfg.retryDelay, u.sleep); err != nil {
				return remoteRelease{}, err
			}
		}
	}

	return remoteRelease{}, fmt.Errorf("重试 %d 次后仍失败: %w", cfg.retries, lastErr)
}

func (u *updater) fetchRemoteVersionOnce(ctx context.Context, endpoint, noteID string) (string, error) {
	release, err := u.fetchRemoteReleaseOnce(ctx, endpoint, noteID)
	return release.version, err
}

func (u *updater) fetchRemoteReleaseOnce(ctx context.Context, endpoint, noteID string) (remoteRelease, error) {
	form := url.Values{"note_id": {noteID}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return remoteRelease{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")

	resp, err := u.client.Do(req)
	if err != nil {
		return remoteRelease{}, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxVersionResponseSize+1))
	if err != nil {
		return remoteRelease{}, err
	}
	if len(body) > maxVersionResponseSize {
		return remoteRelease{}, errors.New("版本响应超过 1 MiB")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return remoteRelease{}, fmt.Errorf("HTTP %d: %s", resp.StatusCode, shortText(body))
	}

	var result noteResponse
	if err := json.Unmarshal(body, &result); err != nil {
		return remoteRelease{}, fmt.Errorf("响应不是有效 JSON: %w", err)
	}
	if result.Status != 1 {
		message := strings.TrimSpace(result.Error)
		if message == "" {
			message = "未知服务器错误"
		}
		return remoteRelease{}, fmt.Errorf("版本服务器返回失败: %s", message)
	}

	version := firstNonEmptyLine(result.Data.NoteContent)
	if version == "" {
		version = strings.TrimSpace(result.Version)
	}
	if version == "" {
		return remoteRelease{}, errors.New("远程版本号为空")
	}
	downloadURL := strings.TrimSpace(result.DownloadURL)
	if downloadURL == "" {
		downloadURL = strings.TrimSpace(result.Data.DownloadURL)
	}
	releaseNotes := strings.TrimSpace(result.ReleaseNotes)
	if releaseNotes == "" {
		releaseNotes = strings.TrimSpace(result.Data.ReleaseNotes)
	}
	updatedAt := strings.TrimSpace(result.UpdatedAt)
	if updatedAt == "" {
		updatedAt = strings.TrimSpace(result.Data.UpdatedAt)
	}
	return remoteRelease{
		version: version, releaseNotes: releaseNotes,
		updatedAt: updatedAt, downloadURL: downloadURL,
	}, nil
}

func resolveURL(baseURL, reference string) (string, error) {
	base, err := url.Parse(baseURL)
	if err != nil {
		return "", err
	}
	ref, err := url.Parse(reference)
	if err != nil {
		return "", err
	}
	return base.ResolveReference(ref).String(), nil
}

func (u *updater) download(ctx context.Context, downloadURL, outputPath string) (int64, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, downloadURL, nil)
	if err != nil {
		return 0, err
	}
	resp, err := u.client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return 0, fmt.Errorf("HTTP %d: %s", resp.StatusCode, shortText(body))
	}

	absOutput, err := filepath.Abs(outputPath)
	if err != nil {
		return 0, err
	}
	dir := filepath.Dir(absOutput)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return 0, err
	}

	tempFile, err := os.CreateTemp(dir, "."+filepath.Base(absOutput)+".download-*")
	if err != nil {
		return 0, err
	}
	tempPath := tempFile.Name()
	keepTemp := true
	defer func() {
		if keepTemp {
			_ = os.Remove(tempPath)
		}
	}()

	written, copyErr := io.Copy(tempFile, resp.Body)
	if copyErr != nil {
		_ = tempFile.Close()
		return 0, copyErr
	}
	if written == 0 {
		_ = tempFile.Close()
		return 0, errors.New("服务器返回了空文件")
	}
	if resp.ContentLength >= 0 && written != resp.ContentLength {
		_ = tempFile.Close()
		return 0, fmt.Errorf("文件长度不完整: 期望 %d，实际 %d", resp.ContentLength, written)
	}
	if err := tempFile.Sync(); err != nil {
		_ = tempFile.Close()
		return 0, err
	}
	if err := tempFile.Close(); err != nil {
		return 0, err
	}
	if err := replaceFile(tempPath, absOutput); err != nil {
		return 0, err
	}
	keepTemp = false
	return written, nil
}

func replaceFile(tempPath, outputPath string) error {
	if err := os.Rename(tempPath, outputPath); err == nil {
		return nil
	} else if _, statErr := os.Stat(outputPath); errors.Is(statErr, os.ErrNotExist) {
		return err
	}

	backupPath := outputPath + ".old"
	_ = os.Remove(backupPath)
	if err := os.Rename(outputPath, backupPath); err != nil {
		return fmt.Errorf("备份旧文件失败: %w", err)
	}
	if err := os.Rename(tempPath, outputPath); err != nil {
		_ = os.Rename(backupPath, outputPath)
		return fmt.Errorf("替换目标文件失败: %w", err)
	}
	_ = os.Remove(backupPath)
	return nil
}

func sleepContext(ctx context.Context, delay time.Duration, sleep func(time.Duration)) error {
	if delay <= 0 {
		return nil
	}
	if sleep != nil && ctx == context.Background() {
		sleep(delay)
		return nil
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func firstNonEmptyLine(value string) string {
	value = strings.TrimPrefix(value, "\ufeff")
	for _, line := range strings.Split(strings.ReplaceAll(value, "\r\n", "\n"), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			return line
		}
	}
	return ""
}

func shortText(body []byte) string {
	text := strings.TrimSpace(string(body))
	if len(text) > 200 {
		return text[:200] + "..."
	}
	return text
}
