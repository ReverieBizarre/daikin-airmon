$ErrorActionPreference = "Stop"
$OutputEncoding = [System.Text.UTF8Encoding]::new($false)
[Console]::OutputEncoding = $OutputEncoding

$root = Split-Path -Parent $PSScriptRoot
Push-Location $root
try {
    Write-Host "=== 1. Running unit tests ==="
    go test -v ./...
    if ($LASTEXITCODE -ne 0) { throw "go test failed" }

    $dist = Join-Path $root "dist"
    New-Item -ItemType Directory -Force -Path $dist | Out-Null

    Write-Host "`n=== 2. Building Windows amd64 (with Win32 tray, no console window) ==="
    $env:CGO_ENABLED = "0"
    $env:GOOS = "windows"
    $env:GOARCH = "amd64"
    $winExe = Join-Path $dist "airmon-windows-amd64.exe"
    go build -trimpath -ldflags="-H=windowsgui -s -w" -o $winExe ./cmd/airmon
    if ($LASTEXITCODE -ne 0) { throw "windows build failed" }

    Write-Host "`n=== 3. Building K3C Router Linux MIPS (softfloat, headless) ==="
    $env:CGO_ENABLED = "0"
    $env:GOOS = "linux"
    $env:GOARCH = "mips"
    $env:GOMIPS = "softfloat"
    $mipsBin = Join-Path $dist "airmon-linux-mips"
    go build -trimpath -ldflags="-s -w" -o $mipsBin ./cmd/airmon
    if ($LASTEXITCODE -ne 0) { throw "linux/mips build failed" }

    Write-Host "`n=== 4. Building ASUS Router Linux ARMv7 (headless) ==="
    $env:CGO_ENABLED = "0"
    $env:GOOS = "linux"
    $env:GOARCH = "arm"
    $env:GOARM = "7"
    Remove-Item Env:\GOMIPS -ErrorAction SilentlyContinue
    $armBin = Join-Path $dist "airmon-linux-armv7"
    go build -trimpath -ldflags="-s -w" -o $armBin ./cmd/airmon
    if ($LASTEXITCODE -ne 0) { throw "linux/arm (v7) build failed" }

    Remove-Item Env:\GOOS -ErrorAction SilentlyContinue
    Remove-Item Env:\GOARCH -ErrorAction SilentlyContinue
    Remove-Item Env:\GOMIPS -ErrorAction SilentlyContinue
    Remove-Item Env:\GOARM -ErrorAction SilentlyContinue

    Write-Host "`n=== Build Artifacts ==="
    foreach ($f in @($winExe, $mipsBin, $armBin)) {
        $item = Get-Item $f
        $hash = (Get-FileHash $f -Algorithm SHA256).Hash
        Write-Host ("{0,-32} {1,8:N2} MB  SHA256={2}" -f $item.Name, ($item.Length / 1MB), $hash)
    }
}
finally {
    Pop-Location
}
