# Post-install. Two modes:
#   full   (default) - initialise local Postgres + Redis, create DB, migrate,
#                      register Postgres/Redis/OnScreen services. Single-box
#                      all-in-one server.
#   worker           - no local DB; write a .env pointing at a remote primary's
#                      shared DATABASE_URL + VALKEY_URL and register only the
#                      transcode worker service. Joins the primary's fleet.
#
# Setup runs it once the files are copied (CurStepChanged in onscreen.iss), and
# tells the user if it fails. It can be run again: every step can be repeated.

[CmdletBinding()]
param(
    [Parameter(Mandatory)]
    [string]$InstallDir,
    [string]$Mode = "full",
    [string]$WorkerConfig = ""
)

$ErrorActionPreference = "Stop"
$dataRoot = "$env:ProgramData\OnScreen"
$pgdata   = "$dataRoot\pgdata"
$logs     = "$dataRoot\logs"
$envFile  = "$InstallDir\.env"
# A copy of a server's .env, beside the database that is of no use without it.
# The original is in the program folder, which people delete after an uninstall.
$envCopy  = "$dataRoot\server.env"
# Password of the cluster's superuser, "postgres", for the administrator.
# OnScreen doesn't use it: it connects as "onscreen", an ordinary role that
# owns the database, with the password in .env. (Clusters from before v3.3
# have no such file; there .env holds the superuser's password.)
$pgAdminFile = "$dataRoot\postgres-superuser-password.txt"

New-Item -ItemType Directory -Path $dataRoot, $logs -Force | Out-Null

# -- ACL hardening ------------------------------------------------------------
# The services OnScreen and Redis run as LocalSystem, so anything a non-admin
# user can WRITE in their binaries/config/data dirs is a path to SYSTEM, and
# anything they can READ in .env / the service XML hands them
# SECRET_KEY (forge admin tokens, decrypt stored API keys) and the Postgres
# superuser DSN. Well-known SIDs, not names, so this works on non-English
# Windows.
$SidSystem = '*S-1-5-18'      # NT AUTHORITY\SYSTEM
$SidAdmins = '*S-1-5-32-544'  # BUILTIN\Administrators
$SidUsers  = '*S-1-5-32-545'  # BUILTIN\Users
$SidNetworkService = '*S-1-5-20'  # NT AUTHORITY\NETWORK SERVICE (runs Postgres)

function Invoke-Icacls {
    param([string[]]$IcaclsArgs)
    # Function-local: judge by exit code, not by stderr text (PS 5.1 turns
    # native stderr into terminating errors under EAP=Stop).
    $ErrorActionPreference = 'Continue'
    $out = & icacls.exe @IcaclsArgs 2>&1
    if ($LASTEXITCODE -ne 0) { throw "icacls $($IcaclsArgs -join ' ') failed (exit $LASTEXITCODE): $out" }
}

# Replace a directory tree's ACL with SYSTEM + Administrators full control
# (plus Users read/execute when asked), dropping what it inherited from its
# parent - e.g. "Authenticated Users: Modify" when installed under C:\ - and any
# explicit ACEs on children, such as the "users-modify" grants older installers
# put on %ProgramData%\OnScreen\pgdata and \logs.
function Set-RestrictedTreeAcl {
    param([string]$Path, [switch]$UsersReadExecute)
    $grants = @("${SidSystem}:(OI)(CI)F", "${SidAdmins}:(OI)(CI)F")
    if ($UsersReadExecute) { $grants += "${SidUsers}:(OI)(CI)RX" }
    Invoke-Icacls (@($Path, '/inheritance:r', '/grant:r') + $grants)
    if (Get-ChildItem -LiteralPath $Path -Force -ErrorAction SilentlyContinue | Select-Object -First 1) {
        # Best-effort on children: one locked file must not abort the install
        # (the root ACL above, which is what new files inherit, already held).
        $ErrorActionPreference = 'Continue'
        $out = & icacls.exe "$Path\*" /reset /T /C /Q 2>&1
        if ($LASTEXITCODE -ne 0) { Write-Log "WARN: icacls /reset under $Path reported errors: $out" }
    }
}

# Secret-bearing files: SYSTEM + Administrators only, nothing inherited.
# $ExtraReader optionally gets read (e.g. the worker task's account).
function Protect-SecretFile {
    param([string]$Path, [string]$ExtraReader = "")
    if (-not (Test-Path -LiteralPath $Path)) { return }
    $grants = @("${SidSystem}:F", "${SidAdmins}:F")
    if ($ExtraReader) { $grants += "${ExtraReader}:R" }
    Invoke-Icacls (@($Path, '/inheritance:r', '/grant:r') + $grants)
}

# initdb.exe, and the postmaster that pg_ctl starts, never run with this
# script's admin token: Windows Postgres refuses admin rights, so both drop
# to a RESTRICTED copy of it (BUILTIN\Administrators becomes deny-only; the
# user SID stays). Under the SYSTEM + Administrators ACL that copy can reach
# pgdata / logs only through an ACE for the installing account's own SID, so
# initdb and the bootstrap start (fresh installs only) get one for exactly
# that window, removed again right after. Not "Users": any local account
# could then read the cluster. When this runs AS SYSTEM (silent/managed
# deployment) the permanent SYSTEM ACE already covers the restricted token,
# and granting/revoking "the installer" would strip SYSTEM's own ACE.
$InstallerSid = [System.Security.Principal.WindowsIdentity]::GetCurrent().User.Value
$script:InstallerPgGrant = $false

function Grant-InstallerPgAccess {
    if ($InstallerSid -eq 'S-1-5-18' -or $script:InstallerPgGrant) { return }
    # Set first: if the second grant fails, the finally still revokes the first.
    $script:InstallerPgGrant = $true
    foreach ($p in @($pgdata, $logs)) {
        Invoke-Icacls @($p, '/grant', "*${InstallerSid}:(OI)(CI)M")
    }
    Write-Log "ACLs: temporary Modify on pgdata + logs for the installing account ($InstallerSid) during initdb/bootstrap"
}

