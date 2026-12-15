# Run a 3-node arkos cluster in Linux containers (inside the Docker Desktop VM) and benchmark it over the container network.
# Usage: .\linuxbench.ps1 -Image arkos:bench -Label base [-Scenarios put1m-c32,get1m-c32] [-Duration 30] [-Keep]
# The cluster is thrown away at the end (with -Keep it stays up). Results go to .\results\ under this directory:
#   linux-<label>-<scenario>.txt   output of the bench client
#   linux-<label>-summary.txt      the result rows of all scenarios
#   linux-<label>-b1.log           last lines of each node's log (slow spots are logged as warnings)
#   linux-<label>-cpu.txt          container CPU sampled every 2 seconds
# NOTE: keep this file ASCII only. Windows PowerShell 5.1 reads BOM-less files as ANSI.
param(
  [Parameter(Mandatory = $true)][string]$Image,
  [Parameter(Mandatory = $true)][string]$Label,
  [string[]]$Scenarios = @(),
  [int]$Duration = 30,
  [switch]$Keep,
  [int]$Nodes = 3,
  [string]$Replicas = '2',
  # Extra env vars for the nodes, e.g. "ARKOS_REPLICAS=3"
  [string]$Env = '',
  [string]$ClientImage = 'arkos-bench:linux',
  # Where to put the results. Empty means the "results" folder next to this script.
  [string]$Root = ''
)
# Result files are named linux-<label>-<scenario>.txt and picked apart again by summ.ps1, so the label has to be plain:
# lower-case letters, digits and hyphens (mtx.ps1 builds "<label>-<variant>-<round>").
if ($Label -notmatch '^[a-z0-9][a-z0-9-]*$') { throw 'the label may only contain lower-case letters, digits and hyphens' }
if (-not $Root) { $Root = $PSScriptRoot }
# -File passes "a,b,c" as one string: accept both that and a real array.
$Scenarios = @($Scenarios | ForEach-Object { $_ -split ',' } | Where-Object { $_ })
$envArgs = @()
foreach ($kv in ($Env -split ',' | Where-Object { $_ })) { $envArgs += @('--env', $kv) }
$ErrorActionPreference = 'Continue'
# Proxy variables make the docker CLI fail to reach the local daemon on some machines. They are only removed in this process.
foreach ($n in 'NO_PROXY', 'HTTP_PROXY', 'HTTPS_PROXY', 'ALL_PROXY', 'no_proxy', 'http_proxy', 'https_proxy', 'all_proxy') { Remove-Item "Env:$n" -ErrorAction SilentlyContinue }
$net = 'arkos-bench'
# Administrator of the throwaway cluster. Not a secret: the cluster only lives inside the Docker network.
$pass = 'Bench12345!'
$res = Join-Path $Root 'results'
New-Item -ItemType Directory -Force $res | Out-Null

$all = [ordered]@{
  'put1m-c32'    = @('-workload', 'put=100', '-size', '1MiB', '-concurrency', '32')
  'put1m-c8'     = @('-workload', 'put=100', '-size', '1MiB', '-concurrency', '8')
  'put1m-c1'     = @('-workload', 'put=100', '-size', '1MiB', '-concurrency', '1')
  'get1m-c32'    = @('-workload', 'get=100', '-size', '1MiB', '-concurrency', '32')
  'get1m-c128'   = @('-workload', 'get=100', '-size', '1MiB', '-concurrency', '128')
  'put20k-c32'   = @('-workload', 'put=100', '-size', '20KiB', '-concurrency', '32')
  'put20k-c128'  = @('-workload', 'put=100', '-size', '20KiB', '-concurrency', '128')
  'put20k-c1'    = @('-workload', 'put=100', '-size', '20KiB', '-concurrency', '1')
  'get20k-c32'   = @('-workload', 'get=100', '-size', '20KiB', '-concurrency', '32')
  'get20k-c128'  = @('-workload', 'get=100', '-size', '20KiB', '-concurrency', '128')
  'mixed-c32'    = @('-workload', 'put=30,get=60,head=10', '-size', '1MiB', '-concurrency', '32')
  'mixed20k-c32' = @('-workload', 'put=30,get=60,head=10', '-size', '20KiB', '-concurrency', '32')
  'put64m-c4'    = @('-workload', 'put=100', '-size', '64MiB', '-concurrency', '4')
  'put64m-c1'    = @('-workload', 'put=100', '-size', '64MiB', '-concurrency', '1')
  'mp256m-c2'    = @('-multipart', '-part-size', '16MiB', '-size', '256MiB', '-workload', 'put=100', '-concurrency', '2')
}
if ($Scenarios.Count -eq 0) { $Scenarios = @($all.Keys) }
$names = @(1..$Nodes | ForEach-Object { "b$_" })
$peers = ($names | ForEach-Object { "$_=$($_):9002" }) -join ','
$containers = @($names | ForEach-Object { "arkos-$_" })

function Teardown {
  # Stop every node first, all at once. Removing them one by one makes the survivors watch
  # their peers vanish, start elections and log a burst of errors that the benchmark did not cause.
  docker stop -t 20 $containers 2>$null | Out-Null
  foreach ($n in $names) {
    docker logs --tail 2000 "arkos-$n" 2>&1 | Select-Object -Last 2000 | Set-Content (Join-Path $res "linux-$Label-$n.log") -Encoding UTF8
    docker rm -f "arkos-$n" 2>$null | Out-Null
    docker volume rm "arkos-bench-$n" 2>$null | Out-Null
  }
}

