# Watch object partitions split. More than the split size (1 GiB) of small objects is written into several buckets
# at once (a partition is only ever cut between two buckets), a mixed load keeps running meanwhile, and the script
# checks that (1) the partition is split, (2) every node has every piece, (3) the pieces touch without a gap or overlap,
# (4) every object written before, during and after the split reads back the same, also after a whole-cluster restart.
# Usage: .\split-bench.ps1 -Image arkos:smoke -Label split [-Buckets 8] [-BulkSeconds 45] [-WatchSeconds 300] [-Keep] [-Peek]
# Results go to .\results\ under this directory: split-<Label>.txt (the report) and split-<Label>-<node>.log (log tails).
# -Peek also opens the profiling endpoint of every node on the host (29401, 29411, ...) and has a background job take a
# goroutine dump from each node every two seconds while the load runs (split-<Label>-peek-<node>.txt), and the block and
# mutex profiles when the load is over (split-<Label>-block-<node>.txt, split-<Label>-mutex-<node>.txt). It is for finding
# out where requests were stuck; the sampling itself costs some CPU, so do not compare throughput with and without it.
# NOTE: keep this file ASCII only. Windows PowerShell 5.1 reads BOM-less files as ANSI.
param(
  [Parameter(Mandatory = $true)][string]$Image,
  [string]$Label = 'split',
  # How many buckets the bulk upload writes into at the same time. Bucket ids are random, so the buckets are scattered
  # over the whole key range and the split lands between two of them.
  [int]$Buckets = 8,
  # How long the bulk upload runs. 60 KiB objects are kept inside the metadata, so the partition grows by about 60 KiB per object.
  [int]$BulkSeconds = 45,
  [string]$Size = '60KiB',
  # How long the mixed load keeps running after the bulk upload (the split is checked meanwhile).
  [int]$WatchSeconds = 300,
  # Concurrent requests of the mixed load. Each bulk client gets a share of it.
  [int]$Concurrency = 32,
  [int]$Nodes = 3,
  [string]$Replicas = '2',
  [string]$ClientImage = 'arkos-bench:linux',
  [switch]$Keep,
  [switch]$Peek,
  # StallProbe: after the whole-cluster restart, ask every node a question that needs the metadata engine several
  # times a second and write down when it first answers and how long it kept silent after that.
  [switch]$StallProbe,
  # MemTableMB is the metadata engine's memtable size on the nodes. 16 because this machine's disk is slow (see
  # ARKOS_ENGINE_MEMTABLE_MB); 0 is the program's own default.
  [int]$MemTableMB = 16,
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
# Profiling endpoints on the host (29401, 29411, ...), only opened with -Peek.
$pprofPort = @{}
for ($i = 1; $i -le $Nodes; $i++) { $pprofPort[$i] = 29401 + 10 * ($i - 1) }
$peekStop = Join-Path $res "split-$Label-peek.stop"
$peekJob = $null
$client2 = 'arkos-split-client'
$perClient = [Math]::Max(4, [int][Math]::Ceiling($Concurrency / $Buckets))
$bulkClients = @(1..$Buckets | ForEach-Object { "$client2-b$_" })
$bucketOf = @{}
foreach ($i in 1..$Buckets) { $bucketOf[$i] = "sp-$Label-b$i" }
$mixBucket = "sp-$Label-mix"
$epsAll = ($names | ForEach-Object { "http://$($_):9000" }) -join ','
$admin1 = 'http://' + $names[0] + ':9001'
$tokens = @{}

function Say([string]$s) {
  $line = "[$(Get-Date -Format HH:mm:ss)] $s"
  Write-Host $line
  Add-Content $outFile $line -Encoding UTF8
}
function Teardown {
  StopPeek
  # Stop every node first, all at once. Removing them one by one makes the survivors watch their peers vanish
  # and start elections, which has nothing to do with this test.
  docker stop -t 20 $containers 2>$null | Out-Null
  foreach ($n in $names) {
    docker logs --tail 4000 "arkos-$n" 2>&1 | Select-Object -Last 4000 | Set-Content (Join-Path $res "split-$Label-$n.log") -Encoding UTF8
    docker rm -f "arkos-$n" 2>$null | Out-Null
    docker volume rm "arkos-split-$n" 2>$null | Out-Null
  }
  docker rm -f (@($client2) + $bulkClients) 2>$null | Out-Null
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
# StartPeek and StopPeek need the HTTP client below, so they are defined after it.
# EnableProfiles asks each node once for its block and mutex profiles, which switches their collection on. A process
# only collects from then on, so it has to be asked again after a restart; StopPeek reads the profiles back.
function EnableProfiles {
  foreach ($i in 1..$Nodes) { foreach ($kind in 'block', 'mutex') { try { $null = $http.GetStringAsync("http://127.0.0.1:$($pprofPort[$i])/debug/pprof/${kind}?debug=1").GetAwaiter().GetResult() } catch { } } }
}
function StartPeek([string]$Phase = 'peek') {
  if (-not $Peek) { return }
  Remove-Item $peekStop -ErrorAction SilentlyContinue
  EnableProfiles
  $script:peekJob = Start-Job -ArgumentList $pprofPort, $res, $Label, $peekStop, $Nodes, $Phase -ScriptBlock {
    param($ports, $res, $label, $stop, $nodes, $phase)
    # A job is another PowerShell process: the assembly has to be loaded here again.
    Add-Type -AssemblyName System.Net.Http
    $handler = New-Object System.Net.Http.HttpClientHandler
    $handler.UseProxy = $false
    $http = New-Object System.Net.Http.HttpClient($handler)
    $http.Timeout = [TimeSpan]::FromSeconds(20)
    $enc = New-Object System.Text.UTF8Encoding($false)
    foreach ($i in 1..$nodes) { [System.IO.File]::WriteAllText((Join-Path $res "split-$label-$phase-s$i.txt"), '', $enc) }
    while (-not (Test-Path $stop)) {
      foreach ($i in 1..$nodes) {
        try {
          $t = $http.GetStringAsync("http://127.0.0.1:$($ports[$i])/debug/pprof/goroutine?debug=2").GetAwaiter().GetResult()
          # Only the goroutines of this program and of the storage engine; the rest is the HTTP server's own plumbing.
          $keep = @($t -split "`n`n" | Where-Object { $_ -match 'arkos/internal/|pebble\.' })
          $line = "##### $(Get-Date -Format HH:mm:ss.fff) node s$i goroutines=$($keep.Count)`n" + ($keep -join "`n`n")
          [System.IO.File]::AppendAllText((Join-Path $res "split-$label-$phase-s$i.txt"), "$line`n", $enc)
        } catch { }
      }
      Start-Sleep -Milliseconds 1500
    }
    $http.Dispose()
  }
  Say "peeking at every node's goroutines every two seconds (results\split-$Label-$Phase-<node>.txt)"
}
function StopPeek([string]$Phase = 'peek') {
  if (-not $Peek) { return }
  if (Test-Path $peekStop) { return }
  Set-Content $peekStop 'stop' | Out-Null
  if ($script:peekJob) { Wait-Job $script:peekJob -Timeout 60 | Out-Null; Remove-Job $script:peekJob -Force -ErrorAction SilentlyContinue }
  foreach ($i in 1..$Nodes) {
    foreach ($kind in 'block', 'mutex') {
      try {
        $t = $http.GetStringAsync("http://127.0.0.1:$($pprofPort[$i])/debug/pprof/${kind}?debug=1").GetAwaiter().GetResult()
        Set-Content (Join-Path $res "split-$Label-$Phase-$kind-s$i.txt") $t -Encoding UTF8
      } catch { Say "could not read the $kind profile of node s${i}: $_" }
    }
  }
  Say "saved the block and mutex profiles of every node"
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
# Hex prints the end of a key range as two hex digits per byte. The keys of object partitions are binary, so printing
# them as text gives garbage.
function Hex($b) {
  if ($b) { return (([Convert]::FromBase64String($b) | ForEach-Object { $_.ToString('x2') }) -join '') }
  return ''
}
function ShardLine($x) {
  return "shard $($x.id) [$((Hex $x.start)) .. $((Hex $x.end))) state=$($x.state) here=$($x.here) leader=$($x.leader) voters=$($x.voters) replicas=$(@($x.replicas) -join ',') objects=$($x.objects) bytes=$($x.bytes)"
}
function ShowShards([string]$Title) {
  Say "--- $Title"
  foreach ($n in 1..$Nodes) {
    $s = ObjectShards $n
    if ($null -eq $s) { Say "  node ${n}: no answer"; continue }
    foreach ($x in $s) { Say "  node $n  $(ShardLine $x)" }
  }
}
# Verify reads every object of one list back and compares the content. It passes when the client exits with 0.
function Verify([string]$Title, [string]$Bucket, [string]$List) {
  $o = @(docker run --rm --network $net -v arkos-bench-out:/out $ClientImage -endpoints $epsAll -admin-endpoint $admin1 `
    -admin-user admin -password $pass -bucket $Bucket -verify $List -timeout 60s 2>&1 | ForEach-Object { "$_" })
  $ok = ($LASTEXITCODE -eq 0)
  $n = ''
  foreach ($l in $o) { if ($l -match '^\S+\s+(\d+)\s+\S+\s+\d+') { $n = $Matches[1]; break } }
  Say "$Title : objects=$n result=$(if ($ok) { 'all the same' } else { 'MISMATCH' })"
  $o | Select-Object -Last 8 | ForEach-Object { Say "    $_" }
  return $ok
}
# VerifyBulk checks the list of every bulk bucket.
function VerifyBulk([string]$Title) {
  $ok = $true
  foreach ($i in 1..$Buckets) {
    if (-not (Verify "$Title (bucket $i of $Buckets)" $bucketOf[$i] "/out/$Label-b$i.tsv")) { $ok = $false }
  }
  return $ok
}
function Results([string]$Title, [string[]]$Lines) {
  Say "--- $Title"
  $Lines | Where-Object { $_ -match '==|^\s*(put|get|head|multipart)\s|^\S*\s*\[?\s*\d+s\]?\s' } | Select-Object -Last 30 | ForEach-Object { Say "  $($_.Trim())" }
}
# ExitCode waits for a container to end and returns its exit code.
function ExitCode([string]$Container) {
  return "$(docker wait $Container 2>$null)".Trim()
}

Set-Content $outFile '' -Encoding UTF8
Say "split bench: image=$Image nodes=$Nodes replicas=$Replicas bulk=${BulkSeconds}s of $Size objects into $Buckets buckets ($perClient concurrent each), then ${WatchSeconds}s of mixed load during which the split is expected"
docker network inspect $net 2>$null | Out-Null
if ($LASTEXITCODE -ne 0) { docker network create $net | Out-Null }
docker rm -f ($containers + @($client2) + $bulkClients) 2>$null | Out-Null
docker volume rm ($names | ForEach-Object { "arkos-split-$_" }) 2>$null | Out-Null
docker volume inspect arkos-bench-out 2>$null | Out-Null
if ($LASTEXITCODE -ne 0) { docker volume create arkos-bench-out | Out-Null }

function StartNodes {
  foreach ($n in $names) {
    $i = [int]$n.Substring(1)
    $extra = @()
    if ($Peek) { $extra = @('--env', 'ARKOS_PPROF_ADDR=:6060', '-p', "127.0.0.1:$($pprofPort[$i]):6060") }
    docker run -d --name "arkos-$n" --network $net --network-alias $n --hostname $n `
      --env ARKOS_CONSOLE_ADDRESS=:9001 --env ARKOS_INTERNAL_ADDR=:9002 `
      --env ARKOS_PEERS=$peers --env ARKOS_CLUSTER_SECRET=bench-cluster-secret-not-for-production `
      --env ARKOS_REPLICAS=$Replicas --env ARKOS_REGION=us-east-1 `
      --env "ARKOS_ADMIN_USER=admin" --env "ARKOS_ADMIN_PASSWORD=$pass" --env 'ARKOS_SECRET_KEY=bench-console-secret-not-for-production' `
      --env "ARKOS_ENGINE_MEMTABLE_MB=$MemTableMB" `
      --env "ARKOS_NODE_ID=$n" --env "ARKOS_ADVERTISE_ADDR=$n:9002" `
      -p "127.0.0.1:$($consolePort[$i]):9001" @extra `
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
# StallProbe asks every node the partition list several times a second for a while. A node can be listening already
# and still not answer for some seconds (it is busy opening its partitions); this writes down when each node first
# answered and how long it kept silent after that. Every single answer goes to results\split-<label>-stall.tsv.
function StallProbe([int]$Seconds, [string]$Token) {
  if (-not $StallProbe) { return }
  if (-not $Token) { Say 'stall probe: no console token, nothing watched'; return }
  $fast = New-Object System.Net.Http.HttpClient($handler)
  $fast.Timeout = [TimeSpan]::FromSeconds(3)
  $rows = New-Object System.Collections.ArrayList
  $t0 = Get-Date
  $deadline = $t0.AddSeconds($Seconds)
  while ((Get-Date) -lt $deadline) {
    foreach ($i in 1..$Nodes) {
      $req = New-Object System.Net.Http.HttpRequestMessage([System.Net.Http.HttpMethod]::new('GET'), "http://127.0.0.1:$($consolePort[$i])/api/v1/cluster/shards")
      $req.Headers.Authorization = [System.Net.Http.Headers.AuthenticationHeaderValue]::new('Bearer', $Token)
      $sw = [System.Diagnostics.Stopwatch]::StartNew()
      $state = 'error'
      try {
        $resp = $fast.SendAsync($req).GetAwaiter().GetResult()
        $state = "http$([int]$resp.StatusCode)"
        $null = $resp.Content.ReadAsStringAsync().GetAwaiter().GetResult()
      } catch { $state = 'no-answer-in-3s' }
      $null = $rows.Add([pscustomobject]@{ At = [int]((Get-Date) - $t0).TotalMilliseconds; Node = $i; State = $state; Ms = $sw.ElapsedMilliseconds })
    }
    Start-Sleep -Milliseconds 400
  }
  # Not disposing $fast: it shares $handler with the other clients, and disposing a client disposes its handler.
  $rows | ForEach-Object { "$($_.At)`t$($_.Node)`t$($_.State)`t$($_.Ms)" } | Set-Content (Join-Path $res "split-$Label-stall.tsv") -Encoding UTF8
  foreach ($i in 1..$Nodes) {
    $mine = @($rows | Where-Object { $_.Node -eq $i })
    $good = @($mine | Where-Object { $_.State -eq 'http200' })
    if ($good.Count -eq 0) { Say "stall probe: node s$i never answered the partition question in ${Seconds}s"; continue }
    # The longest run of failures after the first good answer.
    $gap = 0; $longest = 0; $seen = $false
    foreach ($r in $mine) {
      if ($r.State -eq 'http200') {
        if ($seen -and $gap -gt $longest) { $longest = $gap }
        $gap = 0; $seen = $true
      } elseif ($seen) { $gap += [int]($r.Ms + 400) }
    }
    if ($gap -gt $longest) { $longest = $gap }
    $slow = @($good | Where-Object { $_.Ms -ge 2000 }).Count
    $bad = $mine.Count - $good.Count
    Say "stall probe: node s$i first answered $([int]($good[0].At / 1000))s after it was listening; answers slower than 2s: $slow; unanswered: $bad; longest silence after the first answer: $([int]($longest / 1000))s"
  }
  Say 'stall probe: every single answer is in results\split-<label>-stall.tsv (milliseconds since the probe started, node, state, how long it took)'
}

if (-not (WaitHealthy)) { Say 'nodes did not get ready within 90s'; Teardown; exit 1 }
$settle = WaitSettled 120
Say "cluster up and settled in $($settle.Took)s: $(HealthLine $settle.Health)"
if (-not $settle.Ok) { Say 'the cluster never settled before the load; giving up'; if (-not $Keep) { Teardown }; exit 1 }
Start-Sleep -Seconds 5
ShowShards 'before the bulk upload'
StartPeek

# Bulk upload: every object is small enough to live in the metadata, so the partition grows past the split size.
# Several buckets at once: a partition is only cut between two buckets, so one bucket alone would never be split.
$started = 0
foreach ($i in 1..$Buckets) {
  docker run -d --name $bulkClients[$i - 1] --network $net -v arkos-bench-out:/out $ClientImage -endpoints $epsAll -admin-endpoint $admin1 `
    -admin-user admin -password $pass -bucket $bucketOf[$i] -duration "${BulkSeconds}s" -report 0 -size $Size -concurrency $perClient `
    -workload 'put=100' -timeout 60s -keep -keep-key -json "/out/$Label-b$i.json" -save-list "/out/$Label-b$i.tsv" | Out-Null
  if ($LASTEXITCODE -eq 0) { $started++ }
}
if ($started -eq 0) { Say 'no bulk upload started'; if (-not $Keep) { Teardown }; exit 1 }
$bulkOk = ($started -eq $Buckets)
$uploaded = 0
foreach ($i in 1..$Buckets) {
  $c = $bulkClients[$i - 1]
  $code = ExitCode $c
  if ($code -ne '0') { $bulkOk = $false; Say "bulk upload into $($bucketOf[$i]) ended with exit code $code" }
  $log = @(docker logs $c 2>&1 | ForEach-Object { "$_" })
  docker rm $c 2>$null | Out-Null
  Results "bulk upload into $($bucketOf[$i])" $log
  $summary = @($log | Where-Object { $_ -match '^== ' } | Select-Object -Last 1)
  if ($summary.Count -gt 0 -and $summary[0] -match '(\d+) ') { $uploaded += [int]$Matches[1] }
}
Say "bulk upload exit=$bulkOk objects=$uploaded"

# Mixed load in the background, across the split.
docker run -d --name $client2 --network $net -v arkos-bench-out:/out $ClientImage -endpoints $epsAll -admin-endpoint $admin1 `
  -admin-user admin -password $pass -bucket $mixBucket -duration "${WatchSeconds}s" -report 5s -size 20KiB -concurrency $Concurrency `
  -workload 'put=30,get=60,head=10' -timeout 60s -keep -keep-key -json "/out/$Label-mixed.json" -save-list "/out/$Label-mixed.tsv" | Out-Null
if ($LASTEXITCODE -ne 0) { Say 'the mixed load did not start'; if (-not $Keep) { Teardown }; exit 1 }

# Watch the partition table until the split is seen and every node has every piece.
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
if ($null -ne $doneAt) { Say "split finished $([int]($doneAt - $t0).TotalSeconds)s after the mixed load started: every node has every piece and they are ready" }
ShowShards 'after the split'
$edges = $null
$pieces = 0
if ($null -ne $doneAt) {
  $sorted = @(ObjectShards 1 | Sort-Object { Dec $_.start })
  $pieces = $sorted.Count
  $edges = $true
  for ($i = 1; $i -lt $sorted.Count; $i++) {
    if ($sorted[$i].start -ne $sorted[$i - 1].end) { $edges = $false }
  }
  Say "the $pieces pieces touch without a gap or overlap: $edges"
}

$mixedCode = ExitCode $client2
$mixed = @(docker logs $client2 2>&1 | ForEach-Object { "$_" })
docker rm $client2 2>$null | Out-Null
Results 'mixed load across the split (progress lines, then results)' $mixed
$mixedOk = ($mixedCode -eq '0')
Say "mixed load exit=$mixedOk"

$okBulk = VerifyBulk 'check 1, after the split: every object of the bulk upload'
$okMixed = Verify 'check 2, after the split: every object of the mixed load' $mixBucket "/out/$Label-mixed.tsv"

# The load is over: stop the goroutine sampling and take the block and mutex profiles while the nodes are still up.
StopPeek

# Whole-cluster restart: every piece has to come back with all its objects.
# The console token outlives the restart (the signing key is in the cluster), so the stall probe can use it at once.
$keptToken = Token 1
docker stop -t 20 $containers 2>$null | Out-Null
$tokens.Clear()
docker start $containers 2>$null | Out-Null
Say "restarted the whole cluster at $(Get-Date -Format HH:mm:ss.fff)"
if (-not (WaitHealthy)) { Say 'nodes did not get healthy after the restart'; SaveLogs; if (-not $Keep) { Teardown }; exit 1 }
if ($Peek) { StartPeek 'restart' }
StallProbe 60 $keptToken
if ($Peek) { StopPeek }
$settle = WaitSettled 300
Say "after the restart: $(if ($settle.Ok) { 'settled' } else { 'NOT settled within 5 minutes' }) after $($settle.Took)s: $(HealthLine $settle.Health)"
ShowShards 'after the restart'
$okBulk2 = VerifyBulk 'check 3, after the restart: every object of the bulk upload'
$okMixed2 = Verify 'check 4, after the restart: every object of the mixed load' $mixBucket "/out/$Label-mixed.tsv"

foreach ($n in $names) {
  $full = @(docker logs "arkos-$n" 2>&1 | ForEach-Object { "$_" })
  $full | Select-Object -Last 4000 | Set-Content (Join-Path $res "split-$Label-$n.log") -Encoding UTF8
  $err = @($full | Where-Object { $_ -match 'level=(ERROR|FATAL)|panic:' }).Count
  $warn = @($full | Where-Object { $_ -match 'level=WARN' }).Count
  Say "log of $n ($($full.Count) lines): $err error line(s), $warn warning line(s)"
  $full | Where-Object { $_ -match 'level=(ERROR|FATAL)|panic:' } | Select-Object -First 5 | ForEach-Object { Say "    $_" }
  $full | Where-Object { $_ -match 'level=INFO' -and $_ -match ' shard=\d+ ' } | Select-Object -First 12 | ForEach-Object { Say "    $_" }
}
Say '=== verdict'
$passed = ($null -ne $doneAt -and $edges -and $bulkOk -and $mixedOk -and $okBulk -and $okMixed -and $okBulk2 -and $okMixed2 -and $settle.Ok)
Say "checks: bulk-upload=$bulkOk split=$($null -ne $doneAt) pieces=$pieces edges=$edges mixed-load=$mixedOk bulk-after-split=$okBulk mixed-after-split=$okMixed bulk-after-restart=$okBulk2 mixed-after-restart=$okMixed2 settled=$($settle.Ok)"
Say $(if ($passed) { 'SPLIT BENCH PASSED' } else { 'SPLIT BENCH FAILED' })
if (-not $Keep) { Teardown }
else { Say 'the cluster is left running: docker rm -f ' + ($containers -join ' ') + ' removes it' }
$http.Dispose()
if (-not $passed) { exit 1 }
