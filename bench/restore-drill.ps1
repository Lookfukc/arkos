# Backup and restore drill, run against containers built from this repository.
#
# Every backup here is taken the way the README says to take one: the containers are stopped, the whole data
# directory is copied out of the volume, then the containers are started again. Restoring puts that copy back
# into an empty volume before the first start. After each restore the data port is asked for
#   - every object written before the backup: all of them have to come back with the same content, and the
#     administrator has to be able to log in with the same password;
#   - every object written after the backup: none of them may be there any more.
# Stages:
#   single        one node: write, back up, write more, throw the data away, restore on the same node; then the
#                 same backup file is restored a second time on a node that stands for another machine.
#   three-nodes   three nodes from docker-compose.cluster.yml: all three are stopped and backed up together, more
#                 is written, all three are restored together, and every node is asked for the old objects.
#   one-of-three  after the restore the cluster runs on and more objects are written. All nodes are stopped, only
#                 node 1 is put back from its old backup, and all are started again. The two newer nodes win: once
#                 the cluster has settled, every object, old and newer, has to be readable through every node and
#                 the cluster has to report itself healthy again.
# Exit code 1 when a stage fails.
#
#   powershell -NoProfile -ExecutionPolicy Bypass -File bench\build.ps1 -ServerTag arkos:drill
#   go build -o bench\out\arkos-smoke.exe .\cmd\arkos-smoke
#   powershell -NoProfile -ExecutionPolicy Bypass -File bench\restore-drill.ps1 [-Image arkos:drill] [-Keep]
# NOTE: keep this file ASCII only. Windows PowerShell 5.1 reads BOM-less files as ANSI.
param(
    [string]$Image = 'arkos:drill',
    [string]$Password = 'restore-password-1',
    [string]$TarImage = 'alpine:3.20',
    [switch]$Keep
)

# Errors of the docker commands are reported through their exit codes. With "Stop" set here, Windows PowerShell 5.1
# turns everything docker writes to stderr (progress lines included) into a terminating error.
$ErrorActionPreference = 'Continue'
$repo = Split-Path $PSScriptRoot -Parent
$out = Join-Path $PSScriptRoot 'out'
New-Item -ItemType Directory -Force $out | Out-Null
$exe = Join-Path $out 'arkos-smoke.exe'
$utf8 = New-Object System.Text.UTF8Encoding($false)
$script:failed = @()
$script:rows = @()

if (-not (Test-Path $exe)) { throw "build the tool first: go build -o bench\out\arkos-smoke.exe .\cmd\arkos-smoke" }

# Proxy variables make the docker CLI fail to reach the local daemon on some machines. They are only removed here.
foreach ($n in 'NO_PROXY', 'HTTP_PROXY', 'HTTPS_PROXY', 'ALL_PROXY', 'no_proxy', 'http_proxy', 'https_proxy', 'all_proxy') {
    Remove-Item "Env:$n" -ErrorAction SilentlyContinue
}
$env:ARKOS_IMAGE = $Image
$env:ARKOS_ADMIN_PASSWORD = $Password
$env:ARKOS_CLUSTER_SECRET = 'restore-drill-secret-not-for-production'
$env:ARKOS_PUBLIC_URL_N1 = 'http://127.0.0.1:18000'
$env:ARKOS_PUBLIC_URL_N2 = 'http://127.0.0.1:18010'
$env:ARKOS_PUBLIC_URL_N3 = 'http://127.0.0.1:18020'

# ---- helpers ----

