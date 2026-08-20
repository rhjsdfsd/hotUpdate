@echo off
setlocal
cd /d "%~dp0"

if "%UPDATE_ADMIN_PASSWORD%"=="" (
  echo 请先设置 UPDATE_ADMIN_PASSWORD 环境变量。
  exit /b 2
)

start "Hot Updater Server" /min "%~dp0dist\hot-updater-windows-amd64.exe" -mode server -listen 127.0.0.1:18083 -data-dir "%~dp0update-data" -admin-password "%UPDATE_ADMIN_PASSWORD%"
start "Hot Updater LAN Proxy" /min "C:\Program Files\nodejs\node.exe" "%~dp0lan-proxy.js"

echo 管理页面: http://127.0.0.1:18083/admin/login
echo 手机接口: http://本机局域网IP:18084/api/version
endlocal
