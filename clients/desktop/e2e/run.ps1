<#
.SYNOPSIS
  End-to-end tests of the Windows desktop app against a running OnScreen server.

.DESCRIPTION
  Builds an isolated copy of the app ("OnScreen E2E": its own install folder,
  app data, keychain entries and MSI upgrade code, so a real OnScreen install
  and its sign-in are never touched), then installs it, signs in and checks
  what only an installed app can show: video playback, the close button
  hiding to the tray, a second launch handing over, links opening in the
  default browser, media keys through Windows' media session, TV mode,
  and the uninstaller removing the sign-in while an upgrade keeps it.
  Everything it installs and stores is removed afterwards.

  It plays a video (muted) and an album (volume 0), opens one tab in the
  default browser (-SkipBrowser to leave that out) and briefly shows its
  windows. See README.md.

.EXAMPLE
  $env:E2E_PASSWORD = '...'; .\run.ps1 -Server http://localhost:7090 -User admin
#>
param(
    [Parameter(Mandatory = $true)][string]$Server,
    [Parameter(Mandatory = $true)][string]$User,
    # Defaults to $env:E2E_PASSWORD so it stays out of the command history.
    [string]$Password = $env:E2E_PASSWORD,
    # Reuse the installer from an earlier build.
    [switch]$NoBuild,
    [switch]$SkipBrowser,
    [string]$VideoId,
    [string]$AlbumId,
    [int]$CdpPort = 9333
)
$ErrorActionPreference = 'Stop'

# Native commands are judged by their exit code. Under 'Stop', Windows
# PowerShell turns any stderr line (a build warning) into a terminating error
# once output is redirected.
function Invoke-Native([string]$What, [scriptblock]$Command) {
    $eap = $ErrorActionPreference
    $ErrorActionPreference = 'Continue'
    try { & $Command } finally { $ErrorActionPreference = $eap }
    if ($LASTEXITCODE) { throw "$What failed (exit $LASTEXITCODE)" }
}

if (-not $Password) { throw 'Pass -Password or set $env:E2E_PASSWORD.' }

$Product = 'OnScreen E2E'
$Identifier = 'com.onscreen.desktop.e2e'
$Keychain = 'com.onscreen.desktop.e2e-test-keychain'
$UpgradeCode = '6a1d2b4e-0f3c-4e8a-9b57-2c8e4f1a7d03'

$e2eDir = $PSScriptRoot
$tauriDir = Resolve-Path (Join-Path $e2eDir '..\src-tauri')
$webDir = Resolve-Path (Join-Path $e2eDir '..\..\..\web')
# Its own target directory: the e2e build never replaces a normal release build.
$targetDir = Join-Path $tauriDir 'target\e2e'
$installer = Join-Path $targetDir "release\bundle\nsis\$($Product)_*_x64-setup.exe"

if (Get-Process onscreen-desktop -ErrorAction SilentlyContinue | Where-Object { $_.Path -like "*\$Product\*" }) {
    throw "$Product is running; quit it first."
}
if (-not (Test-Path (Join-Path $webDir 'node_modules\playwright-core'))) {
    throw "web/node_modules is missing: run npm ci in $webDir first."
}

if (-not $NoBuild) {
    Write-Host "==> Building the web UI..." -ForegroundColor Cyan
    Push-Location $webDir
    try { Invoke-Native 'web build' { npm run build } } finally { Pop-Location }

    Write-Host "==> Building $Product (NSIS installer)..." -ForegroundColor Cyan
    $config = @{
        identifier  = $Identifier
        productName = $Product
        bundle      = @{ windows = @{ wix = @{ upgradeCode = $UpgradeCode } } }
    } | ConvertTo-Json -Depth 5
    # A file, not an inline JSON argument: Windows PowerShell strips the
    # double quotes inside arguments it passes to native commands.
    New-Item -ItemType Directory -Force $targetDir | Out-Null
    $configFile = Join-Path $targetDir 'e2e.tauri.conf.json'
    [IO.File]::WriteAllText($configFile, $config)
    $saved = @{ target = $env:CARGO_TARGET_DIR; keychain = $env:ONSCREEN_KEYCHAIN_SERVICE }
    $env:CARGO_TARGET_DIR = $targetDir
    $env:ONSCREEN_KEYCHAIN_SERVICE = $Keychain
    Push-Location $tauriDir
    try {
        Invoke-Native 'tauri build' { cargo tauri build --bundles nsis --config $configFile -- --locked }
    } finally {
        Pop-Location
        $env:CARGO_TARGET_DIR = $saved.target
        $env:ONSCREEN_KEYCHAIN_SERVICE = $saved.keychain
    }
}

$setup = Get-ChildItem $installer -ErrorAction SilentlyContinue | Sort-Object LastWriteTime | Select-Object -Last 1
if (-not $setup) { throw "No installer matches $installer; run without -NoBuild." }

$env:E2E_INSTALLER = $setup.FullName
$env:E2E_PRODUCT = $Product
$env:E2E_IDENTIFIER = $Identifier
$env:E2E_KEYCHAIN_SERVICE = $Keychain
$env:E2E_SERVER = $Server
$env:E2E_USER = $User
$env:E2E_PASSWORD = $Password
$env:E2E_CDP_PORT = "$CdpPort"
$env:E2E_SKIP_BROWSER = if ($SkipBrowser) { '1' } else { '' }
$env:E2E_VIDEO_ID = $VideoId
$env:E2E_ALBUM_ID = $AlbumId

Write-Host "==> Running the end-to-end tests ($($setup.Name))..." -ForegroundColor Cyan
$eap = $ErrorActionPreference
$ErrorActionPreference = 'Continue'
node --test --test-concurrency=1 (Join-Path $e2eDir 'desktop.e2e.mjs')
$code = $LASTEXITCODE
$ErrorActionPreference = $eap

# The app data the test copy created (the tests uninstall the app itself).
foreach ($dir in "$env:APPDATA\$Identifier", "$env:LOCALAPPDATA\$Identifier") {
    if (Test-Path $dir) { Remove-Item -Recurse -Force $dir -ErrorAction SilentlyContinue }
}
exit $code
