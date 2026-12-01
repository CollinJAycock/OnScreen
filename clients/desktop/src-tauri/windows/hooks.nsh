; Tauri NSIS installer hooks (tauri.conf.json: bundle.windows.nsis.installerHooks).
;
; A real uninstall deletes this user's OnScreen sign-in from Windows
; Credential Manager; before this, the 30-day refresh token outlived the app.
; The app does it itself (`onscreen-desktop.exe --clear-credentials`, the
; keychain code it signs out with), so it runs before the files are removed.
;
; Upgrades and reinstalls keep you signed in. Tauri's updater passes /UPDATE.
; A setup.exe run over an existing install uninstalls the old copy first
; (the default choice on its reinstall page) without /UPDATE, but it starts
; the uninstaller in place with `_?=<install dir>`. An uninstall you start
; yourself (Apps & Features, or uninstall.exe /S) never runs in place: NSIS
; copies the uninstaller to %TEMP% and runs the copy. So the credentials go
; only when the running uninstaller is outside the install directory.
!macro NSIS_HOOK_PREUNINSTALL
  ${If} $UpdateMode <> 1
    Push $R8
    Push $R9
    StrLen $R8 "$INSTDIR"
    StrCpy $R9 "$EXEPATH" $R8
    ${If} $R9 != "$INSTDIR"
      ExecWait '"$INSTDIR\${MAINBINARYNAME}.exe" --clear-credentials'
    ${EndIf}
    Pop $R9
    Pop $R8
  ${EndIf}
!macroend
