# Installs, uses, updates and uninstalls the all-in-one installer for real, and
# checks what people would notice. It DELETES OnScreen and its data, so it only
# runs on GitHub's machines, which are thrown away afterwards
# (.github/workflows/windows-installer.yml).
#
#   -New  the installer to test
#   -Old  the installer of the last release, to update from

[CmdletBinding()]
param(
    [Parameter(Mandatory)]
    [string]$New,
    [Parameter(Mandatory)]
    [string]$Old
)

$ErrorActionPreference = 'Stop'
$ProgressPreference = 'SilentlyContinue'
if ($env:GITHUB_ACTIONS -ne 'true') { throw 'This deletes OnScreen and its data. It is only for a machine that is thrown away.' }

$app = "$env:ProgramFiles\OnScreen"
$data = "$env:ProgramData\OnScreen"
$url = 'http://localhost:7070'
$media = 'C:\Media'
$login = @{ username = 'installtest'; password = [guid]::NewGuid().ToString('N') }
$script:failed = 0

function Step { param([string]$Name) Write-Host "`n=== $Name" }

function Check {
    param([string]$What, [bool]$Ok, [string]$Got = '')
    if ($Ok) { Write-Host "ok     $What"; return }
    $script:failed++
    Write-Host "::error::$What$(if ($Got) { " (got: $Got)" })"
}

function Invoke-Api {
    param([string]$Method, [string]$Path, $Body, [string]$Token, [hashtable]$Headers = @{})
    if ($Token) { $Headers.Authorization = "Bearer $Token" }
    $call = @{ Method = $Method; Uri = "$url$Path"; Headers = $Headers; TimeoutSec = 30; UseBasicParsing = $true }
    if ($null -ne $Body) { $call.Body = ConvertTo-Json $Body -Depth 5; $call.ContentType = 'application/json' }
    (Invoke-RestMethod @call).data
}

function Test-Ready {
    param([int]$Seconds)
    for ($end = (Get-Date).AddSeconds($Seconds); (Get-Date) -lt $end; Start-Sleep 1) {
        try { if ((Invoke-WebRequest "$url/health/ready" -UseBasicParsing -TimeoutSec 5).StatusCode -eq 200) { return $true } } catch { }
    }
    $false
}

