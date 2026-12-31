//! The box at home (home.rs) for the TV app that TV mode shows (tv_mode.rs).
//!
//! That page comes from the server itself, so there is one from the main
//! server and one from the box, each with a web storage of its own, and each
//! maybe of another version. The app keeps both sign-ins and gives a page its
//! own when it starts; the page says when it has renewed it. The Xbox shell
//! does the same in C# (clients/xbox/shell/Home.cs), and
//! clients/xbox/src/lib/home.ts is the page's side of both.
//!
//! The page gets no Tauri IPC. It keeps what it has to say in a queue and
//! navigates to onscreen-shell://home, which says nothing itself; then the app
//! collects the queue by running a line of script in the page, and answers the
//! same way. So no token is ever part of an address.
//!
//!   page -> app
//!     hello                      a page starts, and wants its sign-in
//!     tokens {pair, at}          it has renewed it
//!     look {pair, at, homes, device}  what the main server says about the box, and
//!                                what this one is called (for a shell that can't say)
//!     check {look}               the server gives no answer, or the network
//!                                changed (`look`: ask the main server as well)
//!     move                       it is ready to start over on the box
//!     idle                       the answer to "leave": nothing plays any more
//!     signedOut {rejected}       by the user, or by the server
//!   app -> page
//!     signIn {pair, at, out, keep, prove}   the answer to hello. `out`: signed
//!                                out meanwhile; `prove`: with what the page of
//!                                the box asks it for its proof
//!     ready {ready, keep}        whether the box can be used. `keep`: say when
//!                                the sign-in is renewed
//!     leave {gone}               back to the main server when nothing plays;
//!                                `gone`: because the box gives no answer
//!     stay                       the answer to "move" when it can't
//!
//! The two copies of a sign-in go by `at`, when it was made: the later one is
//! the one that still works.

use std::sync::Mutex;

use serde_json::{json, Value};

use crate::home::{Home, HomeAnswer, Look, SignIn, Slot, Vault};

/// Signed out on the main server while its page wasn't there: it has to be
/// told, or it would come back with a sign-in that is over.
const NOTE_OUT: &str = "tv_signed_out";

/// What to do about something the page said.
#[derive(Debug, Clone, PartialEq)]
pub enum Act {
    Say(Value),
    /// Load the TV app of this server, which was there a moment ago.
    Go(Slot),
    /// The desktop UI, which can say that no server is there.
    Local,
}

pub struct TvShell<V: Vault> {
    pub home: Home<V>,
    /// Whether the server at an address has a TV app to show.
    has_tv_app: fn(&str) -> bool,
    checking: Mutex<()>,
}

impl<V: Vault> TvShell<V> {
    pub fn new(home: Home<V>, has_tv_app: fn(&str) -> bool) -> Self {
        TvShell { home, has_tv_app, checking: Mutex::new(()) }
    }

    /// What the page's address says beside the server: that there is somebody
    /// to talk to about the box, whether a sign-in waits here, and the name of
    /// the box when it is the box's page.
    pub fn page_params(&self) -> Vec<(&'static str, String)> {
        let mut q = vec![("home", "1".to_string())];
        let vault = self.home.vault();
        let out = self.home.active() == Slot::Main && vault.note(NOTE_OUT).is_some();
        if out || vault.sign_in(self.home.active()).is_some() {
            q.push(("signin", "1".into()));
        }
        if let Some(name) = self.home.box_name() {
            q.push(("box", name));
        }
        q
    }

    /// These ask the servers, and can take a while; the others don't.
    pub fn takes_long(m: &Value) -> bool {
        m["op"] == "look" || m["op"] == "check"
    }

