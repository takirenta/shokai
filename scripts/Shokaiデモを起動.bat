@echo off
chcp 65001 >nul
setlocal
cd /d "%~dp0"
netstat -ano -p tcp | findstr /r /c:"127.0.0.1:8080 .*LISTENING" >nul
if not errorlevel 1 (
  echo ポート8080は既に使われています。Shokaiは起動しません。
  pause
  exit /b 1
)
if not exist data mkdir data
shokai.exe seed -db data\shokai.db
if errorlevel 1 (
  echo デモデータの投入に失敗しました。
  pause
  exit /b 1
)
start /min cmd /c "timeout /t 2 >nul & start http://127.0.0.1:8080"
shokai.exe serve -addr 127.0.0.1:8080 -db data\shokai.db
