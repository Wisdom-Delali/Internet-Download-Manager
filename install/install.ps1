<#
.SYNOPSIS
    Builds the download companion and registers it as a Chrome native
    messaging host.

.DESCRIPTION
    Chrome will only launch a native messaging host that is named in the
    registry and that explicitly lists the calling extension's ID. This script
    does both, per user, so it needs no administrator rights.

    The extension ID is not knowable before the extension is loaded, so it must
    be supplied. Load extension\ as an unpacked extension at
    chrome://extensions first, copy its ID, then run this script.

.PARAMETER ExtensionId
    The 32-character ID Chrome assigned the unpacked extension.

.PARAMETER Browser
    Which Chromium browser to register with. Defaults to Chrome.

.PARAMETER SkipBuild
    Register an already-built binary instead of compiling it again.

.EXAMPLE
    .\install.ps1 -ExtensionId abcdefghijklmnopabcdefghijklmnop
#>

[CmdletBinding()]
param(
    [Parameter(Mandatory = $true)]
    [ValidatePattern('^[a-p]{32}$')]
    [string]$ExtensionId,

    [ValidateSet('Chrome', 'Edge', 'Brave')]
    [string]$Browser = 'Chrome',

    [switch]$SkipBuild
)

$ErrorActionPreference = 'Stop'

$HostName   = 'com.wudis.idm.companion'
$RepoRoot   = Split-Path -Parent $PSScriptRoot
$CompanionDir = Join-Path $RepoRoot 'companion'
$BinDir     = Join-Path $CompanionDir 'bin'
$ExePath    = Join-Path $BinDir 'idmhost.exe'

function Write-Step { param([string]$Message) Write-Host "==> $Message" -ForegroundColor Cyan }
function Write-Ok   { param([string]$Message) Write-Host "    $Message" -ForegroundColor Green }
function Write-Warn { param([string]$Message) Write-Host "    $Message" -ForegroundColor Yellow }

# --- 1. Build ---------------------------------------------------------------

if (-not $SkipBuild) {
    Write-Step "Building the companion"

    # Resolved to a plain path so both branches below behave the same: a
    # CommandInfo exposes .Source, a FileInfo does not, and calling the wrong
    # one silently yields $null.
    $goExe = $null
    $goCmd = Get-Command go -ErrorAction SilentlyContinue
    if ($goCmd) {
        $goExe = $goCmd.Source
    }
    else {
        # The Go MSI installs here but does not refresh PATH in a shell that
        # was already open, which is the common case right after installing.
        foreach ($candidate in @(
                (Join-Path $env:ProgramFiles 'Go\bin\go.exe'),
                (Join-Path $env:LOCALAPPDATA 'Programs\Go\bin\go.exe'))) {
            if (Test-Path $candidate) { $goExe = $candidate; break }
        }
    }
    if (-not $goExe) {
        throw "Go is not installed, or not on PATH. Install it from https://go.dev/dl/ (or run: winget install GoLang.Go) and open a new terminal."
    }
    Write-Ok "Using $goExe"

    if (-not (Test-Path $BinDir)) { New-Item -ItemType Directory -Path $BinDir -Force | Out-Null }

    Push-Location $CompanionDir
    try {
        & $goExe build -ldflags="-s -w" -o $ExePath ./cmd/idmhost
        if ($LASTEXITCODE -ne 0) { throw "go build failed with exit code $LASTEXITCODE" }
    }
    finally {
        Pop-Location
    }
    Write-Ok "Built $ExePath"
}

if (-not (Test-Path $ExePath)) {
    throw "The companion binary is missing: $ExePath. Run without -SkipBuild."
}

# --- 2. Host manifest -------------------------------------------------------

Write-Step "Writing the native messaging host manifest"

$ManifestDir  = Join-Path $env:LOCALAPPDATA 'idm-companion'
$ManifestPath = Join-Path $ManifestDir "$HostName.json"
if (-not (Test-Path $ManifestDir)) { New-Item -ItemType Directory -Path $ManifestDir -Force | Out-Null }

# allowed_origins is the access control: only the listed extension may launch
# this host, so the ID must be exact.
$manifest = [ordered]@{
    name            = $HostName
    description     = 'Segmented download companion for the Media Downloader extension'
    path            = (Resolve-Path $ExePath).Path
    type            = 'stdio'
    allowed_origins = @("chrome-extension://$ExtensionId/")
}

$manifest | ConvertTo-Json -Depth 4 | Out-File -FilePath $ManifestPath -Encoding utf8 -Force
Write-Ok "Wrote $ManifestPath"

# --- 3. Registry ------------------------------------------------------------

Write-Step "Registering with $Browser"

$vendorKey = switch ($Browser) {
    'Chrome' { 'HKCU:\Software\Google\Chrome\NativeMessagingHosts' }
    'Edge'   { 'HKCU:\Software\Microsoft\Edge\NativeMessagingHosts' }
    'Brave'  { 'HKCU:\Software\BraveSoftware\Brave-Browser\NativeMessagingHosts' }
}

$hostKey = Join-Path $vendorKey $HostName
if (-not (Test-Path $hostKey)) { New-Item -Path $hostKey -Force | Out-Null }

# Chrome reads the default value of this key as the manifest's path.
Set-ItemProperty -Path $hostKey -Name '(Default)' -Value $ManifestPath
Write-Ok "Registered at $hostKey"

# --- 4. Verify --------------------------------------------------------------

Write-Step "Verifying"

$reported = & $ExePath -version 2>&1
if ($LASTEXITCODE -ne 0) {
    Write-Warn "The companion did not report a version cleanly: $reported"
}
else {
    Write-Ok "Companion responds: $reported"
}

$registered = (Get-ItemProperty -Path $hostKey).'(default)'
if ($registered -ne $ManifestPath) {
    Write-Warn "Registry value is '$registered' but expected '$ManifestPath'"
}

Write-Host ""
Write-Host "Setup complete." -ForegroundColor Green
Write-Host "Restart $Browser, then open the extension's popup." -ForegroundColor Gray
Write-Host ""
Write-Host "If the popup still reports the companion is unavailable:" -ForegroundColor Gray
Write-Host "  - confirm the extension ID at chrome://extensions matches $ExtensionId" -ForegroundColor Gray
Write-Host "  - re-run this script with the correct ID" -ForegroundColor Gray
