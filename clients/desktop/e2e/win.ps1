# Windows probes for the desktop end-to-end suite (desktop.e2e.mjs). Each
# command prints one line of JSON.
#
#   win.ps1 windows <pid>              top-level "OnScreen" windows of the process: [{visible, minimized}]
#   win.ps1 close <pid>                the window's close button (WM_CLOSE to the main window)
#   win.ps1 hotkeys                    whether each media key could be registered as a global hotkey
#   win.ps1 creds <service>            which of the app's three keychain entries exist
#   win.ps1 creds-delete <service>     deletes them (e2e services only: the name must contain "e2e")
#   win.ps1 smtc <aumidRegex> [toggle|next|status]
#                                      the app's Windows media session (what media keys and the
#                                      volume flyout drive): optionally press a button, then its state
param(
    [Parameter(Mandatory = $true, Position = 0)][string]$Command,
    [Parameter(Position = 1)][string]$Arg1,
    [Parameter(Position = 2)][string]$Arg2
)
$ErrorActionPreference = 'Stop'

Add-Type @"
using System; using System.Text; using System.Runtime.InteropServices; using System.Collections.Generic;
public static class E2EWin {
  public delegate bool EnumProc(IntPtr h, IntPtr l);
  [DllImport("user32.dll")] static extern bool EnumWindows(EnumProc cb, IntPtr l);
  [DllImport("user32.dll")] static extern uint GetWindowThreadProcessId(IntPtr h, out uint pid);
  [DllImport("user32.dll")] static extern bool IsWindowVisible(IntPtr h);
  [DllImport("user32.dll")] static extern bool IsIconic(IntPtr h);
  [DllImport("user32.dll", CharSet = CharSet.Unicode)] static extern int GetWindowText(IntPtr h, StringBuilder s, int n);
  [DllImport("user32.dll")] static extern bool RegisterHotKey(IntPtr h, int id, uint mods, uint vk);
  [DllImport("user32.dll")] static extern bool UnregisterHotKey(IntPtr h, int id);
  [DllImport("advapi32.dll", CharSet = CharSet.Unicode, SetLastError = true)] static extern bool CredReadW(string target, int type, int flags, out IntPtr cred);
  [DllImport("advapi32.dll")] static extern void CredFree(IntPtr cred);
  [DllImport("advapi32.dll", CharSet = CharSet.Unicode, SetLastError = true)] public static extern bool CredDeleteW(string target, int type, int flags);

  public static List<bool[]> Windows(uint want) {
    var r = new List<bool[]>();
    EnumWindows((h, l) => {
      uint pid; GetWindowThreadProcessId(h, out pid);
      if (pid == want) {
        var sb = new StringBuilder(256); GetWindowText(h, sb, 256);
        if (sb.ToString() == "OnScreen") r.Add(new[] { IsWindowVisible(h), IsIconic(h) });
      }
      return true;
    }, IntPtr.Zero);
    return r;
  }
  // True when nobody holds vk as a global hotkey (we could take it, then let go).
  public static bool HotkeyFree(uint vk) {
    int id = 0x4F00 + (int)vk;
    if (!RegisterHotKey(IntPtr.Zero, id, 0, vk)) return false;
    UnregisterHotKey(IntPtr.Zero, id);
    return true;
  }
  // keyring's Windows store: a generic credential named "<account>.<service>".
  public static bool CredExists(string target) {
    IntPtr p;
    if (!CredReadW(target, 1, 0, out p)) return false;
    CredFree(p);
    return true;
  }
}
"@

# -InputObject, not the pipeline: piping unrolls arrays (an empty one prints nothing).
function Out-Json($value) { ConvertTo-Json -InputObject $value -Compress -Depth 4 }

switch ($Command) {
    'windows' {
        $list = [E2EWin]::Windows([uint32]$Arg1) | ForEach-Object { @{ visible = $_[0]; minimized = $_[1] } }
        Out-Json @($list)
    }
    'close' {
        $p = Get-Process -Id ([int]$Arg1)
        Out-Json @{ sent = $p.CloseMainWindow() }
    }
    'hotkeys' {
        Out-Json ([ordered]@{
                playPause = [E2EWin]::HotkeyFree(0xB3)
                next      = [E2EWin]::HotkeyFree(0xB0)
                previous  = [E2EWin]::HotkeyFree(0xB1)
                stop      = [E2EWin]::HotkeyFree(0xB2)
            })
    }
    'creds' {
        $found = @('access_token', 'refresh_token', 'asset_token') | Where-Object { [E2EWin]::CredExists("$_.$Arg1") }
        Out-Json @{ count = @($found).Count; found = @($found) }
    }
    'creds-delete' {
        if ($Arg1 -notmatch 'e2e') { throw "refusing to delete credentials of a non-e2e service: $Arg1" }
        $deleted = @('access_token', 'refresh_token', 'asset_token') | Where-Object { [E2EWin]::CredDeleteW("$_.$Arg1", 1, 0) }
        Out-Json @{ deleted = @($deleted) }
    }
    'smtc' {
        Add-Type -AssemblyName System.Runtime.WindowsRuntime
        $asTask = ([System.WindowsRuntimeSystemExtensions].GetMethods() | Where-Object {
                $_.Name -eq 'AsTask' -and $_.GetParameters().Count -eq 1 -and
                $_.GetParameters()[0].ParameterType.Name -eq 'IAsyncOperation`1' })[0]
        function Await($op, [Type]$t) { $task = $asTask.MakeGenericMethod($t).Invoke($null, @($op)); [void]$task.Wait(5000); $task.Result }
        [void][Windows.Media.Control.GlobalSystemMediaTransportControlsSessionManager, Windows.Media.Control, ContentType = WindowsRuntime]
        $mgrType = [Windows.Media.Control.GlobalSystemMediaTransportControlsSessionManager]
        $mgr = Await ($mgrType::RequestAsync()) ($mgrType)
        # Windows names the session after the process's AppUserModelID: the
        # bundle identifier, or the exe name when none was set.
        $s = $mgr.GetSessions() | Where-Object { $_.SourceAppUserModelId -match $Arg1 } | Select-Object -First 1
        if (-not $s) { Out-Json @{ session = $false }; break }
        $sent = $null
        switch ($Arg2) {
            'toggle' { $sent = Await ($s.TryTogglePlayPauseAsync()) ([bool]) }
            'next' { $sent = Await ($s.TrySkipNextAsync()) ([bool]) }
        }
        $props = Await ($s.TryGetMediaPropertiesAsync()) ([Windows.Media.Control.GlobalSystemMediaTransportControlsSessionMediaProperties])
        Out-Json @{
            session = $true; aumid = $s.SourceAppUserModelId; sent = $sent
            title = $props.Title; status = "$($s.GetPlaybackInfo().PlaybackStatus)"
        }
    }
    default { throw "unknown command $Command" }
}
