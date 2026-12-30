# Installs, uses, updates and uninstalls the all-in-one installer for real, and
# checks what people would notice. It DELETES OnScreen and its data, so it only
# runs on GitHub's machines, which are thrown away afterwards
# (.github/workflows/windows-installer.yml).
#
#   -New   the installer to test
#   -V321  the one of v3.2.1, the last version whose database never started
#   -Last  the one of the last release, if that is later than v3.2.1

[CmdletBinding()]
param(
    [Parameter(Mandatory)]
    [string]$New,
    [Parameter(Mandatory)]
    [string]$V321,
    [string]$Last = ''
)

$ErrorActionPreference = 'Stop'
$ProgressPreference = 'SilentlyContinue'
if ($env:GITHUB_ACTIONS -ne 'true') { throw 'This deletes OnScreen and its data. It is only for a machine that is thrown away.' }

$app = "$env:ProgramFiles\OnScreen"
$data = "$env:ProgramData\OnScreen"
$url = 'http://localhost:7070'
$media = 'C:\Media'
$owners = 'postgresql-x64-17'   # part of GitHub's image; here for a PC whose owner has a PostgreSQL
$login = @{ username = 'installtest'; password = [guid]::NewGuid().ToString('N') }
$script:failed = 0

# ---------------------------------- tools ----------------------------------

function Check {
    param([string]$What, [bool]$Ok, [string]$Got = '')
    if ($Ok) { Write-Host "ok     $What"; return }
    $script:failed++
    Write-Host "::error::$What$(if ($Got) { " (got: $Got)" })"
}

# At the next step, because that one may delete the logs.
function Stop-IfFailed {
    if (-not $script:failed) { return }
    Show-Logs
    Write-Host "`n$($script:failed) failed"
    exit 1
}

function Step { param([string]$Name) Stop-IfFailed; Write-Host "`n=== $Name" }

function Show-Logs {
    Write-Host "`n--- services"
    Get-CimInstance Win32_Service -Filter "Name LIKE 'OnScreen%' OR Name='$owners'" | Format-Table Name, State, StartMode, StartName, ExitCode, PathName -Wrap | Out-String -Width 220 | Write-Host
    $setup = Get-ChildItem $env:RUNNER_TEMP -Filter '*.log' | Sort-Object LastWriteTime | Select-Object -Last 2
    foreach ($f in @(Get-ChildItem "$data\logs" -Recurse -File -ErrorAction SilentlyContinue) + @($setup)) {
        Write-Host "--- $($f.FullName)"
        Get-Content $f.FullName -Tail 30 | ForEach-Object { Write-Host "  $_" }
    }
    Write-Host '--- event log'
    foreach ($log in ('Application', 'OnScreenPostgres'), ('Application', 'PostgreSQL'), ('System', 'Service Control Manager')) {
        Get-EventLog -LogName $log[0] -Source $log[1] -After (Get-Date).AddMinutes(-15) -Newest 25 -ErrorAction SilentlyContinue | Sort-Object Index |
            ForEach-Object { Write-Host "  $($_.TimeGenerated.ToString('HH:mm:ss')) $($_.Source): $(($_.Message, ($_.ReplacementStrings -join ' '))[$_.EventID -eq 0] -replace '\s+', ' ')" }
    }
}

function Invoke-Api {
    param([string]$Method, [string]$Path, $Body, [string]$Token, [hashtable]$Headers = @{})
    if ($Token) { $Headers.Authorization = "Bearer $Token" }
    $call = @{ Method = $Method; Uri = "$url$Path"; Headers = $Headers; TimeoutSec = 30; UseBasicParsing = $true }
    if ($null -ne $Body) { $call.Body = ConvertTo-Json $Body -Depth 5; $call.ContentType = 'application/json' }
    (Invoke-RestMethod @call).data
}

function Test-Ready {
    param([int]$Seconds = 90)
    for ($end = (Get-Date).AddSeconds($Seconds); (Get-Date) -lt $end; Start-Sleep 1) {
        try { if ((Invoke-WebRequest "$url/health/ready" -UseBasicParsing -TimeoutSec 5).StatusCode -eq 200) { return $true } } catch { }
    }
    $false
}