# Best-effort (runs from a finally): a failure here leaves only the
# installing ADMIN account with access, never a non-admin, so it warns
# instead of masking the error that got us here.
function Revoke-InstallerPgAccess {
    if (-not $script:InstallerPgGrant) { return }
    try {
        foreach ($p in @($pgdata, $logs)) {
            if (Test-Path -LiteralPath $p) { Invoke-Icacls @($p, '/remove:g', "*$InstallerSid") }
        }
        # Re-apply the tree ACL so everything initdb / the bootstrap postmaster
        # created is back to inherit-only SYSTEM + Administrators.
        Set-RestrictedTreeAcl -Path $dataRoot
        $script:InstallerPgGrant = $false
        Write-Log "ACLs: installing account's temporary access removed; $dataRoot is SYSTEM/Administrators only"
    } catch {
        Write-Log "WARN: could not remove the installing account's temporary access to ${pgdata} / ${logs}: $($_.Exception.Message)"
    }
}

function Write-Log {
    param([string]$Msg)
    Add-Content -Path "$logs\install.log" -Value "$(Get-Date -Format o)  $Msg"
    Write-Host $Msg
}

# The window is hidden, so the reason would be lost otherwise.
trap {
    Write-Log "FAILED: $($_.Exception.Message.Trim()) (line $($_.InvocationInfo.ScriptLineNumber))"
    exit 1
}

# Setup has done this before it copied the files. Here it is for a run by hand:
# WinSW.exe can't be copied over a service program that is running.
& "$InstallDir\stop-onscreen.ps1" -InstallDir $InstallDir
if ($LASTEXITCODE -ne 0) { throw "OnScreen is still running" }

# Applied on every run, so upgrades of older installs are fixed too.
Set-RestrictedTreeAcl -Path $dataRoot
Set-RestrictedTreeAcl -Path $InstallDir -UsersReadExecute
# Also one that somebody has renamed: the message further down says to.
Get-ChildItem -LiteralPath $InstallDir -Filter '*.env*' -File -Force | ForEach-Object { Protect-SecretFile $_.FullName }
Write-Log "ACLs: $dataRoot and $InstallDir restricted (SYSTEM/Administrators; Users read-only on the install dir)"

# The scheduled database backup's default output_dir, "/var/backups/onscreen"
# (seeded on fresh installs), resolves against the service's working
# directory ({app}) to <install drive>\var\backups\onscreen. Pre-create it with
# the restricted ACL: made on demand by the server it would inherit the drive
# root's "Users: read", and a dump is the whole database.
$backupDir = Join-Path (Split-Path -Qualifier $InstallDir) 'var\backups\onscreen'
New-Item -ItemType Directory -Path $backupDir -Force | Out-Null
Set-RestrictedTreeAcl -Path $backupDir
Write-Log "ACLs: $backupDir (scheduled backups) restricted to SYSTEM/Administrators"

# Random password / secret. PostgreSQL needs an ASCII-printable password
# without URL-special chars (we put it in DATABASE_URL); SECRET_KEY needs
# 32+ bytes of entropy. Use base64-of-random-bytes for both, stripped of
# +/= to keep the URL shape simple.
function New-Secret {
    param([int]$Bytes = 24)
    $b = New-Object byte[] $Bytes
    [System.Security.Cryptography.RandomNumberGenerator]::Create().GetBytes($b)
    [Convert]::ToBase64String($b) -replace '[+/=]',''
}

# A value from .env, in every form Set-ServiceEnv takes.
function Get-EnvValue {
    param([string]$Name)
    $value = ''
    Get-Content $envFile | ForEach-Object {
        if ($_ -match ('^\s*(?:export\s+)?' + $Name + '\s*=\s*["'']?(.*?)["'']?\s*$')) { $value = $Matches[1] }
    }
    $value
}

# What follows the login in an address of the bundled cluster's database. With
# any other, the administrator has pointed .env at another server.
$OwnDatabase = '@(?:localhost|127\.0\.0\.1|\[::1\])(?::5432)?/onscreen(?=[?\s"'']|$)'

# The login .env has for the bundled cluster ("role:password", as it is written
# there), or nothing.
function Get-OwnDbLogin {
    if ((Test-Path $envFile) -and (Get-EnvValue 'DATABASE_URL') -match "^postgres(?:ql)?://([^@/]+)$OwnDatabase") { $Matches[1] }
}

# Put the login of a new cluster into the .env of an earlier install, also into
# a DATABASE_RO_URL. All else stays as it is, above all SECRET_KEY: without it,
# the keys and passwords stored in a backup of the old database can't be read.
function Set-OwnDbLogin {
    param([string]$Login)
    $before = Get-OwnDbLogin
    if (-not $before) { return }
    # Without a byte order mark: Latin-1, which gives every byte back as it was.
    $reader = New-Object System.IO.StreamReader($envFile, [System.Text.Encoding]::GetEncoding(28591), $true)
    $text = $reader.ReadToEnd()
    $encoding = $reader.CurrentEncoding
    $reader.Close()
    $address = '(?im)^([ \t]*(?:export[ \t]+)?DATABASE_(?:RO_)?URL[ \t]*=[ \t]*["'']?postgres(?:ql)?://)[^@/\s]+' + "(?=$OwnDatabase)"
    # A script block: a replacement string would expand a "$" in the password.
    $new = [regex]::Replace($text, $address, { param($m) $m.Groups[1].Value + $Login })
    if ($new -cne $text) {
        [System.IO.File]::WriteAllText($envFile, $new, $encoding)
        Write-Log ".env: signs in with the role onscreen now (before: $($before -replace ':.*')). A remote worker that was set up with the old address needs the new one."
    }
}

