; Tauri NSIS installer hooks (tauri.conf.json: bundle.windows.nsis.installerHooks).
;
; A real uninstall deletes this user's OnScreen sign-in from Windows
; Credential Manager; before this, the 30-day refresh token outlived the app.
; The app does it itself (`onscreen-desktop.exe --clear-credentials`, the
; keychain code it signs out with), so it runs before the files are removed.
; Skipped for the /UPDATE pass an upgrade runs, which keeps you signed in.
!macro NSIS_HOOK_PREUNINSTALL
  ${If} $UpdateMode <> 1
    ExecWait '"$INSTDIR\${MAINBINARYNAME}.exe" --clear-credentials'
  ${EndIf}
!macroend
