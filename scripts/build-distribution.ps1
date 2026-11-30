[CmdletBinding()]
param(
    [Parameter(Mandatory)]
    [ValidateSet('windows', 'linux')]
    [string]$TargetOS,
    [string]$OutputDirectory
)

$ErrorActionPreference = 'Stop'
$repo = Split-Path -Parent $PSScriptRoot
if (-not $OutputDirectory) {
    $OutputDirectory = Join-Path $repo 'dist'
}
$output = [IO.Path]::GetFullPath($OutputDirectory, (Get-Location).ProviderPath)
$stage = Join-Path ([IO.Path]::GetTempPath()) ('irisync-package-' + [Guid]::NewGuid().ToString('N'))
$name = "irisync-$TargetOS-amd64"
$suffix = if ($TargetOS -eq 'windows') { '.exe' } else { '' }
$npm = if ($IsWindows) { 'npm.cmd' } else { 'npm' }

$originalGoOS = $env:GOOS
$originalGoArch = $env:GOARCH
$originalCgo = $env:CGO_ENABLED
Push-Location $repo
try {
    New-Item -ItemType Directory -Path $stage, $output -Force | Out-Null
    $commit = git rev-parse HEAD
    if ($LASTEXITCODE -ne 0) { throw 'Could not read the Git commit.' }
    $changes = git status --porcelain --untracked-files=normal
    if ($LASTEXITCODE -ne 0 -or $changes) { throw 'Build distributions from a clean Git worktree.' }

    & $npm --prefix web ci --no-audit --no-fund
    if ($LASTEXITCODE -ne 0) { throw 'npm ci failed.' }
    & $npm --prefix web run build
    if ($LASTEXITCODE -ne 0) { throw 'Dashboard build failed.' }

    $env:GOOS = $TargetOS
    $env:GOARCH = 'amd64'
    $env:CGO_ENABLED = '0'
    go build -trimpath -tags dashboard -o (Join-Path $stage "irisync-controller$suffix") ./cmd/controller
    if ($LASTEXITCODE -ne 0) { throw 'Controller build failed.' }
    go build -trimpath -o (Join-Path $stage "irisync-agent$suffix") ./cmd/agent
    if ($LASTEXITCODE -ne 0) { throw 'Agent build failed.' }

    foreach ($file in @('distribution.md', 'configuration.md', 'transfer.md')) {
        Copy-Item -LiteralPath (Join-Path $repo "docs/$file") -Destination $stage
    }
    Copy-Item -LiteralPath (Join-Path $repo 'docs/examples') -Destination $stage -Recurse
    if (Test-Path -LiteralPath (Join-Path $repo 'LICENSE')) {
        Copy-Item -LiteralPath (Join-Path $repo 'LICENSE') -Destination $stage
    }
    Set-Content -LiteralPath (Join-Path $stage 'VERSION') -Value @("commit=$commit", "target=$TargetOS/amd64") -Encoding ascii

    $archive = Join-Path $output "$name.zip"
    Compress-Archive -Path (Join-Path $stage '*') -DestinationPath $archive -Force
    $digest = (Get-FileHash -LiteralPath $archive -Algorithm SHA256).Hash.ToLowerInvariant()
    [IO.File]::WriteAllText("$archive.sha256", "$digest  $name.zip" + [char]10)
    Write-Output $archive
    Write-Output "$archive.sha256"
} finally {
    $env:GOOS = $originalGoOS
    $env:GOARCH = $originalGoArch
    $env:CGO_ENABLED = $originalCgo
    Pop-Location
    if (Test-Path -LiteralPath $stage) {
        $resolved = (Resolve-Path -LiteralPath $stage).ProviderPath
        $parent = [IO.Path]::GetFullPath([IO.Path]::GetTempPath()).TrimEnd([IO.Path]::DirectorySeparatorChar)
        if ([IO.Path]::GetDirectoryName($resolved) -eq $parent -and [IO.Path]::GetFileName($resolved) -match '^irisync-package-[a-f0-9]{32}$') {
            Remove-Item -LiteralPath $resolved -Recurse -Force
        }
    }
}
