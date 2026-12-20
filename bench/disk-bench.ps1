# Check what each node has on disk. Objects are written, then every node's data directory is measured and compared with
# what the cluster says it holds (the volumes it has a copy of, and their lengths) and with what was uploaded (every object
# is stored as many times as the replica setting says). Then the objects are deleted and the same is measured again,
# right after the delete and again after a waiting period.
# Usage: .\disk-bench.ps1 -Image arkos:smoke -Label disk [-Duration 40] [-WatchSeconds 600] [-Keep]
# Results go to .\results\disk-<Label>.txt next to this script.
# NOTE: keep this file ASCII only. Windows PowerShell 5.1 reads BOM-less files as ANSI.
param(
  [Parameter(Mandatory = $true)][string]$Image,
  [string]$Label = 'disk',
  [int]$Duration = 40,
  [string]$Size = '1MiB',
  [int]$Concurrency = 16,
  [int]$WatchSeconds = 600,
  [int]$Nodes = 3,
  [string]$Replicas = '2',
  [string]$ClientImage = 'arkos-bench:linux',
  [switch]$Keep,
  [string]$Root = ''
)
if ($Label -notmatch '^[a-z0-9][a-z0-9-]*$') { throw 'the label may only contain lower-case letters, digits and hyphens' }
if (-not $Root) { $Root = $PSScriptRoot }
$ErrorActionPreference = 'Continue'
# Proxy variables make the docker CLI fail to reach the local daemon on some machines. They are only removed in this process.
foreach ($n in 'NO_PROXY', 'HTTP_PROXY', 'HTTPS_PROXY', 'ALL_PROXY', 'no_proxy', 'http_proxy', 'https_proxy', 'all_proxy') { Remove-Item "Env:$n" -ErrorAction SilentlyContinue }
[Console]::OutputEncoding = [System.Text.Encoding]::UTF8
$net = 'arkos-disk'
$pass = 'Bench12345!' # Administrator of the throwaway cluster. Not a secret: the cluster only lives inside the Docker network.
$res = Join-Path $Root 'results'
New-Item -ItemType Directory -Force $res | Out-Null
$outFile = Join-Path $res "disk-$Label.txt"
$shPath = ($PSScriptRoot -replace '\\', '/') + '/disk-usage.sh'
$names = @(1..$Nodes | ForEach-Object { "d$_" })
$containers = @($names | ForEach-Object { "arkos-$_" })
$peers = ($names | ForEach-Object { "$_=$($_):9002" }) -join ','
# Console ports on the host (19501, 19511, ...) so the script can ask the cluster what it holds.
$consolePort = @{}
for ($i = 1; $i -le $Nodes; $i++) { $consolePort[$i] = 19501 + 10 * ($i - 1) }
$bucket = "dk-$Label"
$epsAll = ($names | ForEach-Object { "http://$($_):9000" }) -join ','
$admin1 = 'http://' + $names[0] + ':9001'
$copies = [int]$Replicas
$tokens = @{}

function Say([string]$s) {
  $line = "[$(Get-Date -Format HH:mm:ss)] $s"
  Write-Host $line
  Add-Content $outFile $line -Encoding UTF8
}
function Teardown {
  # Stop every node first, all at once. Removing them one by one makes the survivors watch their peers vanish
  # and start elections, which has nothing to do with this test.
  docker stop -t 20 $containers 2>$null | Out-Null
  foreach ($n in $names) {
    docker logs --tail 3000 "arkos-$n" 2>&1 | Select-Object -Last 3000 | Set-Content (Join-Path $res "disk-$Label-$n.log") -Encoding UTF8
    docker rm -f "arkos-$n" 2>$null | Out-Null
    docker volume rm "arkos-disk-$n" 2>$null | Out-Null
  }
}

