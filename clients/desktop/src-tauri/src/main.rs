// Prevents additional console window on Windows in release.
// Removing this would dump a black `cmd.exe` behind the app every
// launch, which looks broken even when nothing's actually wrong.
#![cfg_attr(not(debug_assertions), windows_subsystem = "windows")]

fn main() {
    // The uninstallers' credential cleanup (see CLEAR_CREDENTIALS_ARG):
    // no window, no single-instance hand-over, just the keychain.
    if std::env::args()
        .skip(1)
        .any(|a| a == onscreen_desktop_lib::CLEAR_CREDENTIALS_ARG)
    {
        onscreen_desktop_lib::clear_stored_credentials();
        return;
    }
    onscreen_desktop_lib::run()
}
