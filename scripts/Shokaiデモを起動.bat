@echo off
chcp 65001 >nul
setlocal
rem Shokai 自治体デモ（127.0.0.1:8080、data\shokai.db）。ログイン情報は START_HERE.txt。
rem パスはすべて引用符で囲み、括弧つきブロックの中で展開しない
rem （空白・日本語・「shokai (1)」のようなフォルダ名でも動くため）。
cd /d "%~dp0"
if errorlevel 1 goto cd_failed
if not exist "%~dp0shokai.exe" goto exe_missing
rem 127.0.0.1 で待ち受けるので、衝突するのは 127.0.0.1 / 0.0.0.0 / [::] の 8080。
rem netstat 自体が失敗した場合はここでは止めず、serve の失敗を表示して止まる。
netstat -ano -p tcp | findstr /r /c:"127\.0\.0\.1:8080 .*LISTENING" /c:"0\.0\.0\.0:8080 .*LISTENING" /c:"\[::\]:8080 .*LISTENING" >nul
if not errorlevel 1 goto port_busy
if exist "%~dp0data\" goto data_ready
mkdir "%~dp0data"
if errorlevel 1 goto data_failed
:data_ready
"%~dp0shokai.exe" seed -db "%~dp0data\shokai.db"
if errorlevel 1 goto seed_failed
echo Shokai 自治体デモを起動します: http://127.0.0.1:8080
echo ブラウザが起動より先に開いて表示できない場合は、数秒待って再読み込みしてください。
echo ログイン情報は START_HERE.txt にあります。終了は Ctrl+C です。
start /min cmd /c "timeout /t 2 /nobreak >nul & start http://127.0.0.1:8080"
"%~dp0shokai.exe" serve -addr 127.0.0.1:8080 -db "%~dp0data\shokai.db"
set "SERVE_EXIT=%ERRORLEVEL%"
if not "%SERVE_EXIT%"=="0" goto serve_failed
exit /b 0

:cd_failed
echo 展開したフォルダへ移動できませんでした。Shokaiは起動しません。
pause
exit /b 1

:exe_missing
echo shokai.exe がこのバッチと同じフォルダにありません。ZIPを展開し直してください。
pause
exit /b 1

:port_busy
echo ポート8080は既に使われています。Shokaiは起動しません。
echo 別のShokaiやWebサーバが動いていないか確認してください。
pause
exit /b 1

:data_failed
echo data フォルダを作れませんでした。書き込みできる場所へ展開してください。
pause
exit /b 1

:seed_failed
echo デモデータの投入に失敗しました。上の表示を確認してください。
pause
exit /b 1

:serve_failed
echo Shokai がエラーで終了しました（終了コード %SERVE_EXIT%）。上の表示を確認してください。
pause
exit /b %SERVE_EXIT%
