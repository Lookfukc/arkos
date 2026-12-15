# Same time window, several images or node settings, interleaved over several rounds.
# Use this to compare two builds: absolute numbers drift a lot on a virtual disk, only runs that
# alternate within the same minutes can be compared with each other.
# Usage: .\mtx.ps1 -Label ov -ImageMap 'old=arkos:bench-old|new=arkos:bench' -Variants 'old=NONE=1|new=NONE=1' [-Rounds 3] [-Scenarios mixed20k-c32] [-Duration 30]
# Each variant is "name=ENV,ENV" (extra node settings); NONE=1 means "no extra setting".
# -ImageMap is 'name=image|name=image'; a variant that is not listed there uses -Image.
# -Nodes / -Replicas are passed through to linuxbench (1 node, replicas 1: the cluster code without any replication).
# Who goes first rotates every round, so "the run right after the previous teardown" does not always fall on the same side.
# Results are the usual linuxbench files, labeled <label>-<variant>-<round>.
# NOTE: keep this file ASCII only. Windows PowerShell 5.1 reads BOM-less files as ANSI.
param(
  [Parameter(Mandatory = $true)][string]$Label,
  [Parameter(Mandatory = $true)][string]$Variants,
  [int]$Rounds = 3,
  [string]$Scenarios = 'mixed-c32',
  [int]$Duration = 30,
  [string]$Image = '',
  [string]$ImageMap = '',
  [int]$Nodes = 3,
  [string]$Replicas = '2'
)
$Root = $PSScriptRoot
if ($Label -notmatch '^[a-z0-9]+$') { throw 'the label may only contain lower-case letters and digits' }$names = @()
$envs = @{}
foreach ($v in ($Variants -split '\|' | Where-Object { $_ })) {
  $i = $v.IndexOf('=')
  if ($i -lt 1) { throw "bad variant: $v" }
  $n = $v.Substring(0, $i)
  if ($n -notmatch '^[a-z0-9]+$') { throw "bad variant name ${n}" }
  $names += $n
  $envs[$n] = $v.Substring($i + 1)
}
$imgs = @{}
foreach ($v in ($ImageMap -split '\|' | Where-Object { $_ })) {
  $i = $v.IndexOf('=')
  if ($i -lt 1) { throw "bad image map entry $v" }
  $imgs[$v.Substring(0, $i)] = $v.Substring($i + 1)
}
foreach ($n in $names) {
  if ($Image -eq '' -and -not $imgs.ContainsKey($n)) { throw "no image for variant ${n}, set -Image or -ImageMap" }
}

function Run($name, $env, $img) {
  $a = @('-NoProfile', '-ExecutionPolicy', 'Bypass', '-File', (Join-Path $Root 'linuxbench.ps1'), '-Image', $img, '-Label', $name, '-Duration', "$Duration", '-Scenarios', $Scenarios, '-Env', $env, '-Nodes', "$Nodes", '-Replicas', $Replicas)
  $o = powershell @a 2>&1
  $bad = $o | Where-Object { $_ -match 'throw|not ready|no such image|cannot connect' }
  if ($bad) { $bad | Select-Object -First 5 | ForEach-Object { "[$name] $_" } }
}

for ($i = 1; $i -le $Rounds; $i++) {
  $k = $names.Count
  for ($j = 0; $j -lt $k; $j++) {
    $n = $names[($j + $i - 1) % $k]
    $img = $Image
    if ($imgs.ContainsKey($n)) { $img = $imgs[$n] }
    Run "$Label-$n-$i" $envs[$n] $img
  }
}
$res = Join-Path $Root 'results'
foreach ($s in ($Scenarios -split ',' | Where-Object { $_ })) {
  for ($i = 1; $i -le $Rounds; $i++) {
    foreach ($n in $names) {
      $f = Join-Path $res "linux-$Label-$n-$i-$s.txt"
      if (Test-Path $f) {
        Get-Content $f -Encoding UTF8 | Where-Object { $_ -match '^\s*(put|get|head|multipart)\s' } | ForEach-Object { "[$Label-$n-$i $s] $($_.Trim())" }
      } else { "[$Label-$n-$i $s] no result file" }
    }
  }
}
"MTX DONE $Label"
