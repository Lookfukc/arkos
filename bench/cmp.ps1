# Per-round comparison for one label set made by mtx.ps1 (files are linux-<label>-<variant>-<round>-<scenario>.txt).
# Usage: .\cmp.ps1 -Label fx -Scen mixed-c32 [-Ops put,get,head]
# Print one line per round, variant and operation: throughput, p50, p99, the slowest request, errors.
# Compare lines of the same round only: the machine drifts between rounds (see docs/bench-cluster.md).
# NOTE: keep this file ASCII only. Windows PowerShell 5.1 reads BOM-less files as ANSI.
param(
  [Parameter(Mandatory = $true)][string]$Label,
  [Parameter(Mandatory = $true)][string]$Scen,
  [string]$Ops = 'put,get,head',
  # Folder that holds the "results" directory. Empty means the folder next to this script.
  [string]$Root = ''
)
if (-not $Root) { $Root = $PSScriptRoot }
$res = Join-Path $Root 'results'
$want = $Ops.Split(',')
$pre = 'linux-' + $Label + '-'
$rows = @()
foreach ($f in (Get-ChildItem -Path $res -Filter ($pre + '*-' + $Scen + '.txt') | Sort-Object Name)) {
  $n = $f.Name
  if ($n.StartsWith($pre)) { $n = $n.Substring($pre.Length) }
  if ($n.EndsWith('-' + $Scen + '.txt')) { $n = $n.Substring(0, $n.Length - $Scen.Length - 5) }
  $i = $n.LastIndexOf('-')
  if ($i -lt 1) { continue }
  $variant = $n.Substring(0, $i)
  $round = $n.Substring($i + 1)
  foreach ($line in (Get-Content $f.FullName -Encoding UTF8)) {
    $p = $line.Trim() -split '\s+'
    # op count ops/s MiB/s errors min avg p50 p90 p99 p99.9 max
    if ($p.Length -lt 12) { continue }
    if ($want -notcontains $p[0]) { continue }
    if ([int]$p[1] -eq 0) { continue }
    $rows += [pscustomobject]@{ Round = [int]$round; Variant = $variant; Op = $p[0]; Rate = $p[2]; P50 = $p[7]; P99 = $p[9]; Max = $p[11]; Err = $p[4] }
  }
}
foreach ($r in ($rows | Sort-Object Round, Variant, Op)) {
  '{0,-6} r{1} {2,-5} {3,6}/s p50={4,8} p99={5,8} max={6,8} err={7}' -f $r.Variant, $r.Round, $r.Op, $r.Rate, $r.P50, $r.P99, $r.Max, $r.Err
}