# Invoke-Smoke runs one pass of cmd/arkos-smoke and keeps only the result lines. With -Quiet a pass that passes
# prints nothing (it is used inside a polling loop); a pass that fails prints its lines.
function Invoke-Smoke {
    param([string]$Label, [string[]]$Endpoints, [string[]]$Admin, [string]$Manifest, [switch]$VerifyOnly, [switch]$ExpectMissing, [switch]$Quiet, [switch]$Quick)
    $smokeArgs = @('-endpoints', ($Endpoints -join ','), '-admin', ($Admin -join ','), '-password', $Password,
        '-manifest', $Manifest, '-label', $Label)
    if ($VerifyOnly) { $smokeArgs += '-verify-only' }
    if ($ExpectMissing) { $smokeArgs += '-expect-missing' }
    if ($Quick) { $smokeArgs += '-quick' }
    # The tool may write to stderr; with the script set to stop on errors that would end the drill.
    $ErrorActionPreference = 'Continue'
    $lines = @(& $exe @smokeArgs 2>&1 | ForEach-Object { "$_" })
    $bad = @($lines | Where-Object { $_ -match '^FAIL' })
    $kept = @($lines | Where-Object { $_ -match '^SUMMARY|^FAIL|^PASS manifest\.' })
    $ok = ($bad.Count -eq 0 -and $LASTEXITCODE -eq 0)
    if ($ok -and $Quiet) { return $true }
    $kept | ForEach-Object { Write-Host "    $_" }
    if (-not $ok) {
        # A quiet pass is one try inside a loop; the loop reports the failure when it gives up.
        if (-not $Quiet) { $script:failed += $Label; Save-Logs $Label }
        Write-Host "    $Label FAILED"
        return $false
    }
    Write-Host "    $Label ok"
    return $true
}

# Save-Logs keeps the container logs of the moment a pass failed. The lines of the health checks and of the
# smoke tool's own calls to the admin API are left out, so that what is left is the node's own activity.
function Save-Logs {
    param([string]$Label)
    $ErrorActionPreference = 'Continue'
    $file = Join-Path $out ('drill-logs-' + (Get-Date -Format 'HHmmss') + '-' + $Label + '.txt')
    $lines = New-Object System.Collections.Generic.List[string]
    foreach ($name in @(& docker ps -a --filter 'name=arkos-restore' --format '{{.Names}}' 2>$null | ForEach-Object { "$_" })) {
        $lines.Add("===== $name =====")
        foreach ($l in @(& docker logs $name 2>&1 | ForEach-Object { "$_" })) {
            if ($l -notmatch '/healthz|/readyz|/api/v1/') { $lines.Add($l) }
        }
    }
    [System.IO.File]::WriteAllLines($file, $lines, $utf8)
    Write-Host "    container logs of the failed pass: $file"
}

