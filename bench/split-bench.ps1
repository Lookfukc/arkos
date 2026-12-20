# Watch an object partition split. More than the split size (1 GiB) of small objects is written into one bucket, a mixed
# load keeps running meanwhile, and the script checks that (1) the partition is split in two, (2) every node has both halves,
# (3) every object written before, during and after the split reads back the same, also after a whole-cluster restart.
# Usage: .\split-bench.ps1 -Image arkos:smoke -Label split [-BulkSeconds 60] [-WatchSeconds 420] [-Keep]
# Results go to .\results\ under this directory: split-<Label>.txt (the report) and split-<Label>-<node>.log (log tails).
# NOTE: keep this file ASCII only. Windows PowerShell 5.1 reads BOM-less files as ANSI.
param(
  [Parameter(Mandatory = $true)][string]$Image,
  [string]$Label = 'split',
  # How long the bulk upload runs. 60 KiB objects are kept inside the metadata, so the partition grows by about 60 KiB per object.
  [int]$BulkSeconds = 60,
  [string]$Size = '60KiB',
  # How long the mixed load keeps running after the bulk upload (the split is checked meanwhile).
  [int]$WatchSeconds = 420,
  [int]$Concurrency = 32,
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
$net = 'arkos-split'
$pass = 'Bench12345!' # Administrator of the throwaway cluster. Not a secret: the cluster only lives inside the Docker network.
$res = Join-Path $Root 'results'
New-Item -ItemType Directory -Force $res | Out-Null
$outFile = Join-Path $res "split-$Label.txt"
$names = @(1..$Nodes | ForEach-Object { "s$_" })
$containers = @($names | ForEach-Object { "arkos-$_" })
$peers = ($names | ForEach-Object { "$_=$($_):9002" }) -join ','
# Console ports on the host (19401, 19411, ...) so the script can ask the cluster how it is doing.
$consolePort = @{}
for ($i = 1; $i -le $Nodes; $i++) { $consolePort[$i] = 19401 + 10 * ($i - 1) }
$client2 = 'arkos-split-client'
$bucket = "sp-$Label"
$epsAll = ($names | ForEach-Object { "http://$($_):9000" }) -join ','
$admin1 = 'http://' + $names[0] + ':9001'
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
    docker logs --tail 4000 "arkos-$n" 2>&1 | Select-Object -Last 4000 | Set-Content (Join-Path $res "split-$Label-$n.log") -Encoding UTF8
    docker rm -f "arkos-$n" 2>$null | Out-Null
    docker volume rm "arkos-split-$n" 2>$null | Out-Null
  }
  docker rm -f $client2 2>$null | Out-Null
}
function SaveLogs {
  foreach ($n in $names) {
    docker logs --tail 4000 "arkos-$n" 2>&1 | Select-Object -Last 4000 | Set-Content (Join-Path $res "split-$Label-$n.log") -Encoding UTF8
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
# Token logs in on a node once and reuses the access token (polling every few seconds should not open a session each time).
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
# ObjectShards asks one node for its view of the object partitions.
function ObjectShards([int]$Node) {
  try {
    $t = Token $Node
    if (-not $t) { return $null }
    $r = (Call $Node 'GET' '/api/v1/cluster/shards' $null $t).Text | ConvertFrom-Json
    if (-not $r.data) { return $null }
    return @($r.data.shards | Where-Object { $_.kind -eq 'object' })
  } catch { return $null }
}
function Dec($b) {
  if ($b) { return [System.Text.Encoding]::UTF8.GetString([Convert]::FromBase64String($b)) }
  return ''
}
function ShardLine($x) {
  return "shard $($x.id) [$((Dec $x.start)) .. $((Dec $x.end))) state=$($x.state) here=$($x.here) leader=$($x.leader) voters=$($x.voters) replicas=$(@($x.replicas) -join ',') objects=$($x.objects) bytes=$($x.bytes)"
}
function ShowShards([string]$Title) {
  Say "--- $Title"
  foreach ($n in 1..$Nodes) {
    $s = ObjectShards $n
    if ($null -eq $s) { Say "  node ${n}: no answer"; continue }
    foreach ($x in $s) { Say "  node $n  $(ShardLine $x)" }
  }
}
# Verify reads every object of a list back and compares the content. It passes when the client exits with 0.
function Verify([string]$Title, [string]$List) {
  $o = @(docker run --rm --network $net -v arkos-bench-out:/out $ClientImage -endpoints $epsAll -admin-endpoint $admin1 `
    -admin-user admin -password $pass -bucket $bucket -verify $List -timeout 60s 2>&1 | ForEach-Object { "$_" })
  $ok = ($LASTEXITCODE -eq 0)
  $n = ''
  foreach ($l in $o) { if ($l -match '^\S+\s+(\d+)\s+\S+\s+\d+') { $n = $Matches[1]; break } }
  Say "$Title : objects=$n result=$(if ($ok) { 'all the same' } else { 'MISMATCH' })"
  $o | Select-Object -Last 8 | ForEach-Object { Say "    $_" }
  return $ok
}
function Results([string]$Title, [string[]]$Lines) {
  Say "--- $Title"
  $Lines | Where-Object { $_ -match '==|^\s*(put|get|head|multipart)\s|^\S*\s*\[?\s*\d+s\]?\s' } | Select-Object -Last 30 | ForEach-Object { Say "  $($_.Trim())" }
}

Set-Content $outFile '' -Encoding UTF8
Say "split bench: image=$Image nodes=$Nodes replicas=$Replicas bulk=${BulkSeconds}s of $Size objects at $Concurrency concurrent, then ${WatchSeconds}s of mixed load during which the split is expected"
docker network inspect $net 2>$null | Out-Null
if ($LASTEXITCODE -ne 0) { docker network create $net | Out-Null }
docker rm -f ($containers + @($client2)) 2>$null | Out-Null
docker volume rm ($names | ForEach-Object { "arkos-split-$_" }) 2>$null | Out-Null
docker volume inspect arkos-bench-out 2>$null | Out-Null
if ($LASTEXITCODE -ne 0) { docker volume create arkos-bench-out | Out-Null }

function StartNodes {
  foreach ($n in $names) {
    $i = [int]$n.Substring(1)
    docker run -d --name "arkos-$n" --network $net --network-alias $n --hostname $n `
      --env ARKOS_CONSOLE_ADDRESS=:9001 --env ARKOS_INTERNAL_ADDR=:9002 `
      --env ARKOS_PEERS=$peers --env ARKOS_CLUSTER_SECRET=bench-cluster-secret-not-for-production `
      --env ARKOS_REPLICAS=$Replicas --env ARKOS_REGION=us-east-1 `
      --env ARKOS_ADMIN_USER=admin --env "ARKOS_ADMIN_PASSWORD=$pass" `
      --env "ARKOS_NODE_ID=$n" --env "ARKOS_ADVERTISE_ADDR=$n:9002" `
      -p "127.0.0.1:$($consolePort[$i]):9001" `
      -v "arkos-split-${n}:/data" $Image | Out-Null
    if ($LASTEXITCODE -ne 0) { throw "container $n did not start" }
  }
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

StartNodes
if (-not (WaitHealthy)) { Say 'nodes did not get ready within 90s'; Teardown; exit 1 }
$settle = WaitSettled 120
Say "cluster up and settled in $($settle.Took)s: $(HealthLine $settle.Health)"
if (-not $settle.Ok) { Say 'the cluster never settled before the load; giving up'; if (-not $Keep) { Teardown }; exit 1 }
Start-Sleep -Seconds 5
ShowShards 'before the bulk upload'

# Bulk upload: every object is small enough to live in the metadata, so the partition grows past the split size.
$bulk = @(docker run --rm --network $net -v arkos-bench-out:/out $ClientImage -endpoints $epsAll -admin-endpoint $admin1 `
  -admin-user admin -password $pass -bucket $bucket -duration "${BulkSeconds}s" -report 0 -size $Size -concurrency $Concurrency `
  -workload 'put=100' -timeout 60s -keep -keep-key -json "/out/$Label-bulk.json" -save-list "/out/$Label-bulk.tsv" 2>&1 | ForEach-Object { "$_" })
$bulkOk = ($LASTEXITCODE -eq 0)
Results 'bulk upload' $bulk
$uploaded = 0
foreach ($l in $bulk) { if ($l -match '(\d+) ') { } ; if ($l -match '^== .*? (\d+) ') { $uploaded = [int]$Matches[1] } }
$bulkSummary = @($bulk | Where-Object { $_ -match '^== ' } | Select-Object -Last 1)
if ($bulkSummary.Count -gt 0 -and $bulkSummary[0] -match '(\d+) ') { $uploaded = [int]$Matches[1] }
Say "bulk upload exit=$bulkOk"

# Mixed load in the background, across the split.
docker run -d --name $client2 --network $net -v arkos-bench-out:/out $ClientImage -endpoints $epsAll -admin-endpoint $admin1 `
  -admin-user admin -password $pass -bucket $bucket -duration "${WatchSeconds}s" -report 5s -size 20KiB -concurrency $Concurrency `
  -workload 'put=30,get=60,head=10' -timeout 60s -keep -keep-key -json "/out/$Label-mixed.json" -save-list "/out/$Label-mixed.tsv" | Out-Null
if ($LASTEXITCODE -ne 0) { Say 'the mixed load did not start'; if (-not $Keep) { Teardown }; exit 1 }

# Watch the partition table until the split is seen and every node has both halves.
$t0 = Get-Date
$deadline = $t0.AddSeconds($WatchSeconds + 120)
$seenAt = $null
$doneAt = $null
while ((Get-Date) -lt $deadline) {
  $first = ObjectShards 1
  if ($null -ne $first) {
    if ($null -eq $seenAt -and @($first).Count -ge 2) {
      $seenAt = Get-Date
      Say "split seen $([int]($seenAt - $t0).TotalSeconds)s after the mixed load started: $(@($first).Count) object partitions"
    }
    if ($null -ne $seenAt) {
      $okAll = $true
      foreach ($n in 1..$Nodes) {
        $s = ObjectShards $n
        if ($null -eq $s -or @($s).Count -lt 2) { $okAll = $false; break }
        if (@($s | Where-Object { $_.state -ne 'ready' -or -not $_.here }).Count -gt 0) { $okAll = $false; break }
      }
      if ($okAll) { $doneAt = Get-Date; break }
    }
  }
  Start-Sleep -Seconds 5
}
if ($null -ne $doneAt) { Say "split finished $([int]($doneAt - $t0).TotalSeconds)s after the mixed load started: every node has both halves and they are ready" }
ShowShards 'after the split'
$edges = $null
if ($null -ne $doneAt) {
  $sorted = @(ObjectShards 1 | Sort-Object { Dec $_.start })
  $edges = $true
  for ($i = 1; $i -lt $sorted.Count; $i++) {
    if ((Dec $sorted[$i].start) -ne (Dec $sorted[$i - 1].end)) { $edges = $false }
  }
  Say "the halves touch without a gap or overlap: $edges"
}

docker wait $client2 | Out-Null
$mixed = @(docker logs $client2 2>&1 | ForEach-Object { "$_" })
docker rm $client2 2>$null | Out-Null
Results 'mixed load across the split (progress lines, then results)' $mixed
Say "mixed load exit=$($LASTEXITCODE)"

$okBulk = Verify 'check 1, after the split: every object of the bulk upload' "/out/$Label-bulk.tsv"
$okMixed = Verify 'check 2, after the split: every object of the mixed load' "/out/$Label-mixed.tsv"

# Whole-cluster restart: both halves have to come back with all their objects.
docker stop -t 20 $containers 2>$null | Out-Null
$tokens.Clear()
docker start $containers 2>$null | Out-Null
Say 'restarted the whole cluster'
if (-not (WaitHealthy)) { Say 'nodes did not get healthy after the restart'; SaveLogs; if (-not $Keep) { Teardown }; exit 1 }
$settle = WaitSettled 300
Say "after the restart: $(if ($settle.Ok) { 'settled' } else { 'NOT settled within 5 minutes' }) after $($settle.Took)s: $(HealthLine $settle.Health)"
ShowShards 'after the restart'
$okBulk2 = Verify 'check 3, after the restart: every object of the bulk upload' "/out/$Label-bulk.tsv"
$okMixed2 = Verify 'check 4, after the restart: every object of the mixed load' "/out/$Label-mixed.tsv"

SaveLogs
foreach ($n in $names) {
  $log = @(Get-Content (Join-Path $res "split-$Label-$n.log") -Encoding UTF8)
  $err = @($log | Where-Object { $_ -match 'level=(ERROR|FATAL)|panic:' }).Count
  $warn = @($log | Where-Object { $_ -match 'level=WARN' }).Count
  Say "log of $n (last 4000 lines): $err error line(s), $warn warning line(s)"
  $log | Where-Object { $_ -match 'level=(ERROR|FATAL)|panic:' } | Select-Object -First 5 | ForEach-Object { Say "    $_" }
  $log | Where-Object { $_ -match 'split' -and $_ -match 'level=INFO' } | Select-Object -First 6 | ForEach-Object { Say "    $_" }
}
Say '=== verdict'
$passed = ($null -ne $doneAt -and $edges -and $bulkOk -and $okBulk -and $okMixed -and $okBulk2 -and $okMixed2 -and $settle.Ok)
Say "checks: bulk-upload=$bulkOk split=$($null -ne $doneAt) edges=$edges bulk-after-split=$okBulk mixed-after-split=$okMixed bulk-after-restart=$okBulk2 mixed-after-restart=$okMixed2 settled=$($settle.Ok)"
Say $(if ($passed) { 'SPLIT BENCH PASSED' } else { 'SPLIT BENCH FAILED' })
if (-not $Keep) { Teardown }
else { Say 'the cluster is left running: docker rm -f ' + ($containers -join ' ') + ' removes it' }
$http.Dispose()
if (-not $passed) { exit 1 }
