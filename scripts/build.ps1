param(
    [string]$Version = "0.1.1",
    [string]$OutDir = "dist"
)

$ErrorActionPreference = "Stop"

if (-not (Test-Path $OutDir)) {
    New-Item -ItemType Directory -Path $OutDir | Out-Null
}

$outFile = Join-Path $OutDir "wentr.exe"
$ldflags = "-s -w -X github.com/Kut1nashi/wentr/internal/cli.Version=$Version"

Write-Host "Building wentr $Version -> $outFile"
$env:CGO_ENABLED = "0"
$env:GOOS = "windows"
if (-not $env:GOARCH) { $env:GOARCH = "amd64" }

go build -trimpath "-ldflags=$ldflags" -o $outFile ./cmd/wentr
if ($LASTEXITCODE -ne 0) {
    exit $LASTEXITCODE
}

$size = (Get-Item $outFile).Length
Write-Host ("Built {0} ({1:N2} MiB)" -f $outFile, ($size / 1MB))
