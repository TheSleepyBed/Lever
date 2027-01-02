# Lever release packaging (PowerShell, pure ASCII by project rule).
#
# Usage:
#   powershell -ExecutionPolicy Bypass -File scripts\package.ps1 -Version v0.27
#   powershell -ExecutionPolicy Bypass -File scripts\package.ps1 -Version v0.27 -OutDir C:\tmp\out -Platform linux
#
# Produces lever-windows-<version>.zip and/or lever-linux-<version>.zip,
# each with a single top-level Lever/ folder containing the full source
# tree plus ONLY that platform's binary.
#
# Hard exclusions (never ship): data/ (setup-code, state.db, logs),
# frontend-src/node_modules/, screenshots*/, .git/, .gocache/, .gopath/,
# workspace/, config.toml, .env files, *.log, *.zip, the other
# platform's binary, docs/fixes/ and docs/reviews/ (process records),
# tests/ and test files (*_test.go, *.test.*). The script asserts none of these slipped in and
# aborts (deleting the partial zip) if any did, then lists the finished
# zip and re-checks the entry list the same way.
param(
    [Parameter(Mandatory = $true)][string]$Version,
    [string]$OutDir = "",
    [ValidateSet("all", "windows", "linux")][string]$Platform = "all",
    # HANDOVER.md holds personal infrastructure notes: local only,
    # never in GitHub release packages.
    [switch]$ExcludeHandover
)
$ErrorActionPreference = "Stop"

if ($Version -notmatch '^v[0-9]+\.[0-9]+(\.[0-9]+)?$') {
    throw "Version must look like v0.27 (got: $Version)"
}
$Root = Split-Path -Parent $PSScriptRoot
if (-not $OutDir) { $OutDir = Join-Path $Root "dist" }
New-Item -ItemType Directory -Force -Path $OutDir | Out-Null
$OutDir = (Resolve-Path $OutDir).Path

$targets = @()
if ($Platform -eq "all" -or $Platform -eq "windows") {
    $targets += @{ Name = "windows"; Bin = "lever-windows.exe"; Other = "lever-linux" }
}
if ($Platform -eq "all" -or $Platform -eq "linux") {
    $targets += @{ Name = "linux"; Bin = "lever-linux"; Other = "lever-windows.exe" }
}
# Anti-stale-binary guard: rebuild from current source when Go is
# available; otherwise refuse a binary older than the newest source.
$go = Get-Command go -ErrorAction SilentlyContinue
if ($env:LEVER_SKIP_BUILD -ne "1" -and $go) {
    foreach ($t in $targets) {
        Write-Host "Rebuilding $($t.Bin) from current source..."
        Push-Location $Root
        try {
            $env:GOOS = $t.Name; $env:GOARCH = "amd64"; $env:CGO_ENABLED = "0"
            & $go.Source build -trimpath -ldflags="-s -w" -o $t.Bin ./cmd/agent
            if ($LASTEXITCODE -ne 0) { throw "go build failed for $($t.Bin)" }
        } finally { Pop-Location }
    }
} else {
    $srcDirs = @("internal","cmd","server","prompt","frontend\dist","skills") | ForEach-Object { Join-Path $Root $_ } | Where-Object { Test-Path $_ }
    $newest = Get-ChildItem $srcDirs -Recurse -File -Include *.go,*.md,*.js,*.css,*.html | Sort-Object LastWriteTime -Descending | Select-Object -First 1
    foreach ($t in $targets) {
        $binPath = Join-Path $Root $t.Bin
        if ((Test-Path $binPath) -and $newest -and $newest.LastWriteTime -gt (Get-Item $binPath).LastWriteTime) {
            throw "$($t.Bin) is older than source ($($newest.FullName)); rebuild first (stale-binary guard)"
        }
    }
}
foreach ($t in $targets) {
    if (-not (Test-Path (Join-Path $Root $t.Bin))) {
        throw "$($t.Bin) not found in $Root; build it first"
    }
}

# Relative paths (forward slashes) that must never enter a package.
function Test-Excluded([string]$rel, [string]$otherBin) {
    if ($rel -eq $otherBin) { return $true }
    if ($ExcludeHandover -and $rel -eq "HANDOVER.md") { return $true }
    if ($rel -match '^(data|tests|screenshots[^/]*|\.git|\.gocache|\.gopath|workspace|dist|dist-packages|tmp)/') { return $true }
    if ($rel -match '^docs/(fixes|reviews)/') { return $true }
    if ($rel -match '_test\.go$') { return $true }
    if ($rel -match '\.test\.[^/]*$') { return $true }
    if ($rel -match '(^|/)node_modules/') { return $true }
    if ($rel -match '(^|/)screenshots[^/]*/') { return $true }
    if ($rel -match '(^|/)(setup-code\.txt|state\.db[^/]*|config\.toml|\.env)$') { return $true }
    if ($rel -match '\.(log|zip)$') { return $true }
    return $false
}