# Unattended, as a managed deployment would. Returns the exit code.
function Invoke-Unattended {
    param([string]$Exe, [string]$Label)
    $p = Start-Process -FilePath $Exe -ArgumentList '/VERYSILENT', '/SUPPRESSMSGBOXES', '/NORESTART', "/LOG=`"$env:RUNNER_TEMP\$Label.log`"" -PassThru
    $null = $p.Handle   # or the exit code is lost
    if (-not $p.WaitForExit(600000)) { throw "$Label did not end within 10 minutes" }
    $p.ExitCode
}

function Uninstall-OnScreen {
    param([string]$Label)
    $code = Invoke-Unattended "$app\unins000.exe" $Label
    # The uninstaller goes on in a copy of itself.
    for ($i = 0; $i -lt 60 -and (Test-Path "$app\unins000.exe"); $i++) { Start-Sleep 1 }
    Check 'the uninstaller ends well' ($code -eq 0) $code
    $left = @(Get-Service -Name OnScreen, OnScreenRedis, OnScreenPostgres -ErrorAction SilentlyContinue)
    Check 'no service is left' ($left.Count -eq 0) ($left.Name -join ', ')
    $programs = @(Get-ChildItem $app -Recurse -Include *.exe, *.dll -ErrorAction SilentlyContinue)
    Check 'no program is left' ($programs.Count -eq 0) (($programs | Select-Object -First 5).Name -join ', ')
    Check 'the firewall is closed again' (-not (Get-NetFirewallRule -DisplayName 'OnScreen Server (LAN)' -ErrorAction SilentlyContinue))
}

function Test-Running {
    Check 'OnScreen answers' (Test-Ready 90)
    foreach ($s in @(('OnScreen', 'LocalSystem'), ('OnScreenRedis', 'LocalSystem'), ('OnScreenPostgres', 'NT AUTHORITY\NetworkService'))) {
        $w = Get-CimInstance Win32_Service -Filter "Name='$($s[0])'"
        Check "$($s[0]) runs, as $($s[1]), and starts with Windows" ($w.State -eq 'Running' -and $w.StartName -eq $s[1] -and $w.StartMode -eq 'Auto') "$($w.State), $($w.StartName), $($w.StartMode)"
    }
    Check 'the web app is served' ((Invoke-WebRequest "$url/" -UseBasicParsing -TimeoutSec 15).Content -match '<html')
    foreach ($p in "$app\.env", "$app\service-onscreen.xml", "$data\pgdata", "$data\logs\postgres") {
        $open = @((Get-Acl $p).Access | Where-Object { $_.IdentityReference -match 'Users$|Everyone' })
        Check "ordinary users can't open $p" ($open.Count -eq 0) ($open.IdentityReference -join ', ')
    }
}

# An account, a library with a film, and a place in it.
function Add-Data {
    $null = Invoke-Api POST /api/v1/auth/register $login
    $script:token = (Invoke-Api POST /api/v1/auth/login $login).access_token
    $folder = "$media\Test Film (2020)"
    if (-not (Test-Path $folder)) {
        New-Item -ItemType Directory $folder | Out-Null
        & "$app\ffmpeg\ffmpeg.exe" -v error -f lavfi -i testsrc2=size=640x360:rate=24 -f lavfi -i sine -t 300 -c:v libx264 -preset ultrafast -c:a aac "$folder\Test Film (2020).mkv"
        if ($LASTEXITCODE -ne 0) { throw "ffmpeg could not make the film (exit $LASTEXITCODE)" }
    }
    $lib = (Invoke-Api POST /api/v1/libraries @{ name = 'Films'; type = 'movie'; scan_paths = @($media); trickplay_enabled = $false } $token).id
    $null = Invoke-Api POST "/api/v1/libraries/$lib/scan" $null $token
    for ($i = 0; $i -lt 60; $i++) {
        $item = @(Invoke-Api GET "/api/v1/libraries/$lib/items?limit=5" $null $token) | Select-Object -First 1
        if ($item.id) { break }
        Start-Sleep 1
    }
    $script:film = $item.id
    Check 'the scan finds the film' ([bool]$film)
    $null = Invoke-Api PUT "/api/v1/items/$film/progress" @{ view_offset_ms = 123000; duration_ms = 300000; state = 'paused' } $token
}

function Test-Data {
    $script:token = (Invoke-Api POST /api/v1/auth/login $login).access_token
    $item = Invoke-Api GET "/api/v1/items/$film" $null $token
    Check 'the account, the film and the place in it are still there' ($item.view_offset_ms -eq 123000) "$($item.title), $($item.view_offset_ms)"
}

function Get-SecretKey { (Select-String "$app\.env" -Pattern '^SECRET_KEY="?([^"]+)').Matches[0].Groups[1].Value }

function Show-Logs {
    Write-Host "`n--- services"
    Get-CimInstance Win32_Service -Filter "Name LIKE 'OnScreen%'" | Format-Table Name, State, StartName, ExitCode, PathName -Wrap | Out-String -Width 220 | Write-Host
    foreach ($f in @(Get-ChildItem "$data\logs" -Recurse -File -ErrorAction SilentlyContinue | Where-Object Length) + @(Get-ChildItem $env:RUNNER_TEMP -Filter '*.log')) {
        Write-Host "--- $($f.FullName)"
        Get-Content $f.FullName -Tail 25 | ForEach-Object { Write-Host "  $_" }
    }
    Write-Host '--- event log'
    foreach ($q in @{ LogName = 'Application'; ProviderName = 'PostgreSQL' }, @{ LogName = 'System'; ProviderName = 'Service Control Manager' }) {
        Get-WinEvent -FilterHashtable ($q + @{ StartTime = (Get-Date).AddHours(-1) }) -ErrorAction SilentlyContinue |
            Where-Object { $_.Message -match 'postgres|OnScreen|server' } | Select-Object -First 15 |
            ForEach-Object { Write-Host "  $($_.TimeCreated.ToString('HH:mm:ss')) $($_.Message -replace '\s+', ' ')" }
    }
}

