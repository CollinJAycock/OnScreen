// Prevents additional console window on Windows in release.
// Removing this would dump a black `cmd.exe` behind the app every
// launch, which looks broken even when nothing's actually wrong.
#![cfg_attr(not(debug_assertions), windows_subsystem = "windows")]

fn main() {
    // The uninstallers' credential cleanup (see CLEAR_CREDENTIALS_ARG):
    // no window, no single-instance hand-over, just the keychain.
    if onscreen_desktop_lib::is_clear_credentials_run(std::env::args()) {
        onscreen_desktop_lib::clear_stored_credentials();
        return;
    }
    onscreen_desktop_lib::run()
}
