# Stops OnScreen, because Windows can't replace a program that is running.
#
# Setup runs this before it copies any file (PrepareToInstall in onscreen.iss),
# so that a new version can be installed over one that is in use. postinstall.ps1
# runs it too, for when somebody starts that one by hand.
#
#   -StateFile    gets the names of what was running, one per line
#   -MessageFile  gets a message for the user if something can't be stopped
#   -Restart      puts everything back (Setup was cancelled): starts what
#                 -StateFile names
#
# Exit code 0: none of the programs that Setup replaces is running any more.
# Exit code 2: one still is.
# Any other:   this script failed, and it can't say.

[CmdletBinding()]
param(
    [Parameter(Mandatory)]
    [string]$InstallDir,
    [string]$StateFile = "",
    [string]$MessageFile = "",
    [switch]$Restart
)

$ErrorActionPreference = "Stop"
$logs = "$env:ProgramData\OnScreen\logs"   # not there yet on a first install

# In this order: OnScreen needs the other two. The worker is a scheduled task;
# in early versions it was a service.
$services = @('OnScreen', 'OnScreenWorker', 'OnScreenRedis', 'OnScreenPostgres')
$workerTask = 'OnScreenWorker'

function Write-Log {
    param([string]$Msg)
    if (Test-Path -LiteralPath $logs) { Add-Content -Path "$logs\install.log" -Value "$(Get-Date -Format o)  $Msg" }
    Write-Host $Msg
}

function Save-Stopped {
    param([string]$Name)
    if ($StateFile) { Add-Content -LiteralPath $StateFile -Value $Name }
}

# Up to v3.2 the database's service ran as LocalSystem, which Postgres refuses.
# It never got going, and Windows starts it again every 30 seconds.
$old = Get-ItemProperty 'HKLM:\SYSTEM\CurrentControlSet\Services\OnScreenPostgres' -ErrorAction SilentlyContinue
$neverRan = $old.ObjectName -eq 'LocalSystem'

if ($Restart) {
    if ($neverRan) { & sc.exe config OnScreenPostgres start= auto | Out-Null }
    $stopped = @(if (Test-Path -LiteralPath $StateFile) { Get-Content -LiteralPath $StateFile })
    [array]::Reverse($stopped)
    foreach ($name in $stopped) {
        Write-Log "starting $name again"
        # Each on its own: one that doesn't start mustn't keep the others down.
        try {
            if ($name -eq 'task') { Start-ScheduledTask -TaskName $workerTask } else { Start-Service -Name $name }
        } catch {
            Write-Log "  $($_.Exception.Message)"
        }
    }
    return
}

# Not while Setup replaces its program. (OnScreen depends on that service, so it
# isn't deleted: Setup may be cancelled.)
if ($neverRan) { & sc.exe config OnScreenPostgres start= disabled | Out-Null }

foreach ($name in $services) {
    $service = Get-Service -Name $name -ErrorAction SilentlyContinue
    if (-not $service -or $service.Status -eq 'Stopped') { continue }
    Write-Log "stopping the service $name"
    Save-Stopped $name
    try {
        Stop-Service -InputObject $service -Force -NoWait
        # WinSW gives a program 30 s to end by itself, then ends it.
        $service.WaitForStatus('Stopped', [TimeSpan]::FromSeconds(60))
    } catch {
        Write-Log "  $($_.Exception.Message)"
    }
}
$task = Get-ScheduledTask -TaskName $workerTask -ErrorAction SilentlyContinue
if ($task -and $task.State -eq 'Running') {
    Write-Log "stopping the worker"
    Save-Stopped 'task'
    Stop-ScheduledTask -TaskName $workerTask
}

# A service's wrapper ends a moment after it has reported the service as stopped,
# and the worker's programs don't end with their task. Those have nothing to
# lose. The others do: they are given time.
# Other programs in the folder don't matter: the desktop app installs into the
# same one, and Setup itself may have been started from there.
$folder = $InstallDir.TrimEnd('\') + '\'
$ours = '^((server|worker|WinSW|service-[^\\]+)\.exe$|(ffmpeg|pgsql|redis)\\)'
$deadline = (Get-Date).AddSeconds(30)
while ($true) {
    $running = @(Get-CimInstance Win32_Process | Where-Object {
        $_.ExecutablePath -and $_.ExecutablePath.StartsWith($folder, [StringComparison]::OrdinalIgnoreCase) -and
            $_.ExecutablePath.Substring($folder.Length) -match $ours
    })
    if ($running.Count -eq 0) { exit 0 }
    if ((Get-Date) -gt $deadline) { break }
    $running | Where-Object { $_.Name -in 'worker.exe', 'ffmpeg.exe', 'ffprobe.exe' } |
        ForEach-Object { Stop-Process -Id $_.ProcessId -Force -ErrorAction SilentlyContinue }
    Start-Sleep -Milliseconds 500
}

$names = ($running | ForEach-Object { $_.Name } | Sort-Object -Unique) -join ', '
Write-Log "still running: $names"
if ($MessageFile) {
    Set-Content -LiteralPath $MessageFile -Encoding Ascii -Value ("OnScreen could not be stopped, and Windows can't replace a program " +
        "that is running: $names. End it in Task Manager, on the Details tab, or restart the computer. Then run Setup again.")
}
exit 2
