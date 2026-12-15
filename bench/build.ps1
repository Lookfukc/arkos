# Build the two images the benchmark needs without going through Docker Hub:
# cross-compile on the host, then pack the binaries as they are.
# Usage: .\build.ps1 [-ServerTag arkos:bench] [-ClientTag arkos-bench:linux]
# The server image has the same runtime layout as the repo Dockerfile (user 1000, /data, /tmp, SQLITE_TMPDIR).
# NOTE: keep this file ASCII only. Windows PowerShell 5.1 reads BOM-less files as ANSI.
param(
  [string]$ServerTag = 'arkos:bench',
  [string]$ClientTag = 'arkos-bench:linux'
)
$ErrorActionPreference = 'Stop'
$bench = $PSScriptRoot
$repo = Split-Path $bench -Parent
$out = Join-Path $bench 'out'

# Proxy variables make the docker CLI fail to reach the local daemon on some machines. They are only removed in this process.
foreach ($n in 'NO_PROXY', 'HTTP_PROXY', 'HTTPS_PROXY', 'ALL_PROXY', 'no_proxy', 'http_proxy', 'https_proxy', 'all_proxy') { Remove-Item "Env:$n" -ErrorAction SilentlyContinue }

$saved = @{}
foreach ($k in 'GOOS', 'GOARCH', 'CGO_ENABLED', 'GOSUMDB') { $saved[$k] = [Environment]::GetEnvironmentVariable($k) }
try {
  $env:GOOS = 'linux'
  $env:GOARCH = 'amd64'
  $env:CGO_ENABLED = '0'
  # go.mod names a Go version that the host downloads as a toolchain, and that download needs the checksum
  # database. Some machines have GOSUMDB turned off globally, which fails with "verifying module".
  if (-not $env:GOSUMDB -or $env:GOSUMDB -eq 'off') { $env:GOSUMDB = 'sum.golang.org' }
  New-Item -ItemType Directory -Force $out, (Join-Path $out 'data'), (Join-Path $out 'tmp') | Out-Null
  Push-Location $repo
  try {
    go build -trimpath -ldflags '-s -w' -o (Join-Path $out 'arkos') .
    if ($LASTEXITCODE -ne 0) { throw 'go build failed: server' }
    go build -trimpath -ldflags '-s -w' -o (Join-Path $out 'arkos-bench') ./cmd/arkos-bench
    if ($LASTEXITCODE -ne 0) { throw 'go build failed: client' }
  } finally { Pop-Location }
  docker build -t $ServerTag -f (Join-Path $bench 'Dockerfile.server') $out
  if ($LASTEXITCODE -ne 0) { throw "docker build failed: $ServerTag" }
  docker build -t $ClientTag -f (Join-Path $bench 'Dockerfile.client') $out
  if ($LASTEXITCODE -ne 0) { throw "docker build failed: $ClientTag" }
  "built $ServerTag and $ClientTag"
} finally {
  foreach ($k in $saved.Keys) { [Environment]::SetEnvironmentVariable($k, $saved[$k]) }
}
