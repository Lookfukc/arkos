# Print bench results as compact table rows.
# Usage: .\summ.ps1 -Glob 'linux-base-*-mixed20k-c32.txt' [-Op put,get]
# Each matching file is linux-<label>-<scenario>.txt ; rows start with put/get/head/multipart.
# NOTE: keep this file ASCII only. Windows PowerShell 5.1 reads BOM-less files as ANSI.
param(
  [Parameter(Mandatory = $true)][string]$Glob,
  [string]$Op = 'put,get,head,multipart',
  # Folder that holds the "results" directory. Empty means the folder next to this script.
  [string]$Root = ''
)
if (-not $Root) { $Root = $PSScriptRoot }
$res = Join-Path $Root 'results'
$want = $Op.Split(',')
$files = Get-ChildItem -Path $res -Filter $Glob | Sort-Object LastWriteTime
foreach ($f in $files) {
  $name = $f.Name
  if ($name.StartsWith('linux-')) { $name = $name.Substring(6) }
  if ($name.EndsWith('.txt')) { $name = $name.Substring(0, $name.Length - 4) }
  foreach ($line in (Get-Content $f.FullName -Encoding UTF8)) {
    $t = $line.Trim()
    $parts = $t -split '\s+'
    if ($parts.Length -lt 11) { continue }
    if ($want -notcontains $parts[0]) { continue }
    # op count ops/s MiB/s errors min avg p50 p90 p99 p99.9 max
    "{0,-34} {1,-9} n={2,-6} {3,6}/s {4,8} MiB/s err={5,-3} avg={6,8} p50={7,8} p90={8,8} p99={9,8} p99.9={10,8} max={11}" -f $name, $parts[0], $parts[1], $parts[2], $parts[3], $parts[4], $parts[6], $parts[7], $parts[8], $parts[9], $parts[10], $parts[11]
  }
}