# ------------------------- installing, uninstalling -------------------------

# Unattended, as a managed deployment would.
function Install {
    param([string]$Exe, [string]$Label, [int]$Expect = 0, [scriptblock]$Meanwhile = {})
    $p = Start-Process -FilePath $Exe -ArgumentList '/VERYSILENT', '/SUPPRESSMSGBOXES', '/NORESTART', "/LOG=`"$env:RUNNER_TEMP\$Label.log`"" -PassThru
    $null = $p.Handle   # or the exit code is lost
    for ($end = (Get-Date).AddMinutes(10); -not $p.WaitForExit(1000); ) {
        if ((Get-Date) -gt $end) { throw "$Label did not end within 10 minutes" }
        & $Meanwhile
    }
    Check "Setup ends with $Expect" ($p.ExitCode -eq $Expect) $p.ExitCode
}

# v3.2.1 without a working database. Its script waits five minutes for one, and
# then gives up; the wait is cut short here.
function Install-Broken {
    Install $V321 'v3.2.1' -Meanwhile {
        if (Get-Process pg_isready -ErrorAction SilentlyContinue) {   # what it asks with
            Get-CimInstance Win32_Process -Filter "Name='powershell.exe'" | Where-Object { $_.CommandLine -like '*\postinstall.ps1*' } |
                ForEach-Object { Stop-Process -Id $_.ProcessId -Force -ErrorAction SilentlyContinue }
        }
    }
    Check "v3.2.1 doesn't work" (-not (Test-Ready 5))
}

# What Setup does for "Worker only", which can't be chosen without its window.
# Returns the exit code.
function Install-Worker {
    $conf = "$env:RUNNER_TEMP\worker.conf"
    New-Item -ItemType Directory $app -Force | Out-Null
    Set-Content $conf 'DATABASE_URL=postgres://onscreen:x@192.0.2.1:5432/onscreen', 'VALKEY_URL=redis://192.0.2.1:6379', 'SECRET_KEY=x', 'WORKER_ADDR=:7073'
    Copy-Item "$PSScriptRoot\stop-onscreen.ps1", "$PSScriptRoot\postinstall.ps1" $app
    & powershell.exe -NoProfile -ExecutionPolicy Bypass -File "$app\postinstall.ps1" -InstallDir $app -Mode worker -WorkerConfig $conf | Out-Null
    $LASTEXITCODE
}

Add-Type @'
using System; using System.Collections.Generic; using System.Runtime.InteropServices; using System.Text;
public static class MessageBoxes {
    // 1: no message box of Windows' own when a program can't start. Its children take that over.
    [DllImport("kernel32")] public static extern uint SetErrorMode(uint mode);
    delegate bool EachWindow(IntPtr w, IntPtr p);
    [DllImport("user32")] static extern bool EnumWindows(EachWindow f, IntPtr p);
    [DllImport("user32")] static extern uint GetWindowThreadProcessId(IntPtr w, out uint pid);
    [DllImport("user32", CharSet = CharSet.Unicode)] static extern int GetClassName(IntPtr w, StringBuilder s, int n);
    [DllImport("user32", CharSet = CharSet.Unicode)] static extern IntPtr SendMessage(IntPtr w, uint m, IntPtr n, StringBuilder s);
    [DllImport("user32")] static extern IntPtr GetDlgItem(IntPtr w, int id);
    [DllImport("user32")] static extern bool PostMessage(IntPtr w, uint m, IntPtr a, IntPtr b);
    // Presses Yes in every message box of these processes, or OK where that is all there is. Returns their texts.
    public static string[] PressYes(uint[] processes) {
        var texts = new List<string>();
        EnumWindows((w, p) => {
            uint pid; GetWindowThreadProcessId(w, out pid);
            var s = new StringBuilder(4000); GetClassName(w, s, 100);
            if (Array.IndexOf(processes, pid) < 0 || s.ToString() != "#32770") return true;
            SendMessage(GetDlgItem(w, 0xFFFF), 0x000D, (IntPtr)4000, s); texts.Add(s.ToString());
            int yes = GetDlgItem(w, 6) != IntPtr.Zero ? 6 : 2;   // a single OK has the number of Cancel
            PostMessage(w, 0x0111, (IntPtr)yes, GetDlgItem(w, yes));
            return true;
        }, IntPtr.Zero);
        return texts.ToArray();
    }
}
'@

# -Quietly: with the command that Windows has on record for that, which
# management tools use. Otherwise by hand, with Yes to every question.
# -Old: it is v3.2.1, which leaves its copies of WinSW.exe.
function Uninstall-OnScreen {
    param([switch]$Quietly, [switch]$Old)
    if ($Quietly) {
        $entry = Get-ItemProperty -LiteralPath 'HKLM:\SOFTWARE\Microsoft\Windows\CurrentVersion\Uninstall\{D6FCB7E2-2B5A-4E11-A9F7-OS-CR-INSTALLER}}_is1'
        Check 'the quiet command is /SILENT' ($entry.QuietUninstallString -eq "`"$app\unins000.exe`" /SILENT") $entry.QuietUninstallString
        $p = Start-Process "$app\unins000.exe" -ArgumentList '/SILENT' -PassThru
    } else {
        $p = Start-Process "$app\unins000.exe" -PassThru
    }
    $null = $p.Handle
    # The uninstaller goes on in a copy of itself, also after the first one ended.
    $asked = @()
    for ($end = (Get-Date).AddMinutes(3); (Get-Date) -lt $end; Start-Sleep -Milliseconds 500) {
        $running = @(Get-Process | Where-Object { $_.Name -match '^(unins000|_unins|_iu)' })
        if (-not $running) { break }
        if (-not $Quietly) { $asked += [MessageBoxes]::PressYes([uint32[]]$running.Id) }
    }
    Check 'the uninstaller ends' (-not $running) ($running.Name -join ', ')
    Check 'and ends well' ($p.HasExited -and $p.ExitCode -eq 0) $p.ExitCode
    $left = @(Get-Service -Name OnScreen, OnScreenRedis, OnScreenPostgres -ErrorAction SilentlyContinue)
    Check 'no service is left' ($left.Count -eq 0) ($left.Name -join ', ')
    $programs = @(Get-ChildItem $app -Recurse -Include *.exe, *.dll -ErrorAction SilentlyContinue | Where-Object { -not $Old -or $_.Name -notlike 'service-*.exe' })
    Check 'no program is left' ($programs.Count -eq 0) (($programs | Select-Object -First 5).Name -join ', ')
    Check 'the firewall is closed again' (-not (Get-NetFirewallRule -DisplayName 'OnScreen Server (LAN)' -ErrorAction SilentlyContinue))
    if ($Quietly) {
        Check 'the data is kept' (Test-Path "$data\pgdata\PG_VERSION")
    } else {
        Check 'it asks about the data' ([bool]($asked -like 'Remove the OnScreen database and logs*')) ($asked -join ' / ')
        Check 'the data is gone' (-not (Test-Path $data))
    }
    Stop-IfFailed
}

