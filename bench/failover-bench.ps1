# Benchmark a cluster while one node is killed without warning in the middle of the load, then check every uploaded
# object: first from the nodes that stayed up, again after the cluster has copied everything to other nodes, and a last
# time from all nodes once the killed one is back (it keeps its data directory).
# Usage: .\failover-bench.ps1 -Image arkos:smoke -Label failover [-Duration 120] [-StopAfter 40] [-StopNode 3] [-Size 1MiB] [-Keep]
# Results go to .\results\ under this directory: failover-<Label>.txt (the report) and failover-<Label>-<node>.log (log tails).
# NOTE: keep this file ASCII only. Windows PowerShell 5.1 reads BOM-less files as ANSI.
param(
  [Parameter(Mandatory = $true)][string]$Image,
  [string]$Label = 'failover',
  # How long the load runs.
  [int]$Duration = 120,
  # The node is killed this many seconds after the load starts.
  [int]$StopAfter = 40,
  [int]$StopNode = 3,
  [string]$Size = '1MiB',
  [int]$Concurrency = 32,
  [string]$Workload = 'put=50,get=40,head=10',
  [int]$Nodes = 3,
  [string]$Replicas = '2',
  [string]$ClientImage = 'arkos-bench:linux',
  [switch]$Keep,
  [string]$Root = ''
)
if ($Label -notmatch '^[a-z0-9][a-z0-9-]*$') { throw 'the label may only contain lower-case letters, digits and hyphens' }
if (-not $Root) { $Root = $PSScriptRoot }
if ($StopNode -lt 1 -or $StopNode -gt $Nodes) { throw '-StopNode has to be between 1 and -Nodes' }
if ($StopAfter -ge $Duration -or $StopAfter -lt 5) { throw '-StopAfter has to be at least 5 and less than -Duration' }
$ErrorActionPreference = 'Continue'
# Proxy variables make the docker CLI fail to reach the local daemon on some machines. They are only removed in this process.
foreach ($n in 'NO_PROXY', 'HTTP_PROXY', 'HTTPS_PROXY', 'ALL_PROXY', 'no_proxy', 'http_proxy', 'https_proxy', 'all_proxy') { Remove-Item "Env:$n" -ErrorAction SilentlyContinue }
[Console]::OutputEncoding = [System.Text.Encoding]::UTF8
$net = 'arkos-failover'
$pass = 'Bench12345!' # Administrator of the throwaway cluster. Not a secret: the cluster only lives inside the Docker network.
$res = Join-Path $Root 'results'
New-Item -ItemType Directory -Force $res | Out-Null
$outFile = Join-Path $res "failover-$Label.txt"
$names = @(1..$Nodes | ForEach-Object { "f$_" })
$containers = @($names | ForEach-Object { "arkos-$_" })
$peers = ($names | ForEach-Object { "$_=$($_):9002" }) -join ','
# Console ports on the host (19301, 19311, ...) so the script can ask the cluster how it is doing.
$consolePort = @{}
for ($i = 1; $i -le $Nodes; $i++) { $consolePort[$i] = 19301 + 10 * ($i - 1) }
$client = 'arkos-failover-client'
$bucket = "fo-$Label"
$list = "/out/$Label-list.tsv"
$live = @($names | Where-Object { $_ -ne "f$StopNode" })
$liveIdx = @(1..$Nodes | Where-Object { $_ -ne $StopNode })
$epsAll = ($names | ForEach-Object { "http://$($_):9000" }) -join ','
$epsLive = ($live | ForEach-Object { "http://$($_):9000" }) -join ','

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
    docker logs --tail 2000 "arkos-$n" 2>&1 | Select-Object -Last 2000 | Set-Content (Join-Path $res "failover-$Label-$n.log") -Encoding UTF8
    docker rm -f "arkos-$n" 2>$null | Out-Null
    docker volume rm "arkos-failover-$n" 2>$null | Out-Null
  }
  docker rm -f $client 2>$null | Out-Null
}

