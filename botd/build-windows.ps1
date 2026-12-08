# 交叉编译 Windows 版 botd（纯 Go，无 CGO），并把运行时需要的文件一起放到输出目录。
# 用法：powershell -ExecutionPolicy Bypass -File build-windows.ps1 [-Out dist\windows]
param(
    [string]$Out = "dist\windows"
)

$ErrorActionPreference = "Stop"
New-Item -ItemType Directory -Force -Path $Out | Out-Null

$env:GOOS = "windows"
$env:GOARCH = "amd64"
$env:CGO_ENABLED = "0"

Write-Host "building $Out\botd.exe ..."
go build -trimpath -ldflags "-s -w" -o "$Out\botd.exe" ./cmd/botd

Copy-Item -Recurse -Force prompts "$Out\prompts"
Copy-Item -Force config.example.toml "$Out\config.example.toml"

Write-Host ""
Write-Host "done: $Out\botd.exe"
Write-Host "next: copy config.toml next to botd.exe, set paths (ffmpeg/python/dolce), then run:"
Write-Host "  .\botd.exe -config config.toml"