# Rewrite a WinSW service XML's <env/> block from the .env file (plus a PATH
# entry that puts the bundled ffmpeg first), then expand {app}/{userpf}
# placeholders. Shared by the OnScreen server and the worker service.
function Set-ServiceEnv {
    param([string]$XmlName)
    $xmlPath = "$InstallDir\$XmlName"
    $xml = Get-Content $xmlPath -Raw
    # PATH includes the bundled ffmpeg AND pgsql\bin. The latter is what
    # makes the backup / restore endpoints work out-of-box on Windows -
    # dbtools.Find also resolves them via the install layout, but having
    # them on PATH keeps psql / pg_isready usable for ad-hoc maintenance.
    $envLines = @('  <env name="PATH" value="{app}\ffmpeg;{app}\pgsql\bin;%PATH%"/>'.Replace('{app}', $InstallDir))
    Get-Content $envFile | ForEach-Object {
        if ($_ -match '^\s*(?:export\s+)?(\w+)\s*=\s*["'']?(.*?)["'']?\s*$') {
            $key = $Matches[1]; $val = $Matches[2]
            if ($key -and $key -notmatch '^\s*#' -and $key -ne "PATH") {
                $val = $val -replace '&','&amp;' -replace '<','&lt;' -replace '>','&gt;' -replace '"','&quot;'
                $envLines += "  <env name=`"$key`" value=`"$val`"/>"
            }
        }
    }
    $xml = $xml -replace '(?ms)\s*<env\s[^/]*/>', ''
    $envBlock = ($envLines -join "`n")
    $xml = $xml -replace '</service>', "`n$envBlock`n</service>"
    $xml = $xml -replace '\{app\}', $InstallDir
    $xml = $xml -replace '\{userpf\}', $env:ProgramData
    Set-Content -Path $xmlPath -Value $xml -Encoding utf8
}

function Register-WinswService {
    param([string]$XmlName)
    # WinSW locates its config by matching the running exe's own base name
    # (service-worker.exe -> service-worker.xml in the same dir), NOT by a path
    # argument. So copy WinSW.exe to a per-service name and invoke that - passing
    # the XML path fails with "Unable to locate WinSW.[xml|yml]".
    $base = [System.IO.Path]::GetFileNameWithoutExtension($XmlName)
    $svcExe = "$InstallDir\$base.exe"
    Copy-Item "$InstallDir\WinSW.exe" $svcExe -Force
    # Tear down any prior registration first so a reinstall/upgrade re-applies
    # cleanly - WinSW `install` errors if the service already exists, and the
    # MSI doesn't run preuninstall on an in-place upgrade. Best-effort: a fresh
    # install has nothing to stop/uninstall, and uninstall reads the service id
    # from the (already env-injected) XML so it targets the right service even
    # if a prior run registered it via a different exe name. Relax the Stop
    # preference here: on a fresh install these write to stderr, which under
    # ErrorActionPreference=Stop would otherwise throw and abort the install.
    $prevEAP = $ErrorActionPreference
    $ErrorActionPreference = 'Continue'
    & $svcExe stop      2>&1 | ForEach-Object { Write-Log "  $_" }
    & $svcExe uninstall 2>&1 | ForEach-Object { Write-Log "  $_" }
    $ErrorActionPreference = $prevEAP
    Write-Log "Registering service from $XmlName (via $base.exe)"
    & $svcExe install 2>&1 | ForEach-Object { Write-Log "  $_" }
    if ($LASTEXITCODE -ne 0) { throw "$XmlName install failed (exit $LASTEXITCODE)" }
    & $svcExe start 2>&1 | ForEach-Object { Write-Log "  $_" }
    if ($LASTEXITCODE -ne 0) { throw "$XmlName start failed (exit $LASTEXITCODE)" }
}

# Postgres refuses to start with administrator rights, and LocalSystem, the
# account of the other two services, has them. So it runs as Network Service, an
# ordinary account that gets its rights to the database here, and pg_ctl
# registers it: both as in PostgreSQL's own Windows installer.
function Register-PostgresService {
    $name = 'OnScreenPostgres'
    Invoke-Icacls @($pgdata, '/grant', "${SidNetworkService}:(OI)(CI)M")

    # An earlier registration. Before v3.3 it was WinSW's, and never worked.
    if (Get-Service -Name $name -ErrorAction SilentlyContinue) {
        & sc.exe delete $name | ForEach-Object { Write-Log "  $_" }
        for ($i = 0; $i -lt 20 -and (Get-Service -Name $name -ErrorAction SilentlyContinue); $i++) { Start-Sleep -Milliseconds 500 }
    }

    # Its messages go to the event log. (Not to log files: a service would lose
    # the very ones that say why it can't start, PostgreSQL bug 18400.) Everybody
    # on the PC can read them there, so only those about the server itself, and
    # not the text of a query that was cut off. Two rare ones still quote
    # something: after a crash, the query that was running, and when the database
    # is stopped during a restore, the row it was at.
    $options = "-c event_source=$name -c log_min_messages=log -c log_min_error_statement=panic -c log_checkpoints=off"
    # Or Event Viewer says above each of them that the component isn't installed.
    New-EventLog -LogName Application -Source $name -ErrorAction SilentlyContinue
    Write-Log "Registering service $name (via pg_ctl, as Network Service)"
    $ErrorActionPreference = 'Continue'   # judge by the exit code, not by stderr text
    # -w: the service counts as started once it takes connections, and OnScreen
    # waits for that. After a power cut it has to recover first: up to 10 minutes.
    & "$InstallDir\pgsql\bin\pg_ctl.exe" register -N $name -U 'NT AUTHORITY\NetworkService' -D $pgdata -S auto -w -t 600 -e $name -o $options 2>&1 |
        ForEach-Object { Write-Log "  pg_ctl: $_" }
    $ErrorActionPreference = 'Stop'
    if ($LASTEXITCODE -ne 0) { throw "registering the service $name failed (exit $LASTEXITCODE)" }
    Set-Service -Name $name -DisplayName 'OnScreen - PostgreSQL' -Description 'PostgreSQL database for the OnScreen media server (auto-managed; do not stop directly).'
    $begin = Get-Date
    try {
        Start-Service -Name $name
    } catch {
        # The event log says why. Its times are cut to whole seconds.
        Get-EventLog -LogName Application -Source $name -After $begin.AddSeconds(-1) -ErrorAction SilentlyContinue | Sort-Object Index |
            ForEach-Object { Write-Log "  postgres: $($_.ReplacementStrings -join ' ' -replace '\s+', ' ')" }
        throw
    }
}

