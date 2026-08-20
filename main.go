package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"time"
)

const (
	defaultVersionURL  = "http://127.0.0.1:8080/api/version"
	defaultNoteID      = "unused"
	defaultDownloadURL = "http://127.0.0.1:8080/download/update"
)

func main() {
	var cfg config
	var timeout time.Duration
	var mode string
	var listenAddress string
	var dataDir string
	var adminUser string
	var adminPassword string

	flag.StringVar(&mode, "mode", "client", "运行模式: client 或 server")
	flag.StringVar(&cfg.currentVersion, "version", "1.0", "当前本地版本号")
	flag.StringVar(&cfg.versionURL, "version-url", defaultVersionURL, "版本检查 API 地址")
	flag.StringVar(&cfg.noteID, "note-id", defaultNoteID, "WebNote 笔记 ID")
	flag.StringVar(&cfg.downloadURL, "download-url", defaultDownloadURL, "更新文件下载地址")
	flag.StringVar(&cfg.outputPath, "output", "zf注册.lrj", "更新文件保存路径")
	flag.IntVar(&cfg.retries, "retries", 3, "版本检查重试次数")
	flag.DurationVar(&cfg.retryDelay, "retry-delay", time.Second, "版本检查重试间隔")
	flag.DurationVar(&timeout, "timeout", 30*time.Second, "单次 HTTP 请求超时")
	flag.StringVar(&listenAddress, "listen", "127.0.0.1:8080", "管理服务器监听地址")
	flag.StringVar(&dataDir, "data-dir", "update-data", "管理服务器数据目录")
	flag.StringVar(&adminUser, "admin-user", "admin", "管理界面用户名")
	flag.StringVar(&adminPassword, "admin-password", envOrDefault("UPDATE_ADMIN_PASSWORD", ""), "首次启动时的管理界面密码")
	flag.Parse()

	switch mode {
	case "client":
		if cfg.currentVersion == "" || cfg.versionURL == "" || cfg.noteID == "" || cfg.outputPath == "" {
			fmt.Fprintln(os.Stderr, "参数错误: version、version-url、note-id、output 不能为空")
			os.Exit(2)
		}
		if timeout <= 0 {
			fmt.Fprintln(os.Stderr, "参数错误: timeout 必须大于 0")
			os.Exit(2)
		}
		if err := newUpdater(timeout).run(context.Background(), cfg, os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	case "server":
		if adminUser == "" || adminPassword == "" {
			fmt.Fprintln(os.Stderr, "参数错误: admin-user 和 admin-password 不能为空")
			os.Exit(2)
		}
		if err := runServer(listenAddress, dataDir, adminUser, adminPassword); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	default:
		fmt.Fprintln(os.Stderr, "参数错误: mode 只能是 client 或 server")
		os.Exit(2)
	}
}

func envOrDefault(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	return fallback
}
