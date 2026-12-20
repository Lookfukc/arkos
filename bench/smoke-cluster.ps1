# Functional smoke test against a three-node cluster built from the repo's docker-compose.cluster.yml.
#
# The compose file is taken as is (same environment, same volumes); only the host ports and the container
# names are rewritten, because 9000/9001 are taken by the single-node container on a developer box.
# One run goes through these stages, each one a full pass of cmd/arkos-smoke:
#   three-nodes    everything, on a healthy cluster
#   n3-down        node 3 is gone: container removed AND its volume deleted; writes go through nodes 1 and 2
#   n3-back        node 3 is recreated with an empty disk; the pass re-checks every object written so far
#                  from all three nodes, so it also shows whether node 3 caught up
#   leader-down    the node that leads the root partition (users, keys, bucket and volume tables) is stopped;
#                  writes and reads go through right after, so a new leader has to be elected on the spot
#   leader-back    that node is started again with its disk; the pass re-checks everything from all three nodes
#   after-restart  the whole cluster is stopped and started; only the re-check runs, then the data is removed
# Every stage also counts the ERROR / panic / fatal lines of the container logs. Exit code 1 when a stage fails.
#
#   powershell -NoProfile -ExecutionPolicy Bypass -File bench\build.ps1 -ServerTag arkos:smoke
#   powershell -NoProfile -ExecutionPolicy Bypass -File bench\smoke-cluster.ps1            [-Keep]
param(
    [string]$Image = 'arkos:smoke',
    [string]$Project = 'arkos-smoke',
    [string]$Password = 'smoke-password-1',
    [switch]$Keep,
    [switch]$ComposeOnly   # only write bench\out\smoke-cluster.yml (for looking into a cluster kept with -Keep)
)

$repo = Split-Path $PSScriptRoot -Parent
$out = Join-Path $PSScriptRoot 'out'
New-Item -ItemType Directory -Force $out | Out-Null
$composeFile = Join-Path $out 'smoke-cluster.yml'
$manifest = Join-Path $out 'smoke-manifest.json'
$exe = Join-Path $out 'arkos-smoke.exe'
$utf8 = New-Object System.Text.UTF8Encoding($false)
$failed = @()

if (-not (Test-Path $exe)) { throw "build the tool first: go build -o bench\out\arkos-smoke.exe .\cmd\arkos-smoke" }

