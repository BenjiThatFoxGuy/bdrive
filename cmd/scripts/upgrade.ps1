# Shipped inside the binary and run by `teldrive upgrade`. Downloads the latest release,
# checks it against the published checksums, swaps it in and keeps one previous binary.
# Expects BDRIVE_BIN, BDRIVE_VERSION and BDRIVE_ARCH.
$ErrorActionPreference = 'Stop'
$ProgressPreference = 'SilentlyContinue'

$repo = 'BenjiThatFoxGuy/bdrive'
$bin = $env:BDRIVE_BIN
$dir = Split-Path -Parent $bin
$previous = "$bin.previous"

$tag = (Invoke-RestMethod -UseBasicParsing "https://api.github.com/repos/$repo/releases/latest").tag_name
if (-not $tag) { throw 'could not work out the latest release' }
if ($env:BDRIVE_VERSION -eq $tag -or $env:BDRIVE_VERSION.StartsWith("$tag-")) {
    Write-Host "Nothing to do: running $($env:BDRIVE_VERSION), latest release is $tag."
    exit 0
}

# Clear anything an interrupted run left behind, then work next to the binary.
Get-ChildItem -Path $dir -Filter '.bdrive-upgrade.*' -Force | Remove-Item -Recurse -Force
Remove-Item -Force -ErrorAction SilentlyContinue "$bin.old"
$work = Join-Path $dir ".bdrive-upgrade.$PID"
New-Item -ItemType Directory -Path $work | Out-Null

try {
    $asset = "bdrive-$tag-windows-$($env:BDRIVE_ARCH).zip"
    $base = "https://github.com/$repo/releases/download/$tag"
    Write-Host "Downloading $asset..."
    Invoke-WebRequest -UseBasicParsing "$base/$asset" -OutFile (Join-Path $work $asset)
    Invoke-WebRequest -UseBasicParsing "$base/bdrive_checksums.txt" -OutFile (Join-Path $work 'checksums')

    $line = Get-Content (Join-Path $work 'checksums') | Where-Object { ($_ -split '\s+')[1] -eq $asset }
    $got = (Get-FileHash -Algorithm SHA256 (Join-Path $work $asset)).Hash
    if (-not $line -or ($line -split '\s+')[0] -ne $got) { throw "checksum mismatch for $asset" }

    Expand-Archive -Path (Join-Path $work $asset) -DestinationPath $work -Force
    $new = Join-Path $work 'teldrive.exe'
    & $new version | Out-Null
    if ($LASTEXITCODE -ne 0) { throw 'the downloaded binary does not run here' }

    # A running executable can be renamed but not overwritten or deleted.
    if (Test-Path $previous) {
        try { Remove-Item -Force $previous }
        catch { throw "cannot replace $previous, restart BDrive first" }
    }
    Move-Item $bin $previous
    try { Move-Item $new $bin }
    catch {
        Move-Item $previous $bin
        throw
    }
    Write-Host "Installed $tag. Restart BDrive to use it."
}
finally {
    Remove-Item -Recurse -Force -ErrorAction SilentlyContinue $work
}
