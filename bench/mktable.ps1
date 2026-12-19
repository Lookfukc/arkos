# Turn bench result files into a Markdown table (pure ASCII source; the header words are passed in).
# Usage: mktable.ps1 -Label final -A old -B new -NameA 'old' -NameB 'new'
# Rate is ops/s, except put64m scenarios where it is MiB/s. Latencies are milliseconds.
param(
    [Parameter(Mandatory = $true)][string]$Label,
    [Parameter(Mandatory = $true)][string]$A,
    [Parameter(Mandatory = $true)][string]$B,
    [string]$NameA = $A,
    [string]$NameB = $B,
    [switch]$Detail,
    # Only use these round numbers (comma separated), e.g. '1,2'. Empty = all rounds.
    [string]$Rounds = ''
)
function Median($values) {
    $s = @($values | Sort-Object)
    $n = $s.Count
    if ($n -eq 0) { return 0 }
    if ($n % 2 -eq 1) { return $s[[int][math]::Floor($n / 2)] }
    return ($s[$n / 2 - 1] + $s[$n / 2]) / 2
}
function Load($variant) {
    $map = @{}
    $files = Get-ChildItem (Join-Path $PSScriptRoot 'results') -Filter "linux-$Label-$variant-*.txt" | Sort-Object Name
    foreach ($f in $files) {
        if ($f.Name -notmatch '^linux-(.+)-([^-]+)-(\d+)-(.+)\.txt$') { continue }
        if ($Rounds -ne '' -and ($Rounds -split ',') -notcontains $Matches[3]) { continue }
        $scenario = $Matches[4]
        foreach ($line in (Get-Content $f.FullName)) {
            $p = $line.Trim() -split '\s+'
            if ($p.Length -lt 11 -or @('put', 'get', 'head') -notcontains $p[0] -or [int]$p[1] -le 0) { continue }
            $key = $scenario + '|' + $p[0]
            if (-not $map.ContainsKey($key)) { $map[$key] = @() }
            $rate = if ($scenario -like 'put64m*') { [double]$p[3] } else { [double]$p[2] }
            $map[$key] += [pscustomobject]@{ Rate = $rate; Err = [int]$p[4]; Count = [int]$p[1]; P50 = [double]$p[7]; P99 = [double]$p[9] }
        }
    }
    return $map
}
$order = @('put20k-c1', 'put20k-c32', 'put20k-c128', 'put1m-c32', 'put64m-c4', 'get20k-c32', 'get1m-c32', 'mixed-c32', 'light60-c32')
$ra = Load $A
$rb = Load $B
$keys = @($ra.Keys) + @($rb.Keys) | Sort-Object -Unique
$sorted = $keys | Sort-Object { $parts = $_ -split '\|'; $i = [array]::IndexOf($order, $parts[0]); if ($i -lt 0) { 99 } else { $i } }, { $_ }
foreach ($k in $sorted) {
    $sa = $ra[$k]; $sb = $rb[$k]
    if (-not $sa -or -not $sb) { continue }
    $parts = $k -split '\|'
    $unit = if ($parts[0] -like 'put64m*') { 'MiB/s' } else { 'ops/s' }
    $rateA = Median ($sa | ForEach-Object { $_.Rate }); $rateB = Median ($sb | ForEach-Object { $_.Rate })
    $p50A = Median ($sa | ForEach-Object { $_.P50 }); $p50B = Median ($sb | ForEach-Object { $_.P50 })
    $p99A = ($sa | ForEach-Object { $_.P99 } | Measure-Object -Maximum).Maximum
    $p99B = ($sb | ForEach-Object { $_.P99 } | Measure-Object -Maximum).Maximum
    $errA = ($sa | ForEach-Object { $_.Err } | Measure-Object -Sum).Sum
    $errB = ($sb | ForEach-Object { $_.Err } | Measure-Object -Sum).Sum
    $ratio = if ($rateA -gt 0) { '{0:N2}' -f ($rateB / $rateA) } else { '-' }
    $fmt = if ($parts[0] -like 'get20k*') { '{0:N0}' } else { '{0:N1}' }
    '| {0} | {1} | {2} | {3} | {4} | {5:N1} | {6:N1} | {7:N0} | {8:N0} | {9} / {10} |' -f $parts[0], $parts[1], ($fmt -f $rateA), ($fmt -f $rateB), $ratio, $p50A, $p50B, $p99A, $p99B, $errA, $errB
    if ($Detail) { '   ({0}, rounds {1} vs {2}, each: A={3} | B={4})' -f $unit, $sa.Count, $sb.Count, (($sa | ForEach-Object { '{0:N0}' -f $_.Rate }) -join ','), (($sb | ForEach-Object { '{0:N0}' -f $_.Rate }) -join ',') }
}