try {
    Step 'First install'
    $code = Invoke-Unattended $New 'install'
    Check 'Setup ends well' ($code -eq 0) $code
    Test-Running
    Add-Data
    Check 'Postgres writes its log' (@(Get-ChildItem "$data\logs\postgres" | Where-Object Length).Count -gt 0)

    Step 'Update while a film is being converted'
    $null = Invoke-Api POST "/api/v1/items/$film/transcode" @{ height = 240; position_ms = 0 } $token @{ 'X-Client-Capabilities' = 'videoDecoder=h264,audioDecoder=aac,container=mp4' }
    Start-Sleep 3
    $before = @(Get-Process server, ffmpeg -ErrorAction SilentlyContinue)
    Check 'the server and ffmpeg are running' ($before.Name -contains 'server' -and $before.Name -contains 'ffmpeg') ($before.Name -join ', ')
    $code = Invoke-Unattended $New 'update'
    Check 'Setup ends well' ($code -eq 0) $code
    Check 'no file was in use' (-not (Select-String "$env:RUNNER_TEMP\update.log" -Pattern 'failed; code|in use' -Quiet))
    $still = @(Get-Process server, ffmpeg -ErrorAction SilentlyContinue | Where-Object { $before.Id -contains $_.Id })
    Check 'the old programs have ended' ($still.Count -eq 0) ($still.Name -join ', ')
    Test-Running
    Test-Data

    Step 'Everything stopped, then started the way Windows does it'
    & "$app\stop-onscreen.ps1" -InstallDir $app
    Check 'everything stops' ($LASTEXITCODE -eq 0) $LASTEXITCODE
    Start-Service OnScreen   # brings the other two along
    Test-Running
    Test-Data

    Step 'Everything killed, as in a power cut, then started'
    Get-Process | Where-Object { $_.Path -like "$app\*" } | Stop-Process -Force -ErrorAction SilentlyContinue
    Start-Service OnScreen
    Test-Running
    Test-Data

    Step "The database can't start: Setup says so, and the next try works"
    & "$app\stop-onscreen.ps1" -InstallDir $app
    $taken = '127.0.0.1', '::1' | ForEach-Object { New-Object Net.Sockets.TcpListener ([Net.IPAddress]$_), 5432 }
    $taken | ForEach-Object { $_.Start() }
    $code = Invoke-Unattended $New 'port-taken'
    $taken | ForEach-Object { $_.Stop() }
    Check 'Setup says that it failed' ($code -eq 100) $code
    $end = (Get-Content "$data\logs\install.log" -Tail 14) -join "`n"
    Check 'install.log says why' ($end -match 'postgres: .*could not bind' -and $end -match 'FAILED: ') $end
    $code = Invoke-Unattended $New 'next-try'
    Check 'the next try works' ($code -eq 0) $code
    Test-Running
    Test-Data

    Step 'Uninstall, and install again with the data kept'
    $key = Get-SecretKey
    Uninstall-OnScreen 'uninstall'
    Check 'the data is kept' (Test-Path "$data\pgdata\PG_VERSION")
    $code = Invoke-Unattended $New 'install-again'
    Check 'Setup ends well' ($code -eq 0) $code
    Test-Running
    Test-Data

    Step 'Uninstall, delete the data, and install again'
    Uninstall-OnScreen 'uninstall-2'
    Remove-Item -Recurse -Force $data
    $code = Invoke-Unattended $New 'install-new-data'
    Check 'Setup ends well' ($code -eq 0) $code
    Test-Running
    Check 'the SECRET_KEY is the same, so old backups stay readable' ((Get-SecretKey) -eq $key)
    Add-Data   # a first account can be made again

    Step 'From the last release to this one'
    Uninstall-OnScreen 'uninstall-3'
    Remove-Item -Recurse -Force $data, $app
    $code = Invoke-Unattended $Old 'last-release'
    $worked = Test-Ready 45   # not up to v3.2.1: Postgres never started there
    Write-Host "       $(Split-Path -Leaf $Old): exit $code, OnScreen answers: $worked"
    if ($worked) { Add-Data }
    $key = Get-SecretKey
    $code = Invoke-Unattended $New 'update-from-last-release'
    Check 'Setup ends well' ($code -eq 0) $code
    Test-Running
    Check 'the SECRET_KEY is the same' ((Get-SecretKey) -eq $key)
    if ($worked) { Test-Data } else { Add-Data }
} catch {
    $script:failed++
    Write-Host "::error::stopped at line $($_.InvocationInfo.ScriptLineNumber): $($_.Exception.Message)"
}
if ($script:failed) { Show-Logs; Write-Host "`n$($script:failed) failed"; exit 1 }
Write-Host "`nall right"