Add-Type -AssemblyName System.IO.Compression.FileSystem

foreach ($t in $targets) {
    $zipName = "lever-$($t.Name)-$Version.zip"
    $zipFile = Join-Path $OutDir $zipName
    $stage = Join-Path ([System.IO.Path]::GetTempPath()) ("lever-package-" + [guid]::NewGuid().ToString("N"))
    $stageLever = Join-Path $stage "Lever"
    New-Item -ItemType Directory -Force -Path $stageLever | Out-Null
    try {
        Get-ChildItem -Path $Root -Recurse -File -Force | ForEach-Object {
            $rel = $_.FullName.Substring($Root.Length + 1).Replace("\", "/")
            if (Test-Excluded $rel $t.Other) { return }
            $dest = Join-Path $stageLever $rel.Replace("/", "\")
            New-Item -ItemType Directory -Force -Path (Split-Path -Parent $dest) | Out-Null
            Copy-Item -LiteralPath $_.FullName -Destination $dest
        }

        # Assert on the staged tree before zipping.
        if (-not (Test-Path (Join-Path $stageLever $t.Bin))) {
            throw "ASSERT FAIL: target binary $($t.Bin) missing from package"
        }
        if (Test-Path (Join-Path $stageLever $t.Other)) {
            throw "ASSERT FAIL: other-platform binary $($t.Other) present"
        }
        $bad = Get-ChildItem -Path $stageLever -Recurse -Force | Where-Object {
            $rel = $_.FullName.Substring($stageLever.Length + 1).Replace("\", "/")
            ($_.PSIsContainer -and $_.Name -in @("node_modules", ".git", ".gocache", ".gopath", "workspace")) -or
            ($_.Name -like "screenshots*") -or
            ($rel -eq "data" -or $rel -like "data/*") -or
            (-not $_.PSIsContainer -and (Test-Excluded $rel $t.Other))
        }
        if ($bad) {
            throw ("ASSERT FAIL: forbidden files in package: " + (($bad | ForEach-Object { $_.FullName }) -join "; "))
        }

        if (Test-Path $zipFile) { Remove-Item $zipFile -Force }
        [System.IO.Compression.ZipFile]::CreateFromDirectory($stage, $zipFile)

        # List the finished zip and re-assert on the entry list itself.
        $zip = [System.IO.Compression.ZipFile]::OpenRead($zipFile)
        try {
            $entries = @($zip.Entries | ForEach-Object { $_.FullName.Replace("\", "/") })
        } finally {
            $zip.Dispose()
        }
        $badEntries = $entries | Where-Object {
            ($_ -notlike "Lever/*") -or
            ($_ -match '(^|/)(node_modules|screenshots[^/]*|\.git|\.gocache|\.gopath|workspace)/') -or
            ($_ -match '(^|/)(setup-code\.txt|state\.db[^/]*|config\.toml|\.env)$') -or
            ($_ -match '\.(log|zip)$') -or
            ($_ -match '_test\.go$') -or
            ($_ -match '\.test\.[^/]*$') -or
            ($_ -like "Lever/data/*") -or
            ($_ -like "Lever/tests/*") -or
            ($_ -match '^Lever/docs/(fixes|reviews)/') -or
            ($_ -eq "Lever/$($t.Other)")
        }
        if ($badEntries) {
            Remove-Item $zipFile -Force
            throw ("ASSERT FAIL: forbidden entries in ${zipName}: " + ($badEntries -join "; "))
        }
        if ($entries -notcontains "Lever/$($t.Bin)") {
            Remove-Item $zipFile -Force
            throw "ASSERT FAIL: Lever/$($t.Bin) not in $zipName"
        }
        $size = (Get-Item $zipFile).Length
        Write-Host "OK ${zipName}: $($entries.Count) entries, $size bytes, top-level Lever/, binary Lever/$($t.Bin)"
        if ($env:VERBOSE -eq "1") { $entries | ForEach-Object { Write-Host $_ } }
        Write-Host ((Get-FileHash $zipFile -Algorithm SHA256).Hash.ToLower() + "  " + $zipFile)
    } finally {
        Remove-Item -Recurse -Force $stage -ErrorAction SilentlyContinue
    }
}
Write-Host "Done: packages in $OutDir"