    /// Something the page of the active server said.
    pub fn handle(&self, m: &Value) -> Vec<Act> {
        let vault = self.home.vault();
        let slot = self.home.active();
        // The web view may write a whole number as 1.79e12.
        let said = || SignIn::from_pair(&m["pair"], m["at"].as_f64().unwrap_or(0.0) as u64);
        match m["op"].as_str().unwrap_or("") {
            "hello" => {
                let out = slot == Slot::Main && vault.note(NOTE_OUT).is_some();
                if out {
                    vault.set_note(NOTE_OUT, None);
                }
                let kept = vault.sign_in(slot);
                vec![Act::Say(json!({
                    "op": "signIn", "out": out, "keep": kept.is_some(),
                    "at": kept.as_ref().map(|k| k.at), "pair": kept.map(|k| k.to_pair()),
                    "prove": self.home.proof_for_page(),
                }))]
            }
            "tokens" => {
                if let Some(s) = said() {
                    // Nothing to keep the main server's for without a box: its page has it.
                    if slot == Slot::Main && self.home.known_box().is_none() {
                        vault.keep(Slot::Main, None);
                    } else {
                        self.home.keep(slot, &s);
                    }
                }
                vec![]
            }
            "look" if slot == Slot::Main => {
                let (Some(s), Ok(homes)) = (said(), serde_json::from_value::<Vec<HomeAnswer>>(m["homes"].clone())) else {
                    return vec![];
                };
                self.home.keep(Slot::Main, &s);
                let mut ready = self.home.look(homes).ready;
                if ready && !self.home.found_at().is_some_and(|at| (self.has_tv_app)(&at)) {
                    self.home.avoid_box();
                    ready = false;
                }
                if vault.sign_in(Slot::Box).is_none() {
                    // Not signed in there: the page goes on as if there was no box.
                    vault.keep(Slot::Main, None);
                    return vec![];
                }
                vec![Act::Say(json!({ "op": "ready", "ready": ready, "keep": true }))]
            }
            "check" => {
                // One at a time: whoever asks meanwhile gets the same answer.
                let Ok(_one) = self.checking.try_lock() else { return vec![] };
                // Both at once: when the box is gone, somebody is waiting.
                let (to, main) = std::thread::scope(|s| {
                    let main = s.spawn(|| slot == Slot::Box && self.home.main_answers());
                    (self.home.check(), main.join().unwrap_or(false))
                });
                match to {
                    Some(Slot::Box) => vec![Act::Say(json!({ "op": "ready", "ready": true, "keep": true }))],
                    // The page comes from the server: with neither of them there,
                    // the one that is on the screen is better than none.
                    Some(Slot::Main) if main => vec![Act::Say(json!({ "op": "leave", "gone": true }))],
                    _ => vec![],
                }
            }
            "move" => match self.home.change(Slot::Box) {
                Ok(()) => vec![Act::Go(Slot::Box)],
                Err(_) => vec![Act::Say(json!({ "op": "stay" }))],
            },
            "idle" => self.go_main(),
            "signedOut" if slot == Slot::Main => {
                self.home.sign_out();
                vec![]
            }
            "signedOut" if m["rejected"] == true => {
                self.home.refused_by_box();
                self.go_main_if_there()
            }
            "signedOut" => {
                self.forget();
                self.go_main_if_there()
            }
            _ => vec![],
        }
    }

    /// From time to time while the box's page is shown: what does the main
    /// server say?
    pub fn look_from_box(&self) -> Vec<Act> {
        let Look { leave, signed_out, .. } = self.home.look_from_box();
        if signed_out {
            self.home.vault().set_note(NOTE_OUT, Some(json!(true)));
        }
        if leave { vec![Act::Say(json!({ "op": "leave" }))] } else { vec![] }
    }

    /// The box's page didn't come up, or never said hello.
    pub fn unusable(&self) -> Vec<Act> {
        self.home.avoid_box();
        self.go_main_if_there()
    }

    /// Signed out on both, or another server: nothing is left of the two.
    pub fn forget(&self) {
        let on_box = self.home.active() == Slot::Box;
        self.home.sign_out();
        if on_box {
            self.home.vault().set_note(NOTE_OUT, Some(json!(true)));
        }
    }

    /// Nobody has asked the main server just now.
    fn go_main_if_there(&self) -> Vec<Act> {
        let go = self.go_main();
        if self.home.main_answers() { go } else { vec![Act::Local] }
    }

    fn go_main(&self) -> Vec<Act> {
        let _ = self.home.change(Slot::Main);
        vec![Act::Go(Slot::Main)]
    }
}

/// The script that collects what the page has to say. Only the page of
/// `origin` is asked: another one that got into the window isn't talked to.
pub fn take_script(origin: &str) -> String {
    format!("location.origin === {} && window.__onscreenHome ? window.__onscreenHome.take() : []", json!(origin))
}

/// The script that says something to the page of `origin`.
pub fn say_script(origin: &str, what: &Value) -> String {
    format!("location.origin === {} && window.__onscreenHome && window.__onscreenHome.receive({what})", json!(origin))
}