Add-Type -AssemblyName System.Net.Http
$handler = New-Object System.Net.Http.HttpClientHandler
$handler.UseProxy = $false
$http = New-Object System.Net.Http.HttpClient($handler)
$http.Timeout = [TimeSpan]::FromSeconds(30)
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
# Health asks a node that is up: how many nodes are online, how many partitions and volumes are short of copies.
function Health([int[]]$TryNodes) {
  foreach ($n in $TryNodes) {
    try {
      $login = Call $n 'POST' '/api/v1/auth/login' @{ username = 'admin'; password = $pass }
      $token = ($login.Text | ConvertFrom-Json).data.accessToken
      if (-not $token) { continue }
      $c = (Call $n 'GET' '/api/v1/cluster' $null $token).Text | ConvertFrom-Json
      if (-not $c.data) { continue }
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
# CopiesEven asks every node that is up for its volumes and checks that each volume is present and of the same
# length on every listed copy that is up. The health counters can be back to zero while a copy is still a few
# records short. Returns what is wrong (empty when everything matches). Only meaningful while nothing is written.
function CopiesEven([int[]]$TryNodes) {
  $own = @{}
  foreach ($n in $TryNodes) {
    try {
      $login = Call $n 'POST' '/api/v1/auth/login' @{ username = 'admin'; password = $pass }
      $token = ($login.Text | ConvertFrom-Json).data.accessToken
      if (-not $token) { continue }
      $v = (Call $n 'GET' '/api/v1/cluster/volumes' $null $token).Text | ConvertFrom-Json
      foreach ($x in @($v.data)) { $own["$n/$($x.id)"] = $x }
    } catch { }
  }
  $bad = New-Object System.Collections.Generic.List[string]
  $table = @{}
  foreach ($k in @($own.Keys)) { if (-not $table.ContainsKey([string]$own[$k].id)) { $table[[string]$own[$k].id] = $own[$k] } }
  foreach ($id in @($table.Keys)) {
    $len = $null
    foreach ($r in @($table[$id].replicas)) {
      if (-not $r) { continue }
      $i = [int]("$r").Substring(1)
      if ($TryNodes -notcontains $i) { continue }
      $o = $own["$i/$id"]
      if ($null -eq $o -or -not $o.here) { $bad.Add("$id missing on $r"); continue }
      if ($null -eq $len) { $len = $o.length } elseif ($o.length -ne $len) { $bad.Add("$id differs on $r") }
    }
  }
  return ,$bad.ToArray()
}
# WaitSettled waits until everything has the copies it should have. With -Even it also waits until every listed
# copy of every volume has the same length (only use it after the load has stopped).
function WaitSettled([int]$WantOnline, [int]$Seconds, [switch]$Even) {
  $deadline = (Get-Date).AddSeconds($Seconds)
  $start = Get-Date
  while ((Get-Date) -lt $deadline) {
    $h = Health $liveIdx
    if ($null -ne $h -and $h.Online -eq $WantOnline -and $h.Under -eq 0 -and $h.Unavailable -eq 0 -and $h.VolUnder -eq 0 -and $h.VolUnavail -eq 0 -and $h.VolBehind -eq 0 -and (-not $Even -or @((CopiesEven $liveIdx)).Count -eq 0)) {
      return [pscustomobject]@{ Ok = $true; Took = [int]((Get-Date) - $start).TotalSeconds; Health = $h }
    }
    Start-Sleep -Seconds 3
  }
  return [pscustomobject]@{ Ok = $false; Took = [int]((Get-Date) - $start).TotalSeconds; Health = (Health $liveIdx) }
}
# Verify reads every object of the list back and compares the content. It passes when the client exits with 0.
function Verify([string]$Title, [string]$Eps) {
  $admin = 'http://' + @($live)[0] + ':9001'
  $o = @(docker run --rm --network $net -v arkos-bench-out:/out $ClientImage -endpoints $Eps -admin-endpoint $admin `
    -admin-user admin -password $pass -bucket $bucket -verify $list -timeout 60s 2>&1 | ForEach-Object { "$_" })
  $ok = ($LASTEXITCODE -eq 0)
  $count = ($o | Where-Object { $_ -match '^\S+\s+(\d+)\D+\d+\D+\d+\s*$' } | Select-Object -Last 1)
  $n = ''
  if ($count -match '^\S+\s+(\d+)\D+') { $n = $Matches[1] }
  Say "$Title : objects=$n result=$(if ($ok) { 'all the same' } else { 'MISMATCH' })"
  $o | Where-Object { $_ -notmatch '^\S+\s+\d+\D+\d+\D+\d+\s*$' } | Select-Object -Last 8 | ForEach-Object { Say "    $_" }
  return $ok
}

Set-Content $outFile '' -Encoding UTF8
Say "failover bench: image=$Image nodes=$Nodes replicas=$Replicas load=${Duration}s size=$Size concurrency=$Concurrency workload=$Workload node f$StopNode is killed ${StopAfter}s after the load starts"
docker network inspect $net 2>$null | Out-Null
if ($LASTEXITCODE -ne 0) { docker network create $net | Out-Null }
docker rm -f ($containers + @($client)) 2>$null | Out-Null
docker volume rm ($names | ForEach-Object { "arkos-failover-$_" }) 2>$null | Out-Null
docker volume inspect arkos-bench-out 2>$null | Out-Null
if ($LASTEXITCODE -ne 0) { docker volume create arkos-bench-out | Out-Null }

foreach ($n in $names) {
  $i = [int]$n.Substring(1)
  docker run -d --name "arkos-$n" --network $net --network-alias $n --hostname $n `
    --env ARKOS_CONSOLE_ADDRESS=:9001 --env ARKOS_INTERNAL_ADDR=:9002 `
    --env ARKOS_PEERS=$peers --env ARKOS_CLUSTER_SECRET=bench-cluster-secret-not-for-production `
    --env ARKOS_REPLICAS=$Replicas --env ARKOS_REGION=us-east-1 `
    --env ARKOS_ADMIN_USER=admin --env "ARKOS_ADMIN_PASSWORD=$pass" `
    --env "ARKOS_NODE_ID=$n" --env "ARKOS_ADVERTISE_ADDR=$n:9002" `
    -p "127.0.0.1:$($consolePort[$i]):9001" `
    -v "arkos-failover-${n}:/data" $Image | Out-Null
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
if (-not $ready) { Say 'nodes did not get ready within 90s'; Teardown; exit 1 }
$settle = WaitSettled $Nodes 120
Say "cluster up and settled in $($settle.Took)s: $(HealthLine $settle.Health)"
if (-not $settle.Ok) { Say 'the cluster never settled before the load; giving up'; if (-not $Keep) { Teardown }; exit 1 }
Start-Sleep -Seconds 5

# The load. It keeps its objects and writes the list of uploaded ones, with their checksums, for the checks below.
docker run -d --name $client --network $net -v arkos-bench-out:/out $ClientImage `
  -endpoints $epsAll -admin-endpoint ('http://' + $names[0] + ':9001') -admin-user admin -password $pass -bucket $bucket `
  -duration "${Duration}s" -report 5s -size $Size -concurrency $Concurrency -workload $Workload -timeout 60s `
  -keep -keep-key -json "/out/$Label.json" -save-list $list | Out-Null
if ($LASTEXITCODE -ne 0) { Say 'the bench client did not start'; if (-not $Keep) { Teardown }; exit 1 }
Start-Sleep -Seconds $StopAfter
docker kill "arkos-f$StopNode" 2>&1 | Out-Null
Say "killed node f$StopNode without warning while the load was running"
docker wait $client | Out-Null
$lines = @(docker logs $client 2>&1 | ForEach-Object { "$_" })
docker rm $client 2>$null | Out-Null
$lines | Set-Content (Join-Path $res "failover-$Label-client.log") -Encoding UTF8
Say '--- bench client: errors over time (report periods with errors only: at <seconds> <errors> <ops>)'
# A report line has the form: [  45s]  173 ops/s  5.4 MiB/s  <word> 2133  <word> 20787  <word> (errors, then ops, are the 4th and 2nd tokens from the end).
$lines | Where-Object { $_ -match '^\[\s*\d+s\]' } | ForEach-Object {
  $t = $_.Trim() -split '\s+'
  if ($t.Count -ge 4 -and $t[$t.Count - 4] -match '^\d+$' -and [int]$t[$t.Count - 4] -gt 0) {
    Say ('  at ' + [regex]::Match($_, '^\[\s*(\d+)s\]').Groups[1].Value + 's errors ' + $t[$t.Count - 4] + ' ops ' + $t[$t.Count - 2])
  }
}
Say '--- bench client: results'
$lines | Where-Object { $_ -match '^\s*(put|get|head|multipart)\s' } | ForEach-Object { Say "  $($_.Trim())" }
Say '--- bench client: last lines'
$lines | Select-Object -Last 25 | ForEach-Object { Say "  $_" }

$okA = Verify 'check 1, right after the load: every uploaded object read back from the nodes that stayed up' $epsLive
Say "cluster then: $(HealthLine (Health $liveIdx))"
$settle = WaitSettled ($Nodes - 1) 600 -Even
Say "copies restored while the node is still down: $(if ($settle.Ok) { 'done' } else { 'NOT done within 10 minutes' }) after $($settle.Took)s: $(HealthLine $settle.Health)"
$okB = Verify 'check 2, after the copies were restored: the same objects from the nodes that stayed up' $epsLive

docker start "arkos-f$StopNode" 2>&1 | Out-Null
Say "started node f$StopNode again (it kept its data directory)"
$settle = WaitSettled $Nodes 600 -Even
Say "back to $Nodes nodes: $(if ($settle.Ok) { 'settled' } else { 'NOT settled within 10 minutes' }) after $($settle.Took)s: $(HealthLine $settle.Health)"
if (-not $settle.Ok) { Say ('  copies that still differ: ' + ((CopiesEven $liveIdx) -join ', ')) }
$okC = Verify "check 3, from all $Nodes nodes" $epsAll

foreach ($n in $names) {
  $log = @(docker logs --tail 3000 "arkos-$n" 2>&1 | ForEach-Object { "$_" })
  $log | Set-Content (Join-Path $res "failover-$Label-$n.log") -Encoding UTF8
  $err = @($log | Where-Object { $_ -match 'level=(ERROR|FATAL)|panic:' }).Count
  $warn = @($log | Where-Object { $_ -match 'level=WARN' }).Count
  Say "log of $n (last 3000 lines): $err error line(s), $warn warning line(s)"
  $log | Where-Object { $_ -match 'level=(ERROR|FATAL)|panic:' } | Select-Object -First 5 | ForEach-Object { Say "    $_" }
}
Say '=== verdict'
$passed = ($okA -and $okB -and $okC -and $settle.Ok)
Say "checks: after-load=$okA after-replication=$okB after-restart=$okC settled=$($settle.Ok)"
Say $(if ($passed) { 'FAILOVER BENCH PASSED' } else { 'FAILOVER BENCH FAILED' })
if (-not $Keep) { Teardown }
else { Say 'the cluster is left running: docker rm -f ' + ($containers -join ' ') + ' removes it' }
$http.Dispose()
if (-not $passed) { exit 1 }