# Register the worker as an onlogon INTERACTIVE scheduled task - NOT a Windows
# service. A service runs in session 0 with no access to the GPU, so NVENC/QSV
# probing fails and the worker crashes immediately (the historical "Event 7023"
# on the OnScreenWorker service). Running in the install user's interactive
# session keeps the same GPU path the manual `worker.exe` cmd run uses, which
# is the only thing that ever actually worked on Windows.
function Register-WorkerTask {
    $launcher = "$InstallDir\run-worker.ps1"
    # Launcher: load .env into the process env (values stay in-process - never
    # echoed to a command line or a service config), then exec worker.exe with
    # output appended to the same console log the old WinSW setup wrote to.
    # Single-quoted here-string keeps the script literal; placeholders substituted below.
    $launcherTpl = @'
Set-Location '__INSTALLDIR__'
foreach ($line in Get-Content '__ENVFILE__') {
  $t = $line.Trim()
  if (-not $t -or $t.StartsWith('#')) { continue }
  if ($t.StartsWith('export ')) { $t = $t.Substring(7).Trim() }
  $i = $t.IndexOf('='); if ($i -lt 1) { continue }
  [Environment]::SetEnvironmentVariable($t.Substring(0,$i).Trim(), $t.Substring($i+1).Trim().Trim('"'), 'Process')
}
& '__INSTALLDIR__\worker.exe' *>> '__INSTALLDIR__\worker-console.log'
'@
    ($launcherTpl -replace '__INSTALLDIR__', $InstallDir -replace '__ENVFILE__', $envFile) |
        Set-Content -Encoding utf8 $launcher

    # If an earlier (broken) install left a WinSW worker service, tear it down so
    # it doesn't fight the new task for the same WORKER_ADDR port on next boot.
    $svcExe = "$InstallDir\service-worker.exe"
    if (Test-Path $svcExe) {
        $prevEAP = $ErrorActionPreference; $ErrorActionPreference = 'Continue'
        try {
            & $svcExe stop      2>&1 | ForEach-Object { Write-Log "  legacy-svc: $_" }
            & $svcExe uninstall 2>&1 | ForEach-Object { Write-Log "  legacy-svc: $_" }
        } catch {
            Write-Log "  legacy-svc: $($_.Exception.Message)"   # nothing needs that program any more
        }
        $ErrorActionPreference = $prevEAP
    }

    $user     = "$env:USERDOMAIN\$env:USERNAME"
    $taskName = 'OnScreenWorker'
    # Replace any prior task so reinstalls re-apply cleanly.
    Unregister-ScheduledTask -TaskName $taskName -Confirm:$false -ErrorAction SilentlyContinue

    # Avoid backtick line-continuations (a trailing space silently breaks them).
    # The Argument is the powershell launcher invocation with the quoted -File path.
    $arg       = '-NoProfile -ExecutionPolicy Bypass -WindowStyle Hidden -File "' + $launcher + '"'
    $action    = New-ScheduledTaskAction -Execute 'powershell.exe' -Argument $arg
    $trigger   = New-ScheduledTaskTrigger -AtLogOn -User $user
    # Interactive + Highest: runs in the user's logged-on session (GPU access)
    # with admin elevation (binds the segment port, writes to Program Files).
    $principal = New-ScheduledTaskPrincipal -UserId $user -LogonType Interactive -RunLevel Highest
    # Auto-restart so a transient primary outage doesn't strand the worker until
    # the next logon. ExecutionTimeLimit 0 = no kill on long uptime (it's a daemon).
    $settings  = New-ScheduledTaskSettingsSet -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries -StartWhenAvailable -RestartCount 99 -RestartInterval (New-TimeSpan -Minutes 1) -ExecutionTimeLimit (New-TimeSpan -Seconds 0)
    Register-ScheduledTask -TaskName $taskName -Action $action -Trigger $trigger -Principal $principal -Settings $settings -Force | Out-Null
    Start-ScheduledTask -TaskName $taskName
    Write-Log "Worker registered as scheduled task '$taskName' (onlogon, interactive, as $user) and started."
}

# A PC is a server or a worker, and its .env says how. "Worker only" would
# overwrite a server's and leave its services without one. "Full server" would
# run a second server on the database that the worker's names.
$workersEnv = (Test-Path $envFile) -and (Select-String -LiteralPath $envFile -SimpleMatch 'worker-only mode' -Quiet)
$chosen = if ($Mode -eq 'worker') { 'Worker only' } else { 'Full server' }
$setUpAs = if ($workersEnv) { 'Worker only' } elseif ((Test-Path $envFile) -and (Get-Service OnScreen -ErrorAction SilentlyContinue)) { 'Full server' } else { $chosen }
if ($setUpAs -ne $chosen) {
    $rename = if ($workersEnv) { "rename $envFile to .env.old, " }
    throw "this PC is set up as '$setUpAs'. Run Setup again and choose that. To change it, uninstall OnScreen, ${rename}and install it again"
}