Add-Type -AssemblyName System.Net.Http
$handler = New-Object System.Net.Http.HttpClientHandler
$handler.UseProxy = $false
$http = New-Object System.Net.Http.HttpClient($handler)
$http.Timeout = [TimeSpan]::FromSeconds(60)
function Call([int]$Node, [string]$Method, [string]$Path, $Body, [string]$Token) {
  $req = New-Object System.Net.Http.HttpRequestMessage([System.Net.Http.HttpMethod]::new($Method), "http://127.0.0.1:$($consolePort[$Node])$Path")
  if ($null -ne $Body) {
    $json = $Body | ConvertTo-Json -Compress -Depth 6
    $req.Content = New-Object System.Net.Http.StringContent($json, [System.Text.Encoding]::UTF8, 'application/json')
  }
  if ($Token) { $req.Headers.Authorization = [System.Net.Http.Headers.AuthenticationHeaderValue]::new('Bearer', $Token) }
  $resp = $http.SendAsync($req).GetAwaiter().GetResult()
  $text = $resp.Content.ReadAsStringAsync().GetAwaiter().GetResult()
  return [pscustomobject]@{ Status = [int]$resp.StatusCode; Text = $text }
}
function Token([int]$Node) {
  if ($tokens[$Node]) { return $tokens[$Node] }
  $login = Call $Node 'POST' '/api/v1/auth/login' @{ username = 'admin'; password = $pass }
  $t = ($login.Text | ConvertFrom-Json).data.accessToken
  if ($t) { $tokens[$Node] = $t }
  return $t
}
function Health([int[]]$TryNodes) {
  foreach ($n in $TryNodes) {
    try {
      $t = Token $n
      if (-not $t) { continue }
      $c = (Call $n 'GET' '/api/v1/cluster' $null $t).Text | ConvertFrom-Json
      if (-not $c.data) { $tokens.Remove($n); continue }
      $h = $c.data.health
      return [pscustomobject]@{
        Online = @($c.data.nodes | Where-Object { $_.status -eq 'online' }).Count; Leader = $c.data.leaderId
        Shards = $h.shards; Under = $h.underReplicated; Unavailable = $h.unavailable
        VolUnder = $h.volumesUnderReplicated; VolUnavail = $h.volumesUnavailable; VolBehind = $h.volumesBehind
      }
    } catch { }
  }
  return $null
}
function HealthLine($h) {
  if ($null -eq $h) { return 'cluster not reachable' }
  return "online=$($h.Online) leader=$($h.Leader) shards=$($h.Shards) underReplicated=$($h.Under) unavailable=$($h.Unavailable) volumesUnderReplicated=$($h.VolUnder) volumesUnavailable=$($h.VolUnavail) volumesBehind=$($h.VolBehind)"
}
function WaitSettled([int]$Seconds) {
  $deadline = (Get-Date).AddSeconds($Seconds)
  $start = Get-Date
  while ((Get-Date) -lt $deadline) {
    $h = Health @(1..$Nodes)
    if ($null -ne $h -and $h.Online -eq $Nodes -and $h.Under -eq 0 -and $h.Unavailable -eq 0 -and $h.VolUnder -eq 0 -and $h.VolUnavail -eq 0 -and $h.VolBehind -eq 0) {
      return [pscustomobject]@{ Ok = $true; Took = [int]((Get-Date) - $start).TotalSeconds; Health = $h }
    }
    Start-Sleep -Seconds 3
  }
  return [pscustomobject]@{ Ok = $false; Took = [int]((Get-Date) - $start).TotalSeconds; Health = (Health @(1..$Nodes)) }
}
function GetVolumes([int]$Node) {
  try {
    $t = Token $Node
    if (-not $t) { return $null }
    $r = (Call $Node 'GET' '/api/v1/cluster/volumes' $null $t).Text | ConvertFrom-Json
    if (-not $r.data) { return $null }
    return @($r.data.volumes)
  } catch { return $null }
}
# MeasureNode reads the data directory of a node with a throwaway busybox container (the arkos image has no shell).
# (Not "Measure": in Windows PowerShell that name is a built-in alias of Measure-Object, and an alias wins over a function.)
function MeasureNode([string]$Node) {
  $o = @(docker run --rm -v "arkos-disk-${Node}:/data:ro" -v "${shPath}:/u.sh:ro" busybox sh /u.sh /data 2>&1 | ForEach-Object { "$_" })
  $m = [ordered]@{ Total = [int64]0; Files = 0; VolCount = 0; VolBytes = [int64]0; Dirs = @(); Raw = @() }
  foreach ($l in $o) {
    $p = $l -split '\s+'
    if ($p[0] -eq 'TOTAL') { $m.Total = [int64]$p[1]; $m.Files = [int]$p[2] }
    elseif ($p[0] -eq 'DIR') { $m.Dirs += ('{0}={1}MiB/{2}f' -f $p[3], [int]([int64]$p[1] / 1MB), $p[2]) }
    elseif ($p[0] -eq 'VOL') { $m.VolCount = [int]$p[1]; $m.VolBytes = [int64]$p[2] }
    else { $m.Raw += $l }
  }
  return [pscustomobject]$m
}
function MiB([int64]$b) { return [math]::Round($b / 1MB, 1) }
# Report measures every node and compares it with what the cluster says the node holds. Returns the rows.
function Report([string]$Title) {
  Say "--- $Title"
  $rows = @()
  $all = $true
  foreach ($n in 1..$Nodes) {
    $d = MeasureNode $names[$n - 1]
    $vols = GetVolumes $n
    $api = [int64]0
    $mine = 0
    $states = @()
    if ($null -ne $vols) {
      foreach ($v in $vols) {
        if ($v.here) { $api += [int64]$v.length; $mine++ }
        $states += ('{0}:{1}:{2}MiB' -f $v.id.Substring(0, 3), $v.state, (MiB ([int64]$v.length)))
      }
    }
    $other = [int64]($d.Total - $d.VolBytes)
    $slack = [math]::Max(64MB, [int64]($api * 0.02))
    $match = ([math]::Abs($d.VolBytes - $api) -le $slack)
    if (-not $match) { $all = $false }
    Say ("  node {0}: disk {1} MiB in {2} files | volume files {3}, {4} MiB on disk, {5} MiB by the cluster | other {6} MiB | volumes here {7} | {8}" -f $n, (MiB $d.Total), $d.Files, $d.VolCount, (MiB $d.VolBytes), (MiB $api), (MiB $other), $mine, $(if ($match) { 'disk and cluster agree' } else { 'DISK AND CLUSTER DISAGREE' }))
    Say ("          layout: {0}" -f ($d.Dirs -join '  '))
    Say ("          volumes: {0}" -f ($states -join '  '))
    foreach ($r in $d.Raw) { Say "          $r" }
    $rows += [pscustomobject]@{ Node = $n; Disk = $d.Total; VolDisk = $d.VolBytes; Api = $api; Other = $other }
  }
  $sum = [int64]0
  foreach ($r in $rows) { $sum += $r.Api }
  Say ("  volume bytes held by all nodes together: {0} MiB" -f (MiB $sum))
  return [pscustomobject]@{ Rows = $rows; Sum = $sum; Agree = $all }
}
function Results([string]$Title, [string[]]$Lines) {
  Say "--- $Title"
  $Lines | Where-Object { $_ -match '==|^\s*(put|get|head|multipart)\s|^\S*\s*\[?\s*\d+s\]?\s' } | Select-Object -Last 30 | ForEach-Object { Say "  $($_.Trim())" }
}
# VolumeBytesOnDisk adds up the size of the volume files on every node. It prints nothing, so it can be polled.
function VolumeBytesOnDisk {
  [int64]$sum = 0
  foreach ($n in $names) { $sum += (MeasureNode $n).VolBytes }
  return $sum
}
function WaitHealthy {
  $deadline = (Get-Date).AddSeconds(90)
  while ((Get-Date) -lt $deadline) {
    $ok = $true
    foreach ($n in $names) {
      docker exec "arkos-$n" /arkos healthcheck 2>$null | Out-Null
      if ($LASTEXITCODE -ne 0) { $ok = $false }
    }
    if ($ok) { return $true }
    Start-Sleep -Seconds 2
  }
  return $false
}

