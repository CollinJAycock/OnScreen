; OnScreen — Windows MSI-style installer (Inno Setup 6.x)
;
; Produces a single self-contained .exe that bundles:
;   - server.exe + worker.exe (the product; the devtoken dev tool is not shipped)
;   - ffmpeg.exe + ffprobe.exe (Gyan.dev full build)
;   - WinSW.exe (Windows Service wrapper)
;   - PostgreSQL 17 portable binaries
;   - Redis-for-Windows (tporadowski) — Memurai-equivalent, no eval timer
;
; Two install modes (selected on the wizard's mode page; postinstall.ps1 -Mode):
;
;   FULL (default, all-in-one box):
;     1. Wizard prompts for install location (default C:\Program Files\OnScreen)
;     2. Files extracted to install dir
;     3. postinstall.ps1 -Mode full runs:
;        - initdb new Postgres cluster in %ProgramData%\OnScreen\pgdata
;        - generates random Postgres password + SECRET_KEY
;        - creates `onscreen` database
;        - writes .env with DATABASE_URL / VALKEY_URL / SECRET_KEY
;        - registers + starts 3 Windows Services (Postgres, Redis, OnScreen)
;     4. Browser opens http://localhost:7070 for admin-account setup
;
;   An update is the same, over the old version: before step 2,
;   stop-onscreen.ps1 stops what is running (PrepareToInstall below), and step 3
;   keeps the data and starts the services again.
;
;   WORKER (join an existing primary's fleet, no local DB):
;     1. Wizard takes the primary's DATABASE_URL / VALKEY_URL / SECRET_KEY +
;        this node's WORKER_ADDR
;     2. postinstall.ps1 -Mode worker writes .env and opens the segment port
;     3. The worker is registered as an onlogon INTERACTIVE scheduled task
;        (OnScreenWorker) — NOT a Windows service. A service runs in session 0
;        with no GPU access, which makes NVENC/QSV probing fail at startup
;        (the historical Event 7023 on the OnScreenWorker service). The task
;        runs in the install user's logged-on session so the worker can reach
;        the GPU, and auto-restarts on failure
;
; Uninstall flow:
;   1. preuninstall.ps1 stops + unregisters the 3 Windows services and the
;      OnScreenWorker scheduled task (reverse-dependency order)
;   2. Inno Setup deletes program files
;   3. User is asked whether to delete the Postgres data dir + logs

#define MyAppName       "OnScreen Media Server"
#define MyAppShort      "OnScreen"
#define MyAppPublisher  "OnScreen"
#define MyAppURL        "https://github.com/onscreen/onscreen"
#define MyAppExeName    "server.exe"
#ifndef MyAppVersion
  #define MyAppVersion  "1.0.0"
#endif

[Setup]
AppId={{D6FCB7E2-2B5A-4E11-A9F7-OS-CR-INSTALLER}}
AppName={#MyAppName}
AppVersion={#MyAppVersion}
AppPublisher={#MyAppPublisher}
AppPublisherURL={#MyAppURL}
AppSupportURL={#MyAppURL}
AppUpdatesURL={#MyAppURL}
DefaultDirName={autopf}\{#MyAppShort}
DefaultGroupName={#MyAppShort}
DisableProgramGroupPage=yes
OutputBaseFilename=OnScreen-Setup-{#MyAppVersion}
OutputDir=..\..\dist
Compression=lzma2/max
SolidCompression=yes
WizardStyle=modern
PrivilegesRequired=admin
ArchitecturesInstallIn64BitMode=x64compatible
ArchitecturesAllowed=x64compatible
SetupLogging=yes
UninstallDisplayIcon={app}\{#MyAppExeName}
LicenseFile=..\..\LICENSE
DisableDirPage=auto
DisableReadyPage=no

[Languages]
Name: "english"; MessagesFile: "compiler:Default.isl"

[Tasks]
Name: "openbrowser"; Description: "Open OnScreen in a browser when install completes"; GroupDescription: "Post-install:"

[Files]
; First: Setup needs it before it installs anything, and has to unpack all that
; stands before it (SolidCompression).
Source: "stop-onscreen.ps1"; DestDir: "{app}"; Flags: ignoreversion

; Core OnScreen binaries — produced by the build script before ISCC runs.
Source: "stage\server.exe";    DestDir: "{app}"; Flags: ignoreversion
Source: "stage\worker.exe";    DestDir: "{app}"; Flags: ignoreversion
; devtoken.exe is deliberately NOT shipped: it mints admin tokens from
; SECRET_KEY and is a developer tool (cmd/devtoken), not part of the product.

; Service wrapper. OnScreen and Redis share the same .exe via separate
; XML configs — that's how WinSW v2 works (the .exe stem matches the .xml
; stem at runtime). postinstall.ps1 makes a copy for each service, with its
; own name; that is what binds them. Postgres has pg_ctl for that.
Source: "stage\WinSW.exe";     DestDir: "{app}"; Flags: ignoreversion

; Service XMLs — postinstall.ps1 substitutes {app}/{userpf} placeholders.
Source: "service-onscreen.xml"; DestDir: "{app}"; Flags: ignoreversion
Source: "service-redis.xml";    DestDir: "{app}"; Flags: ignoreversion
; Worker-only mode uses this instead of the two above.
Source: "service-worker.xml";   DestDir: "{app}"; Flags: ignoreversion

; Post/pre-install scripts.
Source: "postinstall.ps1";  DestDir: "{app}"; Flags: ignoreversion
Source: "preuninstall.ps1"; DestDir: "{app}"; Flags: ignoreversion

; Bundled deps. The build script extracts these into stage/ before ISCC
; compiles, so the installer carries them as plain files.
Source: "stage\ffmpeg\*"; DestDir: "{app}\ffmpeg"; Flags: ignoreversion recursesubdirs createallsubdirs
Source: "stage\pgsql\*";  DestDir: "{app}\pgsql";  Flags: ignoreversion recursesubdirs createallsubdirs
Source: "stage\redis\*";  DestDir: "{app}\redis";  Flags: ignoreversion recursesubdirs createallsubdirs

[InstallDelete]
; Upgrades: remove the devtoken.exe that earlier installers shipped (an admin
; token minting tool has no place on a production box).
Type: files; Name: "{app}\devtoken.exe"
; Before v3.3, Postgres was meant to run under WinSW as well.
Type: files; Name: "{app}\service-postgres.xml"
Type: files; Name: "{app}\service-postgres.exe"

[Dirs]
; Pre-create %ProgramData%\OnScreen. NO "Permissions: users-modify": that let
; any local user read the raw database files and edit postgresql.conf /
; pg_hba.conf (code execution as the service account at the next restart), and
; plant junctions in the logs dir that the LocalSystem services write/rotate.
; OnScreen and Redis run as LocalSystem, which already has full control here;
; postinstall.ps1 then restricts the whole tree to SYSTEM + Administrators
; (and strips the old grant from installs made by earlier versions), and gives
; Postgres's account the database's folder.
Name: "{commonappdata}\{#MyAppShort}"
Name: "{commonappdata}\{#MyAppShort}\pgdata"
Name: "{commonappdata}\{#MyAppShort}\logs"

[Icons]
Name: "{group}\Open {#MyAppShort}";  Filename: "http://localhost:7070"
Name: "{group}\OnScreen Logs";       Filename: "{commonappdata}\{#MyAppShort}\logs"
Name: "{group}\Uninstall {#MyAppName}"; Filename: "{uninstallexe}"

[Run]
; postinstall.ps1 isn't here but in CurStepChanged below: [Run] doesn't look at
; an exit code.
;
; Open browser if the user opted in (full server only — a worker has no UI).
Filename: "http://localhost:7070"; \
  Description: "Open OnScreen now"; \
  Flags: shellexec postinstall nowait skipifsilent; \
  Tasks: openbrowser; \
  Check: IsFullMode and IsSetUp

[UninstallRun]
Filename: "powershell.exe"; \
  Parameters: "-NoProfile -ExecutionPolicy Bypass -File ""{app}\preuninstall.ps1"" -InstallDir ""{app}"""; \
  RunOnceId: "OnScreenSvcTeardown"; \
  Flags: runhidden waituntilterminated

[UninstallDelete]
; The copies of WinSW.exe that postinstall.ps1 made.
Type: files; Name: "{app}\service-*.exe"
; Clean up logs ffmpeg/Postgres might've written into the install dir.
Type: filesandordirs; Name: "{app}\logs"

[Code]
var
  SetupTypePage: TInputOptionWizardPage;
  WorkerPage: TInputQueryWizardPage;
  // How stop-onscreen.ps1 was called. Empty again once all files are copied.
  StopParams: String;
  // There is an earlier version, and Setup has begun to replace its files.
  Updating, Copying: Boolean;
  // postinstall.ps1 failed: the files are there, but OnScreen may not run.
  SetUpFailed: Boolean;

// Worker-only is option index 1 on the setup-type page.
function IsWorkerMode(): Boolean;
begin
  Result := (SetupTypePage <> nil) and (SetupTypePage.SelectedValueIndex = 1);
end;

function IsFullMode(): Boolean;
begin
  Result := not IsWorkerMode();
end;

function IsSetUp(): Boolean;
begin
  Result := not SetUpFailed;
end;

function FailedText(): String;
begin
  Result := 'The files are copied, but OnScreen could not be set up. The last lines of this file say why:'#13#10#13#10 +
    ExpandConstant('{commonappdata}\{#MyAppShort}\logs\install.log') + #13#10#13#10 +
    'When that is solved, run Setup again. Your data is kept.';
end;

// Runs one of our scripts without a window and returns its exit code, or -1 if
// PowerShell didn't start.
function RunScript(const Script, Params: String): Integer;
var
  Code: Integer;
begin
  Log('Running ' + Script + ' ' + Params);
  if not Exec(ExpandConstant('{sys}\WindowsPowerShell\v1.0\powershell.exe'),
    '-NoProfile -ExecutionPolicy Bypass -File "' + Script + '" ' + Params,
    '', SW_HIDE, ewWaitUntilTerminated, Code) then
  begin
    Log('PowerShell did not start: ' + SysErrorMessage(Code));
    Code := -1;
  end;
  Log(Format('Exit code: %d', [Code]));
  Result := Code;
end;

// Windows can't replace a program that is running, so an update has to stop
// OnScreen first. Setup's own way of closing programs doesn't reach them: they
// belong to services, in another session. A message returned here is shown to
// the user, and Setup doesn't go on.
function PrepareToInstall(var NeedsRestart: Boolean): String;
var
  MessageFile: String;
  StillRunning: AnsiString;
begin
  Result := '';
  Updating := FileExists(ExpandConstant('{app}\server.exe'));
  ExtractTemporaryFile('stop-onscreen.ps1');
  MessageFile := ExpandConstant('{tmp}\still-running.txt');
  StopParams := '-InstallDir "' + ExpandConstant('{app}') + '" -StateFile "' + ExpandConstant('{tmp}\stopped.txt') + '"';
  // Any exit code but 0 and 2 means that the script itself failed. Setup goes on
  // then, and names the files that it can't replace.
  if RunScript(ExpandConstant('{tmp}\stop-onscreen.ps1'), StopParams + ' -MessageFile "' + MessageFile + '"') = 2 then
  begin
    if LoadStringFromFile(MessageFile, StillRunning) then
      Result := Trim(String(StillRunning))
    else
      Result := 'OnScreen is still running. Stop it, then run Setup again.';
  end;
end;

// Setup ends without having copied all files (cancelled, or an error). Before it
// copied any, what PrepareToInstall has stopped runs again. After that it can't:
// Setup doesn't put replaced files back, and the services' XML files are bare
// templates until postinstall.ps1 has filled them in.
procedure DeinitializeSetup();
begin
  if StopParams = '' then
    Exit;
  if not Copying then
    RunScript(ExpandConstant('{tmp}\stop-onscreen.ps1'), StopParams + ' -Restart')
  else if Updating then
    SuppressibleMsgBox('OnScreen is only partly updated, and doesn''t run now. Run Setup again and let it finish. Your data is kept.',
      mbError, MB_OK, IDOK);
end;

// Full server: initialise DB + register Postgres/Redis/OnScreen services.
// Worker only: write a .env pointing at the primary + register the worker task.
procedure CurStepChanged(CurStep: TSetupStep);
var
  Params: String;
begin
  if CurStep = ssInstall then
    Copying := True;
  if CurStep <> ssPostInstall then
    Exit;
  StopParams := ''; // postinstall.ps1 starts what it registers
  Params := '-InstallDir "' + ExpandConstant('{app}') + '"';
  if IsWorkerMode() then
  begin
    Params := Params + ' -Mode worker -WorkerConfig "' + ExpandConstant('{tmp}\onscreen-worker.conf') + '"';
    WizardForm.StatusLabel.Caption := 'Registering transcode worker...';
  end
  else
    WizardForm.StatusLabel.Caption := 'Initialising database and registering services...';
  WizardForm.FilenameLabel.Caption := '';
  if RunScript(ExpandConstant('{app}\postinstall.ps1'), Params) <> 0 then
  begin
    SetUpFailed := True;
    SuppressibleMsgBox(FailedText(), mbError, MB_OK, IDOK);
  end;
end;

procedure CurPageChanged(CurPageID: Integer);
begin
  if (CurPageID = wpFinished) and SetUpFailed then
  begin
    WizardForm.FinishedHeadingLabel.Caption := 'OnScreen isn''t set up yet';
    WizardForm.FinishedLabel.Caption := FailedText();
    WizardForm.FinishedLabel.Height := ScaleY(160); // it is made for a shorter text
  end;
end;

// For unattended installs. Setup itself uses 1 to 8.
function GetCustomSetupExitCode(): Integer;
begin
  Result := 0;
  if SetUpFailed then
    Result := 100;
end;

procedure InitializeUninstallProgressForm();
begin
  // Inno Setup will show its own "Removing files..." progress; we just
  // need to make sure the pre-uninstall hook (UninstallRun) ran.
end;

function InitializeUninstall(): Boolean;
begin
  Result := True;
end;

procedure CurUninstallStepChanged(CurUninstallStep: TUninstallStep);
var
  DataDir: string;
  Cleanup: Integer;
begin
  if CurUninstallStep = usPostUninstall then
  begin
    DataDir := ExpandConstant('{commonappdata}\OnScreen');
    // Without anybody to ask, the data stays. (Windows has "/SILENT" on record for
    // that, which doesn't suppress message boxes.)
    if DirExists(DataDir) and not UninstallSilent then
    begin
      Cleanup := MsgBox(
        'Remove the OnScreen database and logs?'#13#10#13#10 +
        DataDir + #13#10#13#10 +
        'Choose "No" to keep your library / settings for a future reinstall.',
        mbConfirmation, MB_YESNO or MB_DEFBUTTON2);
      if Cleanup = IDYES then
      begin
        DelTree(DataDir, True, True, True);
      end;
    end;
  end;
end;

procedure InitializeWizard();
begin
  // Setup-type chooser: full all-in-one server vs. a transcode worker that
  // joins an existing server's fleet.
  SetupTypePage := CreateInputOptionPage(wpSelectDir,
    'Setup Type', 'How should this machine run OnScreen?',
    'Pick an install type, then click Next.',
    True {exclusive radio}, False);
  SetupTypePage.Add('Full server  —  bundled database + media server (default; one machine)');
  SetupTypePage.Add('Worker only  —  transcode worker that joins an existing OnScreen server''s fleet');
  // A worker PC most likely stays one. (Not in a silent run, which can't fill in
  // the next page.)
  if FileExists(ExpandConstant('{sys}\Tasks\OnScreenWorker')) and not WizardSilent then
    SetupTypePage.SelectedValueIndex := 1
  else
    SetupTypePage.SelectedValueIndex := 0;

  // Worker connection details. Shown only when "Worker only" is selected.
  WorkerPage := CreateInputQueryPage(SetupTypePage.ID,
    'Worker Configuration', 'Connect this worker to the primary OnScreen server',
    'Enter the primary server''s shared connection details. The primary''s Postgres and Valkey must be reachable from this machine over the network, and SECRET_KEY must match the primary''s exactly.');
  WorkerPage.Add('Primary DATABASE_URL  (postgres://onscreen:PASS@HOST:5432/onscreen?sslmode=disable):', False);
  WorkerPage.Add('Primary VALKEY_URL  (redis://HOST:6379):', False);
  WorkerPage.Add('SECRET_KEY  (copy from the primary''s .env — must match):', False);
  WorkerPage.Add('This machine''s WORKER_ADDR  (host:port other nodes reach it on, e.g. 10.0.0.5:7073):', False);
  WorkerPage.Values[3] := ':7073';
end;

// Skip the worker-config page for a full-server install.
function ShouldSkipPage(PageID: Integer): Boolean;
begin
  Result := False;
  if (WorkerPage <> nil) and (PageID = WorkerPage.ID) then
    Result := IsFullMode();
end;

// Validate worker fields and stash them in a temp file that postinstall.ps1
// reads (keeps the SECRET_KEY / DSN off the command line).
function NextButtonClick(CurPageID: Integer): Boolean;
var
  conf: string;
begin
  Result := True;
  if (WorkerPage <> nil) and (CurPageID = WorkerPage.ID) then
  begin
    if (Trim(WorkerPage.Values[0]) = '') or (Trim(WorkerPage.Values[1]) = '') or
       (Trim(WorkerPage.Values[2]) = '') or (Trim(WorkerPage.Values[3]) = '') then
    begin
      MsgBox('All four fields are required for a worker install.', mbError, MB_OK);
      Result := False;
      Exit;
    end;
    conf :=
      'DATABASE_URL=' + Trim(WorkerPage.Values[0]) + #13#10 +
      'VALKEY_URL='   + Trim(WorkerPage.Values[1]) + #13#10 +
      'SECRET_KEY='   + Trim(WorkerPage.Values[2]) + #13#10 +
      'WORKER_ADDR='  + Trim(WorkerPage.Values[3]) + #13#10;
    if not SaveStringToFile(ExpandConstant('{tmp}\onscreen-worker.conf'), conf, False) then
    begin
      MsgBox('Could not write the temporary worker config file.', mbError, MB_OK);
      Result := False;
    end;
  end;
end;