docker network inspect $net 2>$null | Out-Null
if ($LASTEXITCODE -ne 0) { docker network create $net | Out-Null }
docker rm -f $containers 2>$null | Out-Null
docker volume rm ($names | ForEach-Object { "arkos-bench-$_" }) 2>$null | Out-Null

foreach ($n in $names) {
  docker run -d --name "arkos-$n" --network $net --network-alias $n --hostname $n `
    --env ARKOS_CONSOLE_ADDRESS=:9001 --env ARKOS_INTERNAL_ADDR=:9002 `
    --env ARKOS_PEERS=$peers --env ARKOS_CLUSTER_SECRET=bench-cluster-secret-not-for-production `
    --env ARKOS_REPLICAS=$Replicas --env ARKOS_REGION=us-east-1 `
    --env ARKOS_ADMIN_USER=admin --env "ARKOS_ADMIN_PASSWORD=$pass" `
    --env "ARKOS_NODE_ID=$n" --env "ARKOS_ADVERTISE_ADDR=$n:9002" `
    -v "arkos-bench-${n}:/data" @envArgs $Image | Out-Null
  if ($LASTEXITCODE -ne 0) { throw "container $n did not start" }
}

$deadline = (Get-Date).AddSeconds(90)
$ready = $false
while ((Get-Date) -lt $deadline) {
  $ok = $true
  foreach ($n in $names) {
    docker exec "arkos-$n" /arkos healthcheck 2>$null | Out-Null
    if ($LASTEXITCODE -ne 0) { $ok = $false }
  }
  if ($ok) { $ready = $true; break }
  Start-Sleep -Seconds 2
}
if (-not $ready) { Teardown; throw 'nodes not ready within 90s' }
Start-Sleep -Seconds 5

$eps = ($names | ForEach-Object { "http://$($_):9000" }) -join ','
# Per-scenario durations in seconds. Chunk files of deleted objects are only removed after the protection window,
# so disk usage only grows during one run; the short ones keep the big-object scenarios from filling the disk.
$durOf = @{ 'put1m-c32' = 15; 'put1m-c8' = 15; 'put1m-c1' = 12; 'mixed-c32' = 30; 'put64m-c4' = 20; 'put64m-c1' = 12; 'mp256m-c2' = 20 }
# Sample container CPU every few seconds while the bench runs, so a slow run can be told apart from a busy machine.
$cpuFile = Join-Path $res "linux-$Label-cpu.txt"
$cpuJob = Start-Job -ArgumentList $Nodes, $cpuFile -ScriptBlock {
  param($Nodes, $file)
  $names = 1..$Nodes | ForEach-Object { "arkos-b$_" }
  foreach ($n in 'NO_PROXY', 'HTTP_PROXY', 'HTTPS_PROXY', 'ALL_PROXY') { Remove-Item "Env:$n" -ErrorAction SilentlyContinue }
  while ($true) {
    $l = docker stats --no-stream --format '{{.Name}}={{.CPUPerc}}' (@($names) + @('arkos-bench-client')) 2>$null
    "$(Get-Date -Format HH:mm:ss) $($l -join ' ')" | Add-Content $file
    Start-Sleep -Seconds 2
  }
}
$summary = @()
foreach ($s in $Scenarios) {
  if (-not $all.Contains($s)) { throw "unknown scenario $s" }
  $extra = $all[$s]
  $dur = $Duration
  if ($durOf.ContainsKey($s)) { $dur = $durOf[$s] }
  $out = Join-Path $res "linux-$Label-$s.txt"
  "=== $Label $s ($Image, replicas=$Replicas, ${dur}s) ===" | Set-Content $out -Encoding UTF8
  docker run --rm --name arkos-bench-client --network $net -v arkos-bench-out:/out $ClientImage -endpoints $eps -admin-endpoint "http://$($names[0]):9001" `
    -admin-user admin -password $pass -bucket "bench-$Label" -duration "${dur}s" -report 0 -json "/out/$Label-$s.json" @extra 2>&1 |
    ForEach-Object { "$_" } | Add-Content $out -Encoding UTF8
  $lines = Get-Content $out -Encoding UTF8
  $summary += ($lines | Where-Object { $_ -match '^\s*(put|get|head|multipart)\s' } | ForEach-Object { "[$Label $s] $($_.Trim())" })
}
$summary | Set-Content (Join-Path $res "linux-$Label-summary.txt") -Encoding UTF8
Stop-Job $cpuJob -ErrorAction SilentlyContinue; Remove-Job $cpuJob -Force -ErrorAction SilentlyContinue
docker stats --no-stream --format '{{.Name}} cpu={{.CPUPerc}} mem={{.MemUsage}}' $containers 2>&1 |
  Set-Content (Join-Path $res "linux-$Label-stats.txt") -Encoding UTF8
foreach ($n in $names) {
  docker exec "arkos-$n" /arkos healthcheck 2>&1 | Out-Null
  "health $n exit=$LASTEXITCODE" | Add-Content (Join-Path $res "linux-$Label-stats.txt") -Encoding UTF8
}
if (-not $Keep) { Teardown }
"BENCH DONE $Label"