# ------------------------------- WORKER MODE -------------------------------
if ($Mode -eq "worker") {
    Write-Log "Worker-only install."
    if (-not (Test-Path $WorkerConfig)) { throw "worker config file not found: $WorkerConfig" }

    # Parse the KEY=VALUE lines the installer wizard wrote.
    $cfg = @{}
    Get-Content $WorkerConfig | ForEach-Object {
        if ($_ -match '^\s*(\w+)\s*=\s*(.*)$') { $cfg[$Matches[1]] = $Matches[2].Trim() }
    }
    foreach ($k in @("DATABASE_URL", "VALKEY_URL", "SECRET_KEY", "WORKER_ADDR")) {
        if (-not $cfg.ContainsKey($k) -or -not $cfg[$k]) { throw "worker config missing $k" }
    }

    # Left over from a server that was uninstalled: for when it comes back.
    if ((Test-Path $envFile) -and -not $workersEnv) {
        if (Test-Path $envCopy) { Move-Item -LiteralPath $envCopy "$envCopy.old" -Force }
        Copy-Item -LiteralPath $envFile $envCopy
        Write-Log "this PC was a server: its .env is kept as $envCopy"
    }

    # Write .env - the worker connects to the PRIMARY's shared DB + Valkey.
    # No local Postgres/Redis is initialised or started.
    @"
# Auto-generated by OnScreen installer (worker-only mode). Points at the
# primary OnScreen server's shared database + Valkey over the network.
# SECRET_KEY must match the primary's exactly.
DATABASE_URL="$($cfg.DATABASE_URL)"
VALKEY_URL="$($cfg.VALKEY_URL)"
SECRET_KEY="$($cfg.SECRET_KEY)"
WORKER_ADDR="$($cfg.WORKER_ADDR)"
LOG_LEVEL="info"
"@ | Set-Content -Encoding utf8 $envFile
    # Holds the primary's DB DSN + SECRET_KEY: SYSTEM/Administrators only, plus
    # read for the account the OnScreenWorker task runs as.
    Protect-SecretFile $envFile "$env:USERDOMAIN\$env:USERNAME"
    Write-Log "worker .env written (worker_addr=$($cfg.WORKER_ADDR))"

    # Open the worker's segment port (the WORKER_ADDR port) inbound so the
    # primary can pull transcoded segments from this node - without it the
    # worker registers and looks healthy but playback from it stalls.
    # Scoped to the local subnet (where the primary lives).
    $workerPort = ($cfg.WORKER_ADDR -split ':')[-1]
    if ($workerPort -notmatch '^\d+$') { $workerPort = '7073' }
    $fwName = 'OnScreen Worker (segments)'
    if (Get-NetFirewallRule -DisplayName $fwName -ErrorAction SilentlyContinue) {
        Write-Log "firewall rule '$fwName' already exists"
    } else {
        New-NetFirewallRule -DisplayName $fwName -Direction Inbound -Protocol TCP -LocalPort $workerPort -Action Allow -RemoteAddress LocalSubnet | Out-Null
        Write-Log "firewall: opened inbound tcp/$workerPort (LocalSubnet) for segment fetches"
    }

    Register-WorkerTask
    Write-Log "Worker registered + started. It joins the primary's fleet once it connects; check Settings -> Transcode on the primary."
    return
}

# -------------------------------- FULL MODE --------------------------------

if (-not (Test-Path $envFile)) {
    # If this PC was a worker: that one would use the server's .env from now on,
    # and nobody could play what it converts.
    Unregister-ScheduledTask -TaskName 'OnScreenWorker' -Confirm:$false -ErrorAction SilentlyContinue
    if (Test-Path $envCopy) {
        Copy-Item -LiteralPath $envCopy $envFile
        Protect-SecretFile $envFile
        Write-Log ".env is missing; using the copy $envCopy"
    }
}

# Nothing of ours is running now, so whoever listens on the database's port is
# another program, most likely another PostgreSQL. Ours mustn't start beside it:
# Windows can allow that, and then ours gets what is meant for the other one.
$portUser = Get-NetTCPConnection -LocalPort 5432 -State Listen -ErrorAction SilentlyContinue |
    Where-Object { $_.LocalAddress -in '0.0.0.0', '::', '127.0.0.1', '::1' } | Select-Object -First 1 |
    ForEach-Object { (Get-Process -Id $_.OwningProcess -ErrorAction SilentlyContinue).Name }
$portNote = if ($portUser) { " Another program uses port 5432: $portUser." }

# Does .env name OnScreen's own database, or one that its owner has set up? An
# address elsewhere is the owner's. For port 5432 of this PC, Windows knows which
# one OnScreen works with: ours if its service depends on it, except up to v3.2,
# where ours ran as LocalSystem and never got going. The other one is never used
# instead, not even if it is the only one that runs, or people would find an empty
# or an old library. After an uninstall, it is whichever has the port.
$otherDb = $false
if ((Test-Path $envFile) -and (Get-EnvValue 'DATABASE_URL') -match '^postgres(?:ql)?://(.*)') {
    $portHere = $Matches[1] -match '@(?:localhost|127\.0\.0\.1|\[::1\])(?::5432)?(?:[/?]|$)'
    $services = 'HKLM:\SYSTEM\CurrentControlSet\Services'
    $server = Get-ItemProperty "$services\OnScreen" -ErrorAction SilentlyContinue
    $ours = Get-ItemProperty "$services\OnScreenPostgres" -ErrorAction SilentlyContinue
    # Ours alone: a first install that stopped before the end.
    $usesOurs = $ours.ObjectName -ne 'LocalSystem' -and $(if ($server) { $server.DependOnService -contains 'OnScreenPostgres' } else { $ours })
    $otherDb = -not $portHere -or (-not $usesOurs -and ($portUser -or $server))
}
# Ways out of what this script can't decide, for the messages below. A database
# whose password is lost is, up to v3.2, also left by an install that never worked.
$copyNote = if (Test-Path $envCopy) { " (Setup's copy is $envCopy)" }
$lostPassword = "If OnScreen has worked as a server on this PC, its library is in that database: put the old .env back$copyNote. If it never has, uninstall it, answer Yes to deleting its data, and install it again"
$ownersNext = "uninstall OnScreen, keep the data, and install it again while that PostgreSQL is running"

