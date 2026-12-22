<#
.SYNOPSIS
    Removes the native messaging host registration and the companion's data.

.PARAMETER KeepData
    Leave preferences and download history in place.
#>

[CmdletBinding()]
param(
    [ValidateSet('Chrome', 'Edge', 'Brave', 'All')]
    [string]$Browser = 'All',

    [switch]$KeepData
)

$ErrorActionPreference = 'Stop'
$HostName = 'com.wudis.idm.companion'

$vendors = @{
    Chrome = 'HKCU:\Software\Google\Chrome\NativeMessagingHosts'
    Edge   = 'HKCU:\Software\Microsoft\Edge\NativeMessagingHosts'
    Brave  = 'HKCU:\Software\BraveSoftware\Brave-Browser\NativeMessagingHosts'
}

$targets = if ($Browser -eq 'All') { $vendors.Keys } else { @($Browser) }

foreach ($name in $targets) {
    $key = Join-Path $vendors[$name] $HostName
    if (Test-Path $key) {
        Remove-Item -Path $key -Recurse -Force
        Write-Host "Removed registration for $name" -ForegroundColor Green
    }
}

$dataDir = Join-Path $env:LOCALAPPDATA 'idm-companion'
if (Test-Path $dataDir) {
    if ($KeepData) {
        # The host manifest must go even when settings are kept, or Chrome will
        # keep pointing at a host that is no longer registered.
        $manifest = Join-Path $dataDir "$HostName.json"
        if (Test-Path $manifest) { Remove-Item $manifest -Force }
        Write-Host "Kept preferences and history in $dataDir" -ForegroundColor Gray
    }
    else {
        Remove-Item -Path $dataDir -Recurse -Force
        Write-Host "Removed $dataDir" -ForegroundColor Green
    }
}

Write-Host ""
Write-Host "The extension itself is removed from chrome://extensions." -ForegroundColor Gray