Set-Content $outFile '' -Encoding UTF8
Say "disk bench: image=$Image nodes=$Nodes replicas=$Replicas upload=${Duration}s of $Size objects at $Concurrency concurrent, then delete and watch for $WatchSeconds s"
docker network inspect $net 2>$null | Out-Null
if ($LASTEXITCODE -ne 0) { docker network create $net | Out-Null }
docker rm -f $containers 2>$null | Out-Null
docker volume rm ($names | ForEach-Object { "arkos-disk-$_" }) 2>$null | Out-Null

foreach ($n in $names) {
  $i = [int]$n.Substring(1)
  docker run -d --name "arkos-$n" --network $net --network-alias $n --hostname $n `
    --env ARKOS_CONSOLE_ADDRESS=:9001 --env ARKOS_INTERNAL_ADDR=:9002 `
    --env ARKOS_PEERS=$peers --env ARKOS_CLUSTER_SECRET=bench-cluster-secret-not-for-production `
    --env ARKOS_REPLICAS=$Replicas --env ARKOS_REGION=us-east-1 `
    --env ARKOS_ADMIN_USER=admin --env "ARKOS_ADMIN_PASSWORD=$pass" `
    --env "ARKOS_NODE_ID=$n" --env "ARKOS_ADVERTISE_ADDR=$n:9002" `
    -p "127.0.0.1:$($consolePort[$i]):9001" `
    -v "arkos-disk-${n}:/data" $Image | Out-Null
  if ($LASTEXITCODE -ne 0) { throw "container $n did not start" }
}
if (-not (WaitHealthy)) { Say 'nodes did not get ready within 90s'; Teardown; exit 1 }
$settle = WaitSettled 120
Say "cluster up and settled in $($settle.Took)s: $(HealthLine $settle.Health)"
if (-not $settle.Ok) { Say 'the cluster never settled before the load; giving up'; if (-not $Keep) { Teardown }; exit 1 }
Start-Sleep -Seconds 5
$empty = Report 'empty cluster'

# Upload. The objects stay, and their list (with checksums) is kept for a read-back.
$up = @(docker run --rm --network $net -v arkos-bench-out:/out $ClientImage -endpoints $epsAll -admin-endpoint $admin1 `
  -admin-user admin -password $pass -bucket $bucket -duration "${Duration}s" -report 0 -size $Size -concurrency $Concurrency `
  -workload 'put=100' -timeout 60s -keep -keep-key -json "/out/$Label.json" -save-list "/out/$Label.tsv" 2>&1 | ForEach-Object { "$_" })
$upOk = ($LASTEXITCODE -eq 0)
Results 'upload' $up
$objects = 0
$sumLine = @($up | Where-Object { $_ -match '^== ' } | Select-Object -Last 1)
if ($sumLine.Count -gt 0 -and $sumLine[0] -match ' (\d+) ') { $objects = [int]$Matches[1] }
$bytes = [int64]$objects
switch -Wildcard ($Size) {
  '*KiB' { $bytes = $bytes * 1KB }
  '*MiB' { $bytes = $bytes * 1MB }
  '*GiB' { $bytes = $bytes * 1GB }
  default { $bytes = $bytes * [int64]($Size -replace '\D', '') }
}
Say "uploaded $objects objects, $([math]::Round($bytes / 1GB, 2)) GiB; with $copies copies each the volumes should hold about $([math]::Round($bytes * $copies / 1GB, 2)) GiB in total"
Start-Sleep -Seconds 10
$settle = WaitSettled 120
Say "after the upload: $(HealthLine $settle.Health)"
$full = Report 'after the upload'
$want = $bytes * $copies
$ratio = 0
if ($want -gt 0) { $ratio = [math]::Round($full.Sum / $want, 3) }
Say ("  all nodes together hold {0}x of what was uploaded times {1} copies" -f $ratio, $copies)
$copiesOk = ($want -gt 0 -and $ratio -ge 0.97 -and $ratio -le 1.05)
if (-not $copiesOk) { Say '  that is not within 3 percent above and 5 percent below: something is stored more often or less often than it should be' }

$read = @(docker run --rm --network $net -v arkos-bench-out:/out $ClientImage -endpoints $epsAll -admin-endpoint $admin1 `
  -admin-user admin -password $pass -bucket $bucket -verify "/out/$Label.tsv" -timeout 60s 2>&1 | ForEach-Object { "$_" })