# Get-Health asks the first admin port for the cluster page and returns its "health" object.
function Get-Health {
    param([string]$Admin)
    $ErrorActionPreference = 'Continue'
    try {
        $login = Invoke-RestMethod -Method Post -Uri "$Admin/api/v1/auth/login" -ContentType 'application/json' `
            -Body (@{ username = 'admin'; password = $Password } | ConvertTo-Json -Compress) -TimeoutSec 20
        $page = Invoke-RestMethod -Method Get -Uri "$Admin/api/v1/cluster" -Headers @{ Authorization = 'Bearer ' + $login.data.accessToken } -TimeoutSec 20
        return $page.data.health
    } catch {
        return $null
    }
}

function Invoke-Compose {
    param([string[]]$Compose, [string[]]$Rest)
    # docker compose writes its progress to stderr. That is output, not an error.
    $ErrorActionPreference = 'Continue'
    $lines = @(& docker @Compose @Rest 2>&1 | ForEach-Object { "$_" })
    if ($LASTEXITCODE -ne 0) { Write-Host ($lines -join "`n") }
    return $LASTEXITCODE
}

function Start-Stack {
    param([string[]]$Compose, [string[]]$Endpoints, [string[]]$Admin)
    $code = Invoke-Compose $Compose @('up', '-d', '--wait', '--wait-timeout', '180')
    if ($code -ne 0) { $script:failed += 'start ' + $Compose[4]; Write-Host '    the containers did not become ready'; return $false }
    # Right after a start the nodes take a moment to elect their leaders, and a request that arrives before that
    # is answered with "unavailable". A small pass that writes and reads is repeated until it goes through.
    $deadline = (Get-Date).AddSeconds(120)
    $warm = Join-Path $out 'restore-warmup.json'
    while (-not (Invoke-Smoke 'warming-up' $Endpoints $Admin $warm -Quick -Quiet)) {
        if ((Get-Date) -gt $deadline) {
            $script:failed += 'start ' + $Compose[4]
            Write-Host '    the nodes did not start serving'
            return $false
        }
        Start-Sleep -Seconds 3
    }
    return $true
}

function Get-LogErrors {
    param([string[]]$Compose)
    $ErrorActionPreference = 'Continue'
    $lines = @(& docker @Compose logs --no-color 2>&1 | ForEach-Object { "$_" })
    return @($lines | Where-Object { $_ -match 'level=ERROR|panic:|fatal' })
}

function Show-LogErrors {
    param([string]$Label, [string[]]$Compose)
    $bad = Get-LogErrors $Compose
    if ($bad.Count -gt 0) {
        $script:failed += "log errors after $Label"
        Write-Host "    $($bad.Count) ERROR lines in the container logs after $Label; first ones:"
        $bad | Select-Object -First 4 | ForEach-Object { Write-Host "      $_" }
    } else {
        Write-Host "    no ERROR lines in the container logs after $Label"
    }
}

# Save-Volume copies the whole data directory of a stopped node into a .tgz file (tar inside a throw-away container).
function Save-Volume {
    param([string]$Volume, [string]$File)
    $name = 'arkos-restore-save'
    & docker rm -f $name 2>$null | Out-Null
    & docker create --name $name -v "${Volume}:/data:ro" $TarImage tar czf /tmp/data.tgz -C /data . | Out-Null
    & docker start -a $name | Out-Null
    if ($LASTEXITCODE -ne 0) { $script:failed += "backup $Volume"; return $false }
    if (Test-Path $File) { Remove-Item $File -Force }
    & docker cp "${name}:/tmp/data.tgz" $File 2>&1 | Out-Null
    & docker rm -f $name | Out-Null
    if (-not (Test-Path $File)) { $script:failed += "backup $Volume"; return $false }
    return $true
}

# Restore-Volume empties the volume and unpacks a backup into it, before the node is started.
function Restore-Volume {
    param([string]$Volume, [string]$File)
    & docker volume rm -f $Volume 2>$null | Out-Null
    & docker volume create $Volume | Out-Null
    $name = 'arkos-restore-load'
    & docker rm -f $name 2>$null | Out-Null
    & docker create --name $name -v "${Volume}:/data" $TarImage sh -c 'cd /data && tar xzf /tmp/data.tgz' | Out-Null
    & docker cp $File "${name}:/tmp/data.tgz" 2>&1 | Out-Null
    & docker start -a $name | Out-Null
    if ($LASTEXITCODE -ne 0) { $script:failed += "restore $Volume" }
    & docker rm -f $name | Out-Null
}

function Add-Row {
    param([string]$Stage, [string]$Result, [string]$Detail)
    $script:rows += [pscustomobject]@{ Stage = $Stage; Result = $Result; Detail = $Detail }
}

function Write-Report {
    Write-Host ''
    Write-Host '---- summary'
    $script:rows | ForEach-Object { Write-Host ('{0,-14} {1,-8} {2}' -f $_.Stage, $_.Result, $_.Detail) }
    if ($script:failed.Count -gt 0) {
        Write-Host "FAILED: $($script:failed -join ', ')"
        exit 1
    }
    Write-Host 'all stages passed'
    exit 0
}

# ---- stage: one node ----

function Invoke-Single {
    Write-Host "== single node"
    $text = [System.IO.File]::ReadAllText((Join-Path $repo 'docker-compose.yml'))
    $first = Join-Path $out 'restore-single-1.yml'
    $second = Join-Path $out 'restore-single-2.yml'
    # The repository's compose file leaves the administrator password empty (a random one is generated);
    # the drill writes its own password into the copies it runs.
    $text = $text.Replace('ARKOS_ADMIN_PASSWORD: ""', 'ARKOS_ADMIN_PASSWORD: "' + $Password + '"')
    [System.IO.File]::WriteAllText($first, $text.Replace('container_name: arkos', 'container_name: arkos-restore1').
        Replace('"9000:9000"', '"19000:9000"').Replace('"127.0.0.1:9001:9001"', '"127.0.0.1:19001:9001"'), $utf8)
    [System.IO.File]::WriteAllText($second, $text.Replace('container_name: arkos', 'container_name: arkos-restore2').
        Replace('"9000:9000"', '"19100:9000"').Replace('"127.0.0.1:9001:9001"', '"127.0.0.1:19101:9001"'), $utf8)
    $c1 = @('compose', '-f', $first, '-p', 'arkos-restore1')
    $c2 = @('compose', '-f', $second, '-p', 'arkos-restore2')
    $d1 = @('http://127.0.0.1:19000'); $a1 = @('http://127.0.0.1:19001')
    $d2 = @('http://127.0.0.1:19100'); $a2 = @('http://127.0.0.1:19101')
    $m1 = Join-Path $out 'restore-single-before.json'   # written before the backup
    $m2 = Join-Path $out 'restore-single-after.json'    # written after the backup
    $tgz = Join-Path $out 'restore-single-data.tgz'
    foreach ($f in $m1, $m2, $tgz) { if (Test-Path $f) { Remove-Item $f -Force } }

    Invoke-Compose $c1 @('down', '-v', '--remove-orphans') | Out-Null
    Invoke-Compose $c2 @('down', '-v', '--remove-orphans') | Out-Null
    if (-not (Start-Stack $c1 $d1 $a1)) { return }

    Write-Host "  write, $(Get-Date -Format HH:mm:ss)"
    Invoke-Smoke 'single-before' $d1 $a1 $m1 | Out-Null
    Invoke-Compose $c1 @('stop') | Out-Null
    $size = 0
    if (Save-Volume 'arkos-restore1_arkos-data' $tgz) { $size = (Get-Item $tgz).Length }
    Write-Host ("  backup taken while stopped: {0:N0} bytes" -f $size)
    Add-Row 'single' 'backup' ("{0:N0} bytes" -f $size)

    if (-not (Start-Stack $c1 $d1 $a1)) { return }
    Invoke-Smoke 'single-after-backup' $d1 $a1 $m2 | Out-Null
    Invoke-Compose $c1 @('stop') | Out-Null

    # The data is lost: the volume is removed together with the containers, then the backup goes into an empty one.
    Invoke-Compose $c1 @('down', '-v') | Out-Null
    Restore-Volume 'arkos-restore1_arkos-data' $tgz
    if (-not (Start-Stack $c1 $d1 $a1)) { return }
    Write-Host "  restored on the same node, $(Get-Date -Format HH:mm:ss)"
    $ok = Invoke-Smoke 'single-restored-old-objects' $d1 $a1 $m1 -VerifyOnly
    $ok = (Invoke-Smoke 'single-restored-newer-objects-gone' $d1 $a1 $m2 -VerifyOnly -ExpectMissing) -and $ok
    Show-LogErrors 'the restore' $c1
    Add-Row 'single' 'restore' $(if ($ok) { 'old objects back, newer objects gone' } else { 'see above' })

    # The same backup file on a node that stands for another machine.
    Invoke-Compose $c2 @('down', '-v', '--remove-orphans') | Out-Null
    Restore-Volume 'arkos-restore2_arkos-data' $tgz
    if (-not (Start-Stack $c2 $d2 $a2)) { return }
    Write-Host "  restored on a second node, $(Get-Date -Format HH:mm:ss)"
    $ok = Invoke-Smoke 'single-elsewhere-old-objects' $d2 $a2 $m1 -VerifyOnly
    $ok = (Invoke-Smoke 'single-elsewhere-newer-objects-gone' $d2 $a2 $m2 -VerifyOnly -ExpectMissing) -and $ok
    Add-Row 'single' 'elsewhere' $(if ($ok) { 'old objects back, newer objects gone' } else { 'see above' })

    if (-not $Keep) {
        Invoke-Compose $c1 @('down', '-v') | Out-Null
        Invoke-Compose $c2 @('down', '-v') | Out-Null
        Remove-Item $tgz -Force -ErrorAction SilentlyContinue
    }
}

# ---- stage: three nodes ----

function Get-ClusterCompose {
    $text = [System.IO.File]::ReadAllText((Join-Path $repo 'docker-compose.cluster.yml'))
    foreach ($n in 1..3) { $text = $text.Replace("container_name: arkos$n", "container_name: arkos-restore3-$n") }
    # The three nodes use their own ports so that this stage can run while the single node is still up (-Keep).
    foreach ($pair in @(@('9000:9000', '18000:9000'), @('9010:9000', '18010:9000'), @('9020:9000', '18020:9000'),
            @('127.0.0.1:9001:9001', '127.0.0.1:18001:9001'), @('127.0.0.1:9011:9001', '127.0.0.1:18011:9001'),
            @('127.0.0.1:9021:9001', '127.0.0.1:18021:9001'))) {
        $text = $text.Replace('"' + $pair[0] + '"', '"' + $pair[1] + '"')
    }
    # With ARKOS_DRILL_LOG_LEVEL set the nodes log at that level (for looking into a failure).
    if ($env:ARKOS_DRILL_LOG_LEVEL) {
        $text = $text.Replace("`n    ARKOS_REPLICAS: `"", ("`n    ARKOS_LOG_LEVEL: " + $env:ARKOS_DRILL_LOG_LEVEL + "`n    ARKOS_REPLICAS: `""))
    }
    $file = Join-Path $out 'restore-cluster.yml'
    [System.IO.File]::WriteAllText($file, $text, $utf8)
    return @('compose', '-f', $file, '-p', 'arkos-restore3')
}

function Invoke-ThreeNodes {
    Write-Host "== three nodes"
    $c = Get-ClusterCompose
    $d = @('http://127.0.0.1:18000', 'http://127.0.0.1:18010', 'http://127.0.0.1:18020')
    $a = @('http://127.0.0.1:18001', 'http://127.0.0.1:18011', 'http://127.0.0.1:18021')
    $before = Join-Path $out 'restore-three-before.json'
    $after = Join-Path $out 'restore-three-after.json'
    $latest = Join-Path $out 'restore-three-latest.json'   # written after the restore, before one node is put back
    $files = @(1..3 | ForEach-Object { Join-Path $out "restore-three-data$_.tgz" })
    foreach ($f in $before, $after, $latest) { if (Test-Path $f) { Remove-Item $f -Force } }
    foreach ($f in $files) { if (Test-Path $f) { Remove-Item $f -Force } }

    Invoke-Compose $c @('down', '-v', '--remove-orphans') | Out-Null
    if (-not (Start-Stack $c $d $a)) { return }
    Write-Host "  write, $(Get-Date -Format HH:mm:ss)"
    Invoke-Smoke 'three-before' $d $a $before | Out-Null

    # All three are stopped, backed up and started again.
    Invoke-Compose $c @('stop') | Out-Null
    $size = 0
    $saved = $true
    for ($i = 0; $i -lt 3; $i++) {
        if (Save-Volume "arkos-restore3_arkos$($i + 1)-data" $files[$i]) { $size += (Get-Item $files[$i]).Length } else { $saved = $false }
    }
    Write-Host ("  backup of all three taken while stopped: {0:N0} bytes" -f $size)
    Add-Row 'three-nodes' 'backup' ("{0:N0} bytes" -f $size)
    if (-not (Start-Stack $c $d $a)) { return }
    Invoke-Smoke 'three-after-backup' $d $a $after | Out-Null
    Invoke-Compose $c @('stop') | Out-Null

    # Everything is lost and comes back from the three backups together.
    Invoke-Compose $c @('down', '-v') | Out-Null
    for ($i = 0; $i -lt 3; $i++) { Restore-Volume "arkos-restore3_arkos$($i + 1)-data" $files[$i] }
    if (-not (Start-Stack $c $d $a)) { return }
    Write-Host "  all three restored, $(Get-Date -Format HH:mm:ss)"
    $ok = Invoke-Smoke 'three-restored-old-objects' $d $a $before -VerifyOnly
    $ok = (Invoke-Smoke 'three-restored-newer-objects-gone' $d $a $after -VerifyOnly -ExpectMissing) -and $ok
    Show-LogErrors 'the restore' $c
    Add-Row 'three-nodes' 'restore' $(if ($ok) { 'old objects back, newer objects gone' } else { 'see above' })

    # The cluster runs on and more objects are written. Then node 1 alone is put back from its old backup.
    Write-Host "  the cluster runs on, $(Get-Date -Format HH:mm:ss)"
    $latest = Join-Path $out 'restore-three-latest.json'
    if (Test-Path $latest) { Remove-Item $latest -Force }
    if (-not (Invoke-Smoke 'three-running-on' $d $a $latest)) { Add-Row 'one-of-three' 'write' 'see above'; return }
    Invoke-Compose $c @('stop') | Out-Null
    Restore-Volume 'arkos-restore3_arkos1-data' $files[0]
    if (-not (Start-Stack $c $d $a)) { return }
    Write-Host "  node 1 put back from its old backup, $(Get-Date -Format HH:mm:ss)"
    # Catching up takes a while, so the objects are asked for again until they are all there.
    $deadline = (Get-Date).AddSeconds(300)
    $ok = $false
    $tries = 0
    while (-not $ok) {
        $tries++
        $ok = (Invoke-Smoke 'one-of-three-keeps-older' $d $a $before -VerifyOnly -Quiet) -and
              (Invoke-Smoke 'one-of-three-keeps-newer' $d $a $latest -VerifyOnly -Quiet)
        if (-not $ok -and (Get-Date) -gt $deadline) { break }
        if (-not $ok) { Start-Sleep -Seconds 10 }
    }
    if ($ok) {
        Write-Host "    every object is readable again ($tries passes)"
    } else {
        Invoke-Smoke 'one-of-three-keeps-older' $d $a $before -VerifyOnly | Out-Null
        Invoke-Smoke 'one-of-three-keeps-newer' $d $a $latest -VerifyOnly | Out-Null
    }
    $health = Get-Health $a[0]
    if ($health) { Write-Host ('    cluster health: ' + ($health | ConvertTo-Json -Compress)) }
    if (-not $health -or $health.total -ne 3 -or $health.online -ne 3 -or $health.volumesBehind -ne 0) {
        $script:failed += 'one-of-three health'
        $ok = $false
        Write-Host '    the cluster does not report itself healthy'
    }
    Show-LogErrors 'putting one node back' $c
    Add-Row 'one-of-three' 'restore' $(if ($ok) { 'the newer data stays, the cluster is healthy' } else { 'see above' })

    if (-not $Keep) {
        Invoke-Compose $c @('down', '-v') | Out-Null
        foreach ($f in $files) { Remove-Item $f -Force -ErrorAction SilentlyContinue }
    }
}

try {
    Invoke-Single
    Invoke-ThreeNodes
} catch {
    Write-Host "the drill stopped: $($_.Exception.Message)"
    $script:failed += 'exception'
    if (-not $Keep) {
        foreach ($p in 'arkos-restore1', 'arkos-restore2', 'arkos-restore3') {
            & docker compose -p $p down -v --remove-orphans 2>$null | Out-Null
        }
    }
}
Write-Report
