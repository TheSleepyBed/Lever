@echo off
rem Lever launcher with crash self-heal: restarts the daemon if it
rem exits unexpectedly, so the web UI recovers by itself.
rem Close this window or press Ctrl+C to stop for good.
cd /d %~dp0
:loop
lever-windows.exe %*
echo Lever exited (code %ERRORLEVEL%). Restarting in 3 seconds... Ctrl+C to stop.
timeout /t 3 /nobreak >nul
goto loop