$readOk = ($LASTEXITCODE -eq 0)
Say "every uploaded object reads back the same: $readOk"

# Delete everything and watch whether the space comes back.
$del = @(docker run --rm --network $net -v arkos-bench-out:/out $ClientImage -endpoints $epsAll -admin-endpoint $admin1 `
  -admin-user admin -password $pass -bucket $bucket -purge -timeout 60s 2>&1 | ForEach-Object { "$_" })
Say '--- delete'
$del | Select-Object -Last 6 | ForEach-Object { Say "  $($_.Trim())" }
$justGone = Report 'right after the delete'

# The volumes are not full, so nothing seals them right away. A volume that has not grown for five minutes is sealed
# once at least 30 percent of it is garbage, and a sealed volume is compacted a minute later: the space should come
# back within about ten minutes. Watch for it instead of sleeping a fixed time.
$t0 = Get-Date
$floor = [math]::Max(64MB, [int64]($full.Sum * 0.02))
$back = $false
while (((Get-Date) - $t0).TotalSeconds -lt $WatchSeconds) {
  Start-Sleep -Seconds 30
  if ((VolumeBytesOnDisk) -le $floor) { $back = $true; break }
}
$waited = [int]((Get-Date) - $t0).TotalSeconds
$settle = WaitSettled 60
Say "cluster $waited s after the delete: $(HealthLine $settle.Health)"
$later = Report "$waited s after the delete"
Say ("  space in volume files: {0} MiB after the upload, {1} MiB right after the delete, {2} MiB later: {3} MiB came back" -f (MiB ($full.Sum)), (MiB ($justGone.Sum)), (MiB ($later.Sum)), (MiB ($justGone.Sum - $later.Sum)))
Say "the space taken by the deleted objects came back: $back"
if (-not $back) { Say "  more than $([math]::Round($floor / 1MB, 1)) MiB of volume files were still on disk after $waited s" }

foreach ($n in $names) {
  $log = @(docker logs --tail 3000 "arkos-$n" 2>&1 | ForEach-Object { "$_" })
  $log | Set-Content (Join-Path $res "disk-$Label-$n.log") -Encoding UTF8
  $err = @($log | Where-Object { $_ -match 'level=(ERROR|FATAL)|panic:' }).Count
  $warn = @($log | Where-Object { $_ -match 'level=WARN' }).Count
  Say "log of $n (last 3000 lines): $err error line(s), $warn warning line(s)"
  $log | Where-Object { $_ -match 'level=(ERROR|FATAL)|panic:' } | Select-Object -First 5 | ForEach-Object { Say "    $_" }
}
Say '=== verdict'
$passed = ($upOk -and $readOk -and $empty.Agree -and $full.Agree -and $justGone.Agree -and $later.Agree -and $copiesOk -and $back)
Say "checks: upload=$upOk read-back=$readOk disk-matches-cluster(empty=$($empty.Agree) full=$($full.Agree) after-delete=$($justGone.Agree) later=$($later.Agree)) copies-as-configured=$copiesOk space-comes-back=$back"
Say $(if ($passed) { 'DISK BENCH PASSED' } else { 'DISK BENCH FAILED' })
if (-not $Keep) { Teardown }
else { Say 'the cluster is left running: docker rm -f ' + ($containers -join ' ') + ' removes it' }
$http.Dispose()
if (-not $passed) { exit 1 }