if ($otherDb) {
    Write-Log "Using the database that .env names, not OnScreen's own.$portNote"
} elseif ($portUser) {
    $hint = if ($portHere) { " If that is the PostgreSQL that OnScreen should use, $ownersNext." }
    throw "OnScreen's database needs port 5432.$portNote$hint"
}

# Steps 1 + 2 run initdb / a pg_ctl-started postmaster, i.e. under the
# restricted token that needs the temporary installer grant (see
# Grant-InstallerPgAccess). The finally takes that grant away again whether
# or not they succeed. Upgrades skip both steps and never grant anything.
try {
    # -- 1. Initialize Postgres cluster (idempotent - skip if a previous install
    #       already initdb'd, so a repair doesn't lose data). --
    $pgInitMarker = "$pgdata\PG_VERSION"
    if ($otherDb) {
        Write-Log "Postgres: not needed"
    } elseif (-not (Test-Path $pgInitMarker)) {
        Write-Log "Postgres: initdb $pgdata"
        if (Test-Path $pgdata) { Remove-Item -Recurse -Force $pgdata }
        # Left over from an earlier cluster, it would skip step 2.
        Remove-Item -Force "$dataRoot\.db-bootstrapped" -ErrorAction SilentlyContinue
        New-Item -ItemType Directory -Path $pgdata -Force | Out-Null
        # After (re)creating pgdata: the grant must sit on this directory.
        Grant-InstallerPgAccess

        $pgPassword = New-Secret 24
        $pwFile = Join-Path $env:TEMP "onscreen-pg-pw.txt"
        [System.IO.File]::WriteAllText($pwFile, $pgPassword, [System.Text.Encoding]::ASCII)
        [System.IO.File]::WriteAllText($pgAdminFile, $pgPassword, [System.Text.Encoding]::ASCII)
        Protect-SecretFile $pgAdminFile

        $initdb = "$InstallDir\pgsql\bin\initdb.exe"
        # --auth=scram-sha-256: initdb's default method is "trust", which let ANY
        # local process connect as the postgres superuser with no password (and
        # from there run OS commands via COPY ... TO PROGRAM as the service
        # account). Require the generated password for every connection instead.
        # Judge by the exit code: a warning goes to stderr as well, and would end
        # the script here. In v2.2 to v2.4, one did so on every PC.
        $ErrorActionPreference = 'Continue'
        & $initdb -D $pgdata -U postgres --pwfile $pwFile --auth=scram-sha-256 -E UTF8 --locale=C 2>&1 |
            ForEach-Object { Write-Log "  initdb: $_" }
        $ErrorActionPreference = 'Stop'
        if ($LASTEXITCODE -ne 0) { throw "initdb failed (exit $LASTEXITCODE)" }
        Remove-Item -Force $pwFile

        $confPath = "$pgdata\postgresql.conf"
        (Get-Content $confPath) -replace "^#?\s*port\s*=.*", "port = 5432" |
            Set-Content -Encoding ASCII $confPath
    } else {
        Write-Log "Postgres: cluster already initialised; skipping initdb"
        if (Test-Path $envFile) {
            if ((Get-EnvValue 'DATABASE_URL') -match '^postgres(?:ql)?://([^:@/]+):([^@]+)@') {
                $dbRole = [uri]::UnescapeDataString($Matches[1])
                $dbPassword = [uri]::UnescapeDataString($Matches[2])
            }
        }
        # Needed only to finish an install that stopped before step 2 did.
        if (Test-Path $pgAdminFile) {
            $pgPassword = [System.IO.File]::ReadAllText($pgAdminFile).Trim()
        } elseif ($dbRole -eq 'postgres') {
            $pgPassword = $dbPassword
        }
        $bootstrapped = Test-Path "$dataRoot\.db-bootstrapped"
        if (($bootstrapped -and -not $dbPassword) -or (-not $bootstrapped -and -not $pgPassword)) {
            throw "there is a database of an earlier install in $pgdata, but its password isn't in $envFile. $lostPassword"
        }
    }

    # -- 1b. Upgrade: clusters created by older installers use pg_hba "trust"
    #        (initdb's default), i.e. no password check for any local process.
    #        Switch those lines to scram-sha-256. The postgres role's password was
    #        set from --pwfile at initdb and stored as SCRAM (PG >= 14 default), so
    #        the DATABASE_URL in .env keeps working. Verified after Postgres starts
    #        (step 6) and rolled back automatically if the password doesn't match.
    $pgHba = "$pgdata\pg_hba.conf"
    $pgHbaBackup = "$pgdata\pg_hba.conf.pre-scram"
    $pgHbaChanged = $false
    if (-not $otherDb -and (Test-Path $pgHba)) {
        $hbaLines = Get-Content $pgHba
        $trustRe = '^(\s*(?:local|host|hostssl|hostnossl|hostgssenc|hostnogssenc)\s.*\s)trust(\s*(?:#.*)?)$'
        if ($hbaLines | Where-Object { $_ -match $trustRe }) {
            Copy-Item $pgHba $pgHbaBackup -Force
            ($hbaLines | ForEach-Object { $_ -replace $trustRe, '${1}scram-sha-256${2}' }) |
                Set-Content -Encoding ASCII $pgHba
            $pgHbaChanged = $true
            Write-Log "Postgres: pg_hba.conf trust -> scram-sha-256 (backup: $pgHbaBackup)"
        }
    }

    # -- 2. Start Postgres briefly to create the onscreen role and database
    #       (fresh only). The role owns the database and is nothing more: as a
    #       superuser, an SQL injection or a crafted backup could run OS
    #       commands as the Postgres service account (COPY ... TO PROGRAM). --
    if (-not $otherDb -and -not (Test-Path "$dataRoot\.db-bootstrapped")) {
        # The postmaster (and the cmd.exe that opens -l's log file) run under
        # the restricted token: they need pgdata AND logs. No-op if step 1
        # already granted.
        Grant-InstallerPgAccess
        Write-Log "Postgres: starting one-shot for bootstrap"
        $pgctl = "$InstallDir\pgsql\bin\pg_ctl.exe"
        # NOT "& pg_ctl ... start 2>&1 | ForEach-Object": the cmd.exe and
        # postmaster pg_ctl leaves running inherit that output pipe, so the
        # pipeline never sees EOF and the install hangs until Postgres stops.
        # Start pg_ctl with no pipe (it shares this script's hidden console) and
        # wait for pg_ctl alone; the server's own output goes to -l's log.
        $psi = New-Object System.Diagnostics.ProcessStartInfo
        $psi.FileName = $pgctl
        $psi.Arguments = "-D `"$pgdata`" -l `"$logs\pg-bootstrap.log`" -w start"
        $psi.UseShellExecute = $false
        $pgStart = [System.Diagnostics.Process]::Start($psi)
        $pgStart.WaitForExit()
        if ($pgStart.ExitCode -ne 0) { throw "pg_ctl start failed (exit $($pgStart.ExitCode)); see $logs\pg-bootstrap.log" }
        Write-Log "  pg_ctl start: server started"
        try {
            $env:PGPASSWORD = $pgPassword
            $psql = "$InstallDir\pgsql\bin\psql.exe"
            # With tables in it, the database is in use and only the marker is
            # gone: .env goes on using the role it has, which owns them.
            $inUse = & $psql -X -h localhost -U postgres -d postgres -tAc "SELECT 1 FROM pg_database WHERE datname = 'onscreen'"
            if ($inUse) { $inUse = & $psql -X -h localhost -U postgres -d onscreen -tAc "SELECT to_regclass('goose_db_version')" }
            if ($LASTEXITCODE -ne 0) { throw "looking for the onscreen database failed (exit $LASTEXITCODE)" }
            $newDatabase = -not $inUse
            if ($newDatabase -or -not (Test-Path $envFile)) {
                # .env already there (a reinstall after the data was deleted): the
                # role gets the password it has, so that a v3.3 address stays right
                # wherever else it is used, such as on remote workers. Except for
                # one that isn't plain ASCII, which psql would garble.
                $dbRole = 'onscreen'
                $written = [string]([string](Get-OwnDbLogin) -split ':', 2)[1]
                $dbPassword = [uri]::UnescapeDataString($written)
                if ($dbPassword -notmatch '^[\x21-\x7E]+$') { $dbPassword = $written = New-Secret 24 }
                # The password goes through the environment (\getenv), not argv, and
                # statement logging is off for it. Every step can be repeated.
                $env:ONSCREEN_DB_PASSWORD = $dbPassword
                $bootstrapSql = "$dataRoot\bootstrap.sql"
                [System.IO.File]::WriteAllText($bootstrapSql, @'
\getenv pw ONSCREEN_DB_PASSWORD
SET log_statement = 'none';
SET log_min_duration_statement = -1;
SET log_min_error_statement = 'panic';
SELECT 'CREATE ROLE onscreen' WHERE NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'onscreen') \gexec
ALTER ROLE onscreen LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS PASSWORD :'pw';
SELECT 'CREATE DATABASE onscreen OWNER onscreen' WHERE NOT EXISTS (SELECT 1 FROM pg_database WHERE datname = 'onscreen') \gexec
ALTER DATABASE onscreen OWNER TO onscreen;
'@, [System.Text.Encoding]::ASCII)
                $prevEAP = $ErrorActionPreference
                $ErrorActionPreference = 'Continue'
                & $psql -X -q -h localhost -U postgres -v ON_ERROR_STOP=1 -f $bootstrapSql 2>&1 |
                    ForEach-Object { Write-Log "  psql: $_" }
                $psqlExit = $LASTEXITCODE
                $ErrorActionPreference = $prevEAP
                Remove-Item -Force $bootstrapSql
                if ($psqlExit -ne 0) { throw "creating the onscreen role and database failed (exit $psqlExit)" }
            }
        } finally {
            & $pgctl -D $pgdata -m fast -w stop 2>&1 |
                ForEach-Object { Write-Log "  pg_ctl stop: $_" }
            $env:PGPASSWORD = $null
            $env:ONSCREEN_DB_PASSWORD = $null
        }
    }
} finally {
    Revoke-InstallerPgAccess
}

