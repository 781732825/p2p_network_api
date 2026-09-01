@echo off
rem 构建 p2p.dll（需要 MinGW-w64 的 gcc，例如 https://winlibs.com/ 下载后加入 PATH）
rem 产物: p2p.dll + p2p.h

where gcc >nul 2>nul
if errorlevel 1 (
    echo [错误] 未找到 gcc。请安装 MinGW-w64 并加入 PATH。
    echo        下载: https://winlibs.com/  或  winget install BrechtSanders.WinLibs.POSIX.UCRT
    exit /b 1
)

cd /d %~dp0..
echo [1/2] 构建 p2p.dll ...
go build -buildmode=c-shared -o p2p.dll ./cgo || exit /b 1
echo [2/2] 完成。产物: p2p.dll, p2p.h
echo 测试: copy p2p.dll examples\csharp\ && 用 C# 或 Python 示例加载。
