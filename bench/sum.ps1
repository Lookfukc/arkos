# Summarize bench result files (pure ASCII).
# Usage: sum.ps1 -Pattern 'v2m' [-Op put]
param(
    [string]$Pattern = 'v2',
    [string[]]$Op = @('put', 'get', 'head')
)
$files = Get-ChildItem (Join-Path $PSScriptRoot 'results') -Filter "linux-$Pattern-*.txt" | Sort-Object Name
$rows = @()
foreach ($f in $files) {
    if ($f.Name -notmatch '^linux-(.+)-([^-]+)-(\d+)-(.+)\.txt$') { continue }
    $label = $Matches[1]; $variant = $Matches[2]; $round = [int]$Matches[3]; $scenario = $Matches[4]
    foreach ($line in (Get-Content $f.FullName)) {
        $p = $line.Trim() -split '\s+'
        if ($p.Length -lt 11 -or ($Op -notcontains $p[0])) { continue }
        # put64m is compared in MiB/s (column 3), everything else in ops/s (column 2).
        $rate = if ($scenario -like 'put64m*') { [double]$p[3] } else { [double]$p[2] }
        $rows += [pscustomobject]@{ Scenario = $scenario; Op = $p[0]; Variant = $variant; Round = $round; Rate = $rate; P50 = [double]$p[7]; P99 = [double]$p[9] }
    }
}
$rows = $rows | Where-Object { $_.Rate -gt 0 }
$groups = $rows | Group-Object { $_.Scenario + '|' + $_.Op + '|' + $_.Variant } | Sort-Object Name
foreach ($g in $groups) {
    $s = ($g.Group | Sort-Object Round)
    $rates = ($s | ForEach-Object { $_.Rate })
    $sorted = $rates | Sort-Object
    $n = $sorted.Count
    $med = if ($n % 2 -eq 1) { $sorted[[int][math]::Floor($n / 2)] } else { ($sorted[$n / 2 - 1] + $sorted[$n / 2]) / 2 }
    $each = ($s | ForEach-Object { '{0,6:N0}' -f $_.Rate }) -join ' '
    $p50 = ($s | ForEach-Object { '{0,5:N0}' -f $_.P50 }) -join ' '
    $p99 = ($s | ForEach-Object { '{0,6:N0}' -f $_.P99 }) -join ' '
    '{0,-11} {1,-4} {2,-5} n={3} med={4,7:N0} | {5} | p50 {6} | p99 {7}' -f $s[0].Scenario, $s[0].Op, $s[0].Variant, $n, $med, $each, $p50, $p99
}