# -- 3. Generate .env (fresh only). --
if (-not (Test-Path $envFile)) {
    $secretKey = New-Secret 32
    $pgUrl = "postgres://${dbRole}:$([uri]::EscapeDataString($dbPassword))@localhost:5432/onscreen?sslmode=disable"
    @"
# Auto-generated by OnScreen installer. Edit if you know what you're doing -
# DATABASE_URL's password is the bundled Postgres cluster's $dbRole role's;
# changing it here without rotating in the database will break startup.
DATABASE_URL="$pgUrl"
VALKEY_URL="redis://localhost:6379"
SECRET_KEY="$secretKey"
LOG_LEVEL="info"
"@ | Set-Content -Encoding utf8 $envFile
    Write-Log ".env written"
} else {
    if ($newDatabase) { Set-OwnDbLogin "onscreen:$written" }
    Write-Log ".env already present; preserved"
}
Protect-SecretFile $envFile
# Only now: an install that stopped before this does steps 2 and 3 again.
if (-not $otherDb -and -not (Test-Path "$dataRoot\.db-bootstrapped")) {
    New-Item -ItemType File -Path "$dataRoot\.db-bootstrapped" -Force | Out-Null
}

# -- 4. Inject .env into the OnScreen service XML; expand placeholders in the
#       Redis XML. --
Set-ServiceEnv "service-onscreen.xml"
# It waits for our database only if that is the one it uses.
$xmlPath = "$InstallDir\service-onscreen.xml"
$xml = (Get-Content $xmlPath -Raw) -replace '<depend>OnScreenPostgres</depend>\s*', ''
if (-not $otherDb) { $xml = $xml -replace '(?=<depend>)', "<depend>OnScreenPostgres</depend>`n  " }
Set-Content $xmlPath $xml -Encoding utf8
# The XML now carries every .env value (SECRET_KEY, DATABASE_URL) in <env/>.
Protect-SecretFile "$InstallDir\service-onscreen.xml"
# A legacy worker XML (pre-scheduled-task installs) may hold them too.
Protect-SecretFile "$InstallDir\service-worker.xml"
$redisXml = "$InstallDir\service-redis.xml"
(Get-Content $redisXml -Raw) `
    -replace '\{app\}', $InstallDir `
    -replace '\{userpf\}', $env:ProgramData `
    | Set-Content -Path $redisXml -Encoding utf8

# -- 5. Register Postgres + Redis (OnScreen depends on them). --
if (-not $otherDb) { Register-PostgresService }
Register-WinswService "service-redis.xml"

# -- 6. Apply database migrations BEFORE starting OnScreen. --
# The server does not auto-migrate - it only gates on schema version - so a
# fresh cluster has no schema and the server would crash-loop on its first DB
# query. Mirrors the Linux installer's migrate.sh / systemd ExecStartPre.

# Confirm the .env password actually authenticates now that trust is gone. If
# it doesn't (e.g. the role password was changed by hand without updating
# .env), restore the previous pg_hba.conf rather than leave the server unable
# to reach its database, and say so loudly.
if ($pgHbaChanged) {
    # psql reports an auth failure on stderr; under EAP=Stop (PS 5.1) that would
    # throw before the exit code is checked, so relax it for this probe.
    $prevEAP = $ErrorActionPreference
    $ErrorActionPreference = 'Continue'
    $env:PGPASSWORD = $dbPassword
    & "$InstallDir\pgsql\bin\psql.exe" -h localhost -U $dbRole -d onscreen -tAc "SELECT 1" 2>&1 | Out-Null
    $authOk = ($LASTEXITCODE -eq 0)
    $env:PGPASSWORD = $null
    if ($authOk) {
        Remove-Item -Force $pgHbaBackup -ErrorAction SilentlyContinue
        Write-Log "Postgres: password authentication verified"
    } else {
        Copy-Item $pgHbaBackup $pgHba -Force
        & "$InstallDir\pgsql\bin\pg_ctl.exe" reload -D $pgdata 2>&1 | ForEach-Object { Write-Log "  pg_ctl reload: $_" }
        Write-Log "WARNING: the password in $envFile does not authenticate as '$dbRole'; restored the old pg_hba.conf, which still uses TRUST (any local process can connect as superuser). Fix the password in .env, then change 'trust' to 'scram-sha-256' in $pgHba and restart the OnScreenPostgres service."
    }
    $ErrorActionPreference = $prevEAP
}

Write-Log "Applying database migrations..."
$env:DATABASE_URL = Get-EnvValue 'DATABASE_URL'
# goose logs every line (even success) to stderr, which Windows PowerShell 5.1
# turns into a terminating error under EAP=Stop - it aborted the install at the
# first "OK 00001_init.sql". Judge by the exit code instead.
$prevEAP = $ErrorActionPreference
$ErrorActionPreference = 'Continue'
$said = & "$InstallDir\server.exe" migrate 2>&1 | ForEach-Object { Write-Log "  migrate: $_"; "$_" }
$migrateExit = $LASTEXITCODE
$ErrorActionPreference = $prevEAP
$env:DATABASE_URL = $null
if ($migrateExit -ne 0) {
    $hint = ''
    if ($otherDb) {
        $hint = " Setup used the database that .env names, not OnScreen's own: is it running, and does it accept that login?"
        if ($portHere) { $hint += "$portNote If OnScreen isn't meant to use a PostgreSQL of yours, uninstall it, keep the data, and install it again while nothing else uses port 5432." }
    } elseif ("$said" -match '28P01') {   # PostgreSQL's code for a wrong login
        $hint = " The database in $pgdata doesn't accept the login in $envFile. $lostPassword. If the library is in a PostgreSQL of yours, $ownersNext."
    }
    throw "database migration failed (exit $migrateExit).$hint"
}
# Only now: its login has worked.
Copy-Item -LiteralPath $envFile $envCopy -Force

# -- 6b. Open the API/UI port to the LAN. Lets other devices reach the web UI
#       and, in a fleet, lets remote workers pull source media + transcoded
#       segments from this primary over HTTP (TranscodeJob.SourceURL). Scoped
#       to the local subnet; every request is still auth-gated.
#
#       Postgres (5432) and Valkey (6379) stay loopback-only by default -
#       exposing them to the LAN is what lets a worker JOIN the fleet, but it's
#       a deliberate admin decision (the worker needs the shared DATABASE_URL /
#       VALKEY_URL), not something a single-box install should do silently.
$fwServer = 'OnScreen Server (LAN)'
if (Get-NetFirewallRule -DisplayName $fwServer -ErrorAction SilentlyContinue) {
    Write-Log "firewall rule '$fwServer' already exists"
} else {
    New-NetFirewallRule -DisplayName $fwServer -Direction Inbound -Protocol TCP -LocalPort 7070 -Action Allow -RemoteAddress LocalSubnet | Out-Null
    Write-Log "firewall: opened inbound tcp/7070 (LocalSubnet) for UI + fleet source/segment fetches"
}

Register-WinswService "service-onscreen.xml"
# Not earlier: until now, OnScreen's registration may have depended on it.
if ($otherDb -and (Get-Service OnScreenPostgres -ErrorAction SilentlyContinue)) {
    & sc.exe delete OnScreenPostgres | ForEach-Object { Write-Log "  $_" }
}

Write-Log "All services up. Open http://localhost:7070 for setup."
Write-Log "To attach remote workers, also expose Postgres (5432) + Valkey (6379) to the LAN - see Settings -> Transcode on the primary."