# ---- the compose file: the repo's own, with other host ports and container names ----
$text = [System.IO.File]::ReadAllText((Join-Path $repo 'docker-compose.cluster.yml'))
foreach ($n in 1..3) { $text = $text.Replace("container_name: arkos$n", "container_name: $Project$n") }
foreach ($pair in @(@('9000:9000', '19000:9000'), @('9010:9000', '19010:9000'), @('9020:9000', '19020:9000'),
                    @('127.0.0.1:9001:9001', '127.0.0.1:19001:9001'), @('127.0.0.1:9011:9001', '127.0.0.1:19011:9001'),
                    @('127.0.0.1:9021:9001', '127.0.0.1:19021:9001'))) {
    $text = $text.Replace('"' + $pair[0] + '"', '"' + $pair[1] + '"')
}
# The profiler of each node on 127.0.0.1:1906x: a cluster kept with -Keep can then be looked into
# (go tool pprof, /debug/pprof/goroutine) without rebuilding anything.
$text = $text.Replace('    TZ: "${TZ:-Asia/Shanghai}"', "    TZ: `${TZ:-Asia/Shanghai}`"`n    ARKOS_PPROF_ADDR: `":6060`"")
foreach ($n in 1..3) {
    $old = '"127.0.0.1:190' + ($n - 1) + '1:9001"'
    $new = $old + "`n" + '      - "127.0.0.1:1906' + $n + ':6060"'
    $text = $text.Replace($old, $new)
}
[System.IO.File]::WriteAllText($composeFile, $text, $utf8)
if ($ComposeOnly) { Write-Host $composeFile; exit 0 }
$compose = @('compose', '-f', $composeFile, '-p', $Project)

$env:ARKOS_IMAGE = $Image
$env:ARKOS_CLUSTER_SECRET = 'smoke-cluster-secret-not-for-production'
$env:ARKOS_ADMIN_PASSWORD = $Password
$env:ARKOS_PUBLIC_URL_N1 = 'http://127.0.0.1:19000'
$env:ARKOS_PUBLIC_URL_N2 = 'http://127.0.0.1:19010'
$env:ARKOS_PUBLIC_URL_N3 = 'http://127.0.0.1:19020'

# A run always starts from an empty disk: a cluster left by an earlier -Keep run (or anything else under this
# project name) is removed first, its volumes included. Running on an old directory would only mix two runs.
& docker @compose down -v --remove-orphans 2>$null | Out-Null

$allData = @('http://127.0.0.1:19000', 'http://127.0.0.1:19010', 'http://127.0.0.1:19020')
$allAdmin = @('http://127.0.0.1:19001', 'http://127.0.0.1:19011', 'http://127.0.0.1:19021')
$twoData = @('http://127.0.0.1:19000', 'http://127.0.0.1:19010')
$twoAdmin = @('http://127.0.0.1:19001', 'http://127.0.0.1:19011')

Add-Type -AssemblyName System.Net.Http
$handler = New-Object System.Net.Http.HttpClientHandler
$handler.UseProxy = $false
$http = New-Object System.Net.Http.HttpClient($handler)
$http.Timeout = [TimeSpan]::FromSeconds(3)

function Test-Url([string]$Url) {
    try { $null = $http.GetAsync($Url + '/').GetAwaiter().GetResult(); return $true } catch { return $false }
}

function Wait-Http([string[]]$Urls, [int]$Seconds = 120) {
    $deadline = (Get-Date).AddSeconds($Seconds)
    do {
        $pending = @($Urls | Where-Object { -not (Test-Url $_) })
        if ($pending.Count -eq 0) { return }
        Start-Sleep -Seconds 1
    } while ((Get-Date) -lt $deadline)
    throw "not answering: $($pending -join ', ')"
}

# Get-Leader asks the admin API which node leads the root partition; the answer is the node id, which is also
# the compose service name (arkos1, arkos2, arkos3).
function Get-Leader {
    $content = New-Object System.Net.Http.StringContent(('{"username":"admin","password":"' + $Password + '"}'), [System.Text.Encoding]::UTF8, 'application/json')
    foreach ($a in $allAdmin) {
        try {
            $resp = $http.PostAsync("$a/api/v1/auth/login", $content).GetAwaiter().GetResult()
            $login = $resp.Content.ReadAsStringAsync().GetAwaiter().GetResult() | ConvertFrom-Json
            $req = New-Object System.Net.Http.HttpRequestMessage([System.Net.Http.HttpMethod]::Get, "$a/api/v1/cluster")
            $req.Headers.Authorization = New-Object System.Net.Http.Headers.AuthenticationHeaderValue('Bearer', $login.data.accessToken)
            $info = $http.SendAsync($req).GetAwaiter().GetResult().Content.ReadAsStringAsync().GetAwaiter().GetResult() | ConvertFrom-Json
            if ($info.data.leaderId) { return [string]$info.data.leaderId }
        } catch { }
    }
    throw 'no node would tell which one leads the root partition'
}

function Run-Stage([string]$Name, [string[]]$Data, [string[]]$Admin, [string[]]$Extra) {
    Write-Host "== stage $Name"
    $report = Join-Path $out "smoke-$Name.txt"
    $argv = @('-endpoints', ($Data -join ','), '-admin', ($Admin -join ','), '-password', $Password,
              '-manifest', $manifest, '-label', $Name, '-report', $report) + $Extra
    & $exe @argv | ForEach-Object {
        if ($_ -match '^(FAIL|SUMMARY|INFO phase|INFO no admin|PASS cluster|PASS manifest|INFO   )') { Write-Host $_ }
    }
    if ($LASTEXITCODE -ne 0) {
        $script:failed += $Name
        Write-Host "stage $Name FAILED, every line is in $report"
    }
}

function Log-Hits([string]$Stage) {
    $lines = & docker @compose logs --no-log-prefix 2>$null
    # keep the full log of every stage: when something goes wrong, look back at what each node printed at that moment
    [System.IO.File]::WriteAllText((Join-Path $out "smoke-full-$Stage.txt"), (@($lines) -join "`n"), $utf8)
    $bad = @($lines | Where-Object { $_ -match 'level=ERROR|panic:|fatal error' })
    $warn = @($lines | Where-Object { $_ -match 'level=WARN' })
    $file = Join-Path $out "smoke-logs-$Stage.txt"
    [System.IO.File]::WriteAllText($file, (($bad + $warn) -join "`n"), $utf8)
    Write-Host "logs after $Stage`: $($bad.Count) error/panic/fatal line(s), $($warn.Count) warning line(s)"
    if ($bad.Count -gt 0) {
        $bad | Select-Object -First 8 | ForEach-Object { Write-Host ('  ' + $_) }
        $script:failed += "$Stage-logs"
    }
}

try {
    Write-Host "== starting the cluster from $Image"
    & docker @compose up -d
    if ($LASTEXITCODE -ne 0) { throw 'compose up failed' }
    Wait-Http $allData
    Start-Sleep -Seconds 5
    Remove-Item $manifest -ErrorAction SilentlyContinue
    Run-Stage 'three-nodes' $allData $allAdmin @()
    Log-Hits 'three-nodes'

    Write-Host '== removing node 3 and its disk'
    & docker @compose stop arkos3
    & docker @compose rm -sf arkos3
    & docker volume rm "${Project}_arkos3-data"
    Start-Sleep -Seconds 25
    Run-Stage 'n3-down' $twoData $twoAdmin @()
    Log-Hits 'n3-down'

    Write-Host '== recreating node 3 with an empty disk'
    & docker @compose up -d arkos3
    if ($LASTEXITCODE -ne 0) { throw 'recreating node 3 failed' }
    Wait-Http @('http://127.0.0.1:19020')
    Start-Sleep -Seconds 20
    Run-Stage 'n3-back' $allData $allAdmin @()
    Log-Hits 'n3-back'

    Write-Host '== stopping the node that leads the root partition'
    $leader = Get-Leader
    $service = 'arkos' + $leader.Substring($leader.Length - 1)   # node id n2 -> compose service arkos2
    $down = [int]$leader.Substring($leader.Length - 1) - 1      # arkos2 -> index 1 of the endpoint lists
    $restData = @($allData | Where-Object { $_ -ne $allData[$down] })
    $restAdmin = @($allAdmin | Where-Object { $_ -ne $allAdmin[$down] })
    Write-Host "   root leader: $leader (service $service)"
    & docker @compose stop $service
    # do not wait for the roster to mark it offline: read and write right away, to test electing a new leader on the spot
    Start-Sleep -Seconds 3
    Run-Stage 'leader-down' $restData $restAdmin @()
    Log-Hits 'leader-down'

    Write-Host "== starting $leader again"
    & docker @compose start $service
    Wait-Http $allData
    Start-Sleep -Seconds 20
    Run-Stage 'leader-back' $allData $allAdmin @()
    Log-Hits 'leader-back'

    Write-Host '== stopping and starting the whole cluster'
    & docker @compose stop
    & docker @compose start
    Wait-Http $allData
    Start-Sleep -Seconds 10
    Run-Stage 'after-restart' $allData $allAdmin @('-verify-only', '-cleanup')
    Log-Hits 'after-restart'
}
finally {
    $state = & docker @compose ps -a 2>$null
    [System.IO.File]::WriteAllText((Join-Path $out 'smoke-ps.txt'), (@($state) -join "`n"), $utf8)
    if ($Keep) { Write-Host 'the cluster is left running: docker rm -f arkos-smoke1 arkos-smoke2 arkos-smoke3; docker volume rm arkos-smoke_arkos1-data arkos-smoke_arkos2-data arkos-smoke_arkos3-data' }
    else { & docker @compose down -v | Out-Null }
}

if ($failed.Count -gt 0) {
    Write-Host "SMOKE FAILED: $($failed -join ', ')"
    exit 1
}
Write-Host 'SMOKE PASSED'
