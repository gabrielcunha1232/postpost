$ErrorActionPreference = "Stop"
$version = (git describe --tags --always --dirty 2>$null)
if (-not $version) { $version = "dev" }
$flags = "-s -w -X main.version=$version"
New-Item -ItemType Directory -Force dist | Out-Null

go build -ldflags $flags -o minipaas.exe .

$env:CGO_ENABLED = "0"
$env:GOOS = "linux"
foreach ($arch in "amd64", "arm64") {
    $env:GOARCH = $arch
    go build -ldflags $flags -o "dist/minipaas-linux-$arch" .
}
Remove-Item Env:GOOS, Env:GOARCH, Env:CGO_ENABLED

Write-Host "minipaas.exe e dist/minipaas-linux-{amd64,arm64} ($version)"