# ------------------------------ using OnScreen ------------------------------

function Test-Running {
    param([switch]$OwnersDatabase)
    Check 'OnScreen answers' (Test-Ready)
    $accounts = @{ OnScreen = 'LocalSystem'; OnScreenRedis = 'LocalSystem'; OnScreenPostgres = 'NT AUTHORITY\NetworkService' }
    if ($OwnersDatabase) {
        $accounts.Remove('OnScreenPostgres')
        Check 'our own database has no service' (-not (Get-Service OnScreenPostgres -ErrorAction SilentlyContinue))
        Check "the owner's PostgreSQL is running" ((Get-Service $owners).Status -eq 'Running')
    }
    foreach ($name in $accounts.Keys) {
        $w = Get-CimInstance Win32_Service -Filter "Name='$name'"
        Check "$name runs, as $($accounts[$name]), and starts with Windows" ($w.State -eq 'Running' -and $w.StartName -eq $accounts[$name] -and $w.StartMode -eq 'Auto') "$($w.State), $($w.StartName), $($w.StartMode)"
    }
    Check 'the web app is served' ((Invoke-WebRequest "$url/" -UseBasicParsing -TimeoutSec 15).Content -match '<html')
    $secret = @((Get-ChildItem $app -Filter '*.env*' -Force).FullName) + @("$app\service-onscreen.xml", "$data\server.env", "$data\pgdata", "$data\logs")
    foreach ($p in $secret) {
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
    Check 'a new account can be made, and the scan finds the film' ([bool]$film)
    $null = Invoke-Api PUT "/api/v1/items/$film/progress" @{ view_offset_ms = 123000; duration_ms = 300000; state = 'paused' } $token
}

function Test-Data {
    $script:token = (Invoke-Api POST /api/v1/auth/login $login).access_token
    $item = Invoke-Api GET "/api/v1/items/$film" $null $token
    Check 'the account, the film and the place in it are still there' ($item.view_offset_ms -eq 123000) "$($item.title), $($item.view_offset_ms)"
}

function Get-SecretKey { (Select-String "$app\.env" -Pattern '^SECRET_KEY="?([^"]+)').Matches[0].Groups[1].Value }

function Stop-All { & "$PSScriptRoot\stop-onscreen.ps1" -InstallDir $app; Check 'everything stops' ($LASTEXITCODE -eq 0) $LASTEXITCODE }

function Start-OwnersPostgres { Set-Service $owners -StartupType Manual; Start-Service $owners }

function Invoke-OwnersSql {
    $commands = $args | ForEach-Object { '-c'; $_ }
    $env:PGPASSWORD = 'root'   # the image's
    & "$app\pgsql\bin\psql.exe" -X -h localhost -U postgres -v ON_ERROR_STOP=1 $commands
    if ($LASTEXITCODE -ne 0) { throw "the owner's PostgreSQL could not be prepared" }
    $env:PGPASSWORD = $null
}

function Get-DatabasePassword { (Select-String "$app\.env" -Pattern '^DATABASE_URL="postgres://[^:]+:([^@]+)@').Matches[0].Groups[1].Value }

# In its last line, and maybe in those before it.
function Test-LogSays {
    param([string]$Last, [string]$Before = '')
    $end = Get-Content "$data\logs\install.log" -Tail 14
    Check 'install.log says why' ($end[-1] -match "FAILED: .*$Last" -and "$end" -match $Before) ($end -join "`n")
}

# ----------------------------------- go ------------------------------------

try {
    Step 'First install, and another PostgreSQL has the port: Setup says so'
    Start-OwnersPostgres
    Install $New 'first-port-taken' -Expect 100
    Test-LogSays 'needs port 5432.*: postgres'
    Stop-Service $owners

    Step 'First install, on a PC without the Visual C++ runtime'
    $names = 'vcruntime140.dll', 'vcruntime140_1.dll', 'msvcp140.dll'
    $runtime = $names | ForEach-Object { "$env:SystemRoot\System32\$_" }
    $path = $env:PATH
    $env:PATH = "$env:SystemRoot\System32;$env:SystemRoot"   # Python has it too, for example
    foreach ($f in $runtime) {
        takeown.exe /f $f | Out-Null
        icacls.exe $f /grant '*S-1-5-32-544:F' | Out-Null
        [IO.File]::Move($f, "$f.off")
    }
    $begin = Get-Date
    Install $New 'first'
    Test-Running
    # And only because the installer brings it: the same programs without it.
    $copy = New-Item -ItemType Directory "$env:RUNNER_TEMP\pgsql-bin"
    Copy-Item "$app\pgsql\bin\*" $copy -Exclude $names
    $null = [MessageBoxes]::SetErrorMode(1)
    & "$copy\initdb.exe" --version | Out-Null
    Check "PostgreSQL can't start without the runtime" ($LASTEXITCODE -eq -1073741515) $LASTEXITCODE
    foreach ($f in $runtime) { [IO.File]::Move("$f.off", $f) }
    $env:PATH = $path
    Add-Data
    $events = @(Get-EventLog -LogName Application -Source OnScreenPostgres -After $begin.AddSeconds(-1) -ErrorAction SilentlyContinue | Where-Object { $_.Message -match 'ready to accept connections' })
    Check 'the database reports to the event log, and Windows can show it' ($events -and $events[0].Message -match '^20\d\d-') $(if ($events) { $events[0].Message })

    Step 'Update while a film is being converted'
    $null = Invoke-Api POST "/api/v1/items/$film/transcode" @{ height = 240; position_ms = 0 } $token @{ 'X-Client-Capabilities' = 'videoDecoder=h264,audioDecoder=aac,container=mp4' }
    Start-Sleep 3
    $before = @(Get-Process server, ffmpeg -ErrorAction SilentlyContinue)
    Check 'the server and ffmpeg are running' ($before.Name -contains 'server' -and $before.Name -contains 'ffmpeg') ($before.Name -join ', ')
    Install $New 'update'
    Check 'no file was in use' (-not (Select-String "$env:RUNNER_TEMP\update.log" -Pattern 'failed; code|in use' -Quiet))
    $still = @(Get-Process server, ffmpeg -ErrorAction SilentlyContinue | Where-Object { $before.Id -contains $_.Id })
    Check 'the old programs have ended' ($still.Count -eq 0) ($still.Name -join ', ')
    Test-Running
    Test-Data

    Step 'Everything stopped, then started the way Windows does it'
    Stop-All
    Start-Service OnScreen   # brings the other two along
    Test-Running
    Test-Data

    Step 'Everything killed, as in a power cut, then started'
    Get-Process | Where-Object { $_.Path -like "$app\*" } | Stop-Process -Force -ErrorAction SilentlyContinue
    Start-Service OnScreen
    Test-Running
    Test-Data
    Start-Sleep 15   # Windows itself starts what was killed after 10 s: not in the middle of the next step

    Step "The database can't start: Setup says so, and the next try works"
    Stop-All
    $conf = "$data\pgdata\postgresql.conf"
    $good = Get-Content $conf
    Add-Content $conf 'no_such_setting = 1'
    Install $New 'bad-setting' -Expect 100
    Test-LogSays 'Failed to start service' -Before 'postgres: .*no_such_setting'
    Set-Content $conf $good -Encoding ASCII
    Install $New 'good-setting'
    Test-Running
    Test-Data

    Step "Another PostgreSQL has the port, and would even accept OnScreen's login: Setup says so, and the next try works"
    Stop-All
    Start-OwnersPostgres
    Invoke-OwnersSql "CREATE ROLE onscreen LOGIN PASSWORD '$(Get-DatabasePassword)'" 'CREATE DATABASE onscreen OWNER onscreen'
    Install $New 'port-taken' -Expect 100
    Test-LogSays 'needs port 5432.*: postgres'
    Invoke-OwnersSql 'DROP DATABASE onscreen' 'DROP ROLE onscreen'
    Stop-Service $owners
    Install $New 'port-free'
    Test-Running
    Test-Data

    Step 'Uninstall quietly, delete the rest of the program folder, and install again'
    $key = Get-SecretKey
    Uninstall-OnScreen -Quietly
    Remove-Item -Recurse -Force $app
    Install $New 'again'
    Test-Running
    Test-Data
    Check 'the SECRET_KEY is the same' ((Get-SecretKey) -eq $key)

    Step 'Uninstall and delete the data, and install again'
    Uninstall-OnScreen
    Install $New 'again-new-data'
    Test-Running
    Check 'the SECRET_KEY is the same, so old backups stay readable' ((Get-SecretKey) -eq $key)
    Add-Data

    Step "'Worker only' by mistake on a server: Setup says so, and the server is as before"
    $code = Install-Worker
    Check 'it ends with 1' ($code -eq 1) $code
    Test-LogSays "set up as 'Full server'"
    Install $New 'server-again'
    Test-Running
    Test-Data

    Step "'Full server' by mistake on a worker PC: Setup says so, and what it says to do works"
    Uninstall-OnScreen
    $code = Install-Worker
    Check "'Worker only' ends with 0" ($code -eq 0) $code
    Check 'the worker starts at sign-in' ([bool](Get-ScheduledTask OnScreenWorker -ErrorAction SilentlyContinue))
    Install $New 'worker-pc' -Expect 100
    Test-LogSays "set up as 'Worker only'"
    Rename-Item "$app\.env" '.env.old'
    Install $New 'worker-to-server'   # without having uninstalled it, as somebody might
    Test-Running
    Check 'the worker is gone' (-not (Get-ScheduledTask OnScreenWorker -ErrorAction SilentlyContinue))
    Check 'the server has the SECRET_KEY back that it had before' ((Get-SecretKey) -eq $key)
    Uninstall-OnScreen

    Step 'From v3.2.1, whose database never started'
    Remove-Item -Recurse -Force $app
    Install-Broken
    $key = Get-SecretKey
    Install $New 'from-v3.2.1'
    Test-Running
    Check 'the SECRET_KEY is the same' ((Get-SecretKey) -eq $key)
    Add-Data
    Uninstall-OnScreen

    Step 'From v3.2.1 as the release note says: uninstall it with its data first'
    Remove-Item -Recurse -Force $app
    Install-Broken
    Uninstall-OnScreen -Old
    Install $New 'after-v3.2.1'
    Test-Running
    Uninstall-OnScreen

    Step 'v3.2.1 once more, over a deleted database: its password is lost. Setup says what to do, and that works'
    Install-Broken
    Install $New 'lost-password' -Expect 100
    Test-LogSays "doesn't accept the login.* answer Yes to deleting its data"
    Uninstall-OnScreen
    Install $New 'new-password'
    Test-Running

    Step "From v3.2.1 that works, because it uses its owner's PostgreSQL"
    Uninstall-OnScreen
    Remove-Item -Recurse -Force $app
    Install-Broken
    Stop-All
    Start-OwnersPostgres
    Invoke-OwnersSql "ALTER ROLE postgres PASSWORD '$(Get-DatabasePassword)'" 'CREATE DATABASE onscreen'
    Install $V321 'v3.2.1-again'
    Check 'v3.2.1 works' (Test-Ready)
    Add-Data

    Step "Setup can't go on, because a program is in use: v3.2.1 runs again"
    Copy-Item "$env:SystemRoot\System32\PING.EXE" "$app\redis\busy.exe"
    $busy = Start-Process "$app\redis\busy.exe" -ArgumentList '-n 900 127.0.0.1' -WindowStyle Hidden -PassThru
    Install $New 'busy' -Expect 7
    Stop-Process -Id $busy.Id
    $busy.WaitForExit()
    Remove-Item "$app\redis\busy.exe"
    Check 'v3.2.1 works' (Test-Ready)
    Test-Data

    # Twice: from v3.2.1, and then as an update of the new version.
    foreach ($from in 'v3.2.1', 'new') {
        Step "The owner's PostgreSQL is off: Setup says so, and doesn't go on with an empty database ($from)"
        Stop-Service $owners
        Install $New "owners-off-$from" -Expect 100
        Test-LogSays "not OnScreen's own: is it running"

        Step "It is running again, and stays in use ($from)"
        Start-Service $owners
        Install $New "owners-on-$from"
        Test-Running -OwnersDatabase
        Test-Data
    }
    Stop-Service $owners

    if ($Last) {
        Step 'From the last release'
        Uninstall-OnScreen
        Remove-Item -Recurse -Force $app
        Install $Last 'last'
        Check 'the last release works' (Test-Ready)
        Add-Data
        Install $New 'from-last'
        Test-Running
        Test-Data
    }
} catch {
    $script:failed++
    Write-Host "::error::stopped at line $($_.InvocationInfo.ScriptLineNumber): $($_.Exception.Message)"
}
Stop-IfFailed
Write-Host "`nall right"
exit 0
