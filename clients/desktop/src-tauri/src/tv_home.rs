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
//!     check {silent, heard, look}  the server gives no answer (`silent`), or it
//!                                is time to look for the box. `heard`: whether
//!                                the page of the main server got its answer when
//!                                it asked once more. `look`: the network changed,
//!                                so ask the main server as well
//!     main                       is the main server there? Asked before somebody
//!                                signs out on the box
//!     move                       it is ready to start over on the box
//!     idle                       the answer to "leave": nothing plays any more
//!     signedOut {rejected, leaving}   by the server, or by the user; `leaving`:
//!                                to change the server, which is the next thing
//!                                that the page asks for
//!   app -> page
//!     signIn {pair, at, out, keep, prove}   the answer to hello. `out`: signed
//!                                out meanwhile; `prove`: with what the page of
//!                                the box asks it for its proof
//!     ready {ready, keep, gone}  whether the box can be used. `keep`: say when
//!                                the sign-in is renewed; `gone`: the main server
//!                                gives no answer, so move from any screen
//!     leave {gone}               back to the main server when nothing plays;
//!                                `gone`: because the box gives no answer
//!     stay                       the answer to "move" when it can't
//!     login                      signed out, and this is where one can sign in
//!     main {there}               the answer to "main"
//!
//! The two copies of a sign-in go by `at`, when it was made: the later one is
//! the one that still works.

use std::sync::{Mutex, MutexGuard, PoisonError};
use std::time::{Duration, Instant};

use serde_json::{json, Value};

use crate::home::{Home, HomeAnswer, Look, MainServer, SignIn, Slot, Vault};

/// Signed out on the main server while its page wasn't there: it has to be
/// told, or it would come back with a sign-in that is over.
const NOTE_OUT: &str = "tv_signed_out";
/// Who is signed in on the main server's page. The app has that sign-in itself
/// only when there is one on the box too.
const NOTE_MAIN_USER: &str = "tv_main_user";

/// What to do about something the page said.
#[derive(Debug, Clone, PartialEq)]
pub enum Act {
    Say(Value),
    /// Load the TV app of this server, which was there a moment ago.
    Go(Slot),
    /// The desktop UI, which can say that no server is there, and which can ask
    /// the main server itself: it isn't bound to the server that it came from.
    Local,
}

/// How soon the web view tries the main server again when this part of the app
/// can't tell whether it is there; twice as long each time. Nobody is signed in
/// on the box then, and what is on the screen goes away for a moment. (The page
/// asks every 30 seconds.)
#[cfg(not(test))]
const TRY_AGAIN: Duration = Duration::from_secs(25);
#[cfg(test)]
const TRY_AGAIN: Duration = Duration::from_millis(100);
/// And at most so. It is also for when this part gets no answer at all: the web
/// view may know a proxy that it doesn't.
#[cfg(not(test))]
const TRY_SELDOM: Duration = Duration::from_secs(10 * 60);
#[cfg(test)]
const TRY_SELDOM: Duration = Duration::from_millis(600);

#[derive(Default)]
struct Tries {
    /// The web view is about to try the main server, whatever this part takes it for.
    now: bool,
    last: Option<Instant>,
    count: u32,
}

pub struct TvShell<V: Vault> {
    pub home: Home<V>,
    /// Whether the server at an address has a TV app to show.
    has_tv_app: fn(&str) -> bool,
    checking: Mutex<()>,
    tries: Mutex<Tries>,
}

impl<V: Vault> TvShell<V> {
    pub fn new(home: Home<V>, has_tv_app: fn(&str) -> bool) -> Self {
        TvShell { home, has_tv_app, checking: Mutex::new(()), tries: Mutex::default() }
    }

    /// What the page's address says beside the server: that there is somebody
    /// to talk to about the box, whether one is known, whether something about
    /// its sign-in waits here, and the name of the box on the box's page.
    pub fn page_params(&self) -> Vec<(&'static str, String)> {
        let mut q = vec![("home", "1".to_string())];
        if self.home.known_box().is_some() {
            q.push(("known", "1".into()));
        }
        let at_home = self.home.box_name();
        if at_home.is_some() || self.signed_out_meanwhile() || self.home.vault().sign_in(Slot::Main).is_some() {
            q.push(("signin", "1".into()));
        }
        if let Some(name) = at_home {
            q.push(("box", name));
        }
        q
    }

    /// Something the page of the server that is shown has to be told: its own
    /// storage may still have a sign-in that is over, or somebody else's.
    fn signed_out_meanwhile(&self) -> bool {
        let vault = self.home.vault();
        match self.home.active() {
            Slot::Main => vault.note(NOTE_OUT).is_some(),
            Slot::Box => vault.sign_in(Slot::Box).is_none(),
        }
    }

    /// These ask the servers, and can take a while; the others don't.
    pub fn takes_long(m: &Value) -> bool {
        m["op"] == "look" || m["op"] == "check" || m["op"] == "main"
    }

    /// At once, in the order in which the page said it: who is signed in there.
    /// What takes long is answered elsewhere ([`TvShell::answer`]), and the user
    /// may sign out meanwhile.
    pub fn hear(&self, m: &Value) {
        if m["op"] == "look" && self.home.active() == Slot::Main {
            if let Some(s) = said(m) {
                self.home.keep(Slot::Main, &s);
                self.main_user(&s);
            }
        }
    }

    #[cfg(test)]
    pub fn handle(&self, m: &Value) -> Vec<Act> {
        self.hear(m);
        self.answer(m)
    }

    /// Something the page of the active server said, and was heard.
    pub fn answer(&self, m: &Value) -> Vec<Act> {
        let vault = self.home.vault();
        let slot = self.home.active();
        match m["op"].as_str().unwrap_or("") {
            "hello" => {
                let out = self.signed_out_meanwhile();
                if slot == Slot::Main {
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
                if let Some(s) = said(m) {
                    match slot {
                        // Nothing to keep the main server's for without one on
                        // the box: its page has it.
                        Slot::Main if vault.sign_in(Slot::Box).is_none() => vault.keep(Slot::Main, None),
                        _ => self.home.keep(slot, &s),
                    }
                    match slot {
                        Slot::Main => self.main_user(&s),
                        // Somebody signed in on the box itself. The main server's
                        // page may still be somebody else's.
                        Slot::Box if vault.sign_in(Slot::Main).is_none() => {
                            let theirs = s.user.as_ref().map(|u| json!(u.user_id));
                            if vault.note(NOTE_MAIN_USER) != theirs {
                                self.sign_main_page_out();
                            }
                        }
                        Slot::Box => {}
                    }
                }
                vec![]
            }
            "look" if slot == Slot::Main => {
                let homes = serde_json::from_value::<Vec<HomeAnswer>>(m["homes"].clone());
                let mut ready = homes.is_ok_and(|h| self.home.look(h).ready);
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
                let found = self.home.check(m["silent"] == true, m["heard"].as_bool());
                let ready = |gone: bool| {
                    let keep = slot == Slot::Box || vault.sign_in(Slot::Box).is_some();
                    vec![Act::Say(json!({ "op": "ready", "ready": true, "keep": keep, "gone": gone }))]
                };
                let leave = || vec![Act::Say(json!({ "op": "leave", "gone": true }))];
                match (found.to, found.ask) {
                    (Some(Slot::Box), _) => ready(true),
                    (Some(Slot::Main), _) => {
                        *self.tries() = Tries::default();
                        leave()
                    }
                    (None, Some(state)) if self.may_try(state) => leave(),
                    _ if found.later => ready(false),
                    _ => vec![],
                }
            }
            "main" => vec![Act::Say(json!({ "op": "main", "there": self.home.main_state() == MainServer::There }))],
            "move" => match self.home.change(Slot::Box) {
                Ok(()) => vec![Act::Go(Slot::Box)],
                Err(_) => vec![Act::Say(json!({ "op": "stay" }))],
            },
            "idle" => self.go_main(self.home.main_state()),
            "signedOut" if m["leaving"] == true => {
                // The page asks for the server screen next, and isn't replaced before.
                self.sign_out();
                vec![]
            }
            "signedOut" if slot == Slot::Main => {
                self.sign_out();
                vault.set_note(NOTE_OUT, None); // it knows
                vec![]
            }
            "signedOut" => {
                if m["rejected"] == true {
                    self.home.refused_by_box();
                } else {
                    self.sign_out();
                }
                self.go_main_or_sign_in_here()
            }
            _ => vec![],
        }
    }

    /// From time to time while the box's page is shown: what does the main
    /// server say?
    pub fn look_from_box(&self) -> Vec<Act> {
        let Look { leave, .. } = self.minding_main_page(|| self.home.look_from_box());
        if leave { vec![Act::Say(json!({ "op": "leave" }))] } else { vec![] }
    }

    /// The box's page didn't come up, or never said hello.
    pub fn unusable(&self) -> Vec<Act> {
        self.home.avoid_box();
        self.go_main(self.home.main_state())
    }

    /// Which server, when the app starts, or when it starts over.
    pub fn decide(&self) {
        // Not when the web view is to find out.
        if !std::mem::take(&mut self.tries().now) {
            self.minding_main_page(|| self.home.decide());
        }
    }

    /// The desktop UI is shown, and got no answer from the main server, asked
    /// twice. True: it is the box now.
    pub fn main_is_silent(&self) -> bool {
        {
            let mut t = self.tries();
            t.last = Some(Instant::now());
            t.count = t.count.saturating_add(1);
        }
        self.minding_main_page(|| self.home.decide_without_main());
        self.home.active() == Slot::Box
    }

    /// It got one, whatever this part of the app takes the server for.
    pub fn main_is_heard(&self) {
        *self.tries() = Tries::default();
    }

    fn tries(&self) -> MutexGuard<'_, Tries> {
        self.tries.lock().unwrap_or_else(PoisonError::into_inner)
    }

    /// The box's page is there, and nothing speaks for it.
    fn may_try(&self, state: MainServer) -> bool {
        let mut t = self.tries();
        let Some(last) = t.last else {
            t.last = Some(Instant::now());
            return state == MainServer::Unclear;
        };
        let wait = if state == MainServer::Unclear { TRY_AGAIN * 2u32.pow(t.count.saturating_sub(1).min(8)) } else { TRY_SELDOM };
        last.elapsed() >= wait.min(TRY_SELDOM)
    }

    /// The main server's page has what it was given last in its own storage, and
    /// that is of no use any more once the app has renewed it. So when the app
    /// loses its own, the page is told that nobody is signed in.
    fn minding_main_page<T>(&self, f: impl FnOnce() -> T) -> T {
        let had = self.home.vault().sign_in(Slot::Main).is_some();
        let done = f();
        if had && self.home.vault().sign_in(Slot::Main).is_none() {
            self.sign_main_page_out();
        }
        done
    }

    fn main_user(&self, s: &SignIn) {
        self.home.vault().set_note(NOTE_MAIN_USER, s.user.as_ref().map(|u| json!(u.user_id)));
    }

    /// The next page of the main server is told that its sign-in is over.
    fn sign_main_page_out(&self) {
        self.home.vault().set_note(NOTE_OUT, Some(json!(true)));
        self.home.vault().set_note(NOTE_MAIN_USER, None);
    }

    /// By the user: signed out on both. What is known about the box stays.
    fn sign_out(&self) {
        self.home.sign_out(None);
        self.sign_main_page_out();
    }

    /// The page that said it was replaced by the other server's just then.
    pub fn signed_out_late(&self) {
        let its = if self.home.active() == Slot::Main { Slot::Box } else { Slot::Main };
        self.home.sign_out(Some(its));
        self.sign_main_page_out();
    }

    /// Another main server: nothing is left of the two.
    pub fn forget_server(&self) {
        self.sign_out();
        self.home.forget_all();
        // A page of the main server that asked for this has cleared its own
        // storage. The next server has nothing to be told.
        if self.home.active() == Slot::Main {
            self.home.vault().set_note(NOTE_OUT, None);
        }
    }

    /// Nobody is signed in on the box any more. They can sign in there when the
    /// main server isn't there.
    fn go_main_or_sign_in_here(&self) -> Vec<Act> {
        match self.home.main_state() {
            MainServer::Gone => vec![Act::Say(json!({ "op": "login" }))],
            state => self.go_main(state),
        }
    }

    /// To its TV app, or to the desktop UI where only that can find out whether
    /// it is there.
    fn go_main(&self, state: MainServer) -> Vec<Act> {
        let _ = self.minding_main_page(|| self.home.change(Slot::Main));
        if state == MainServer::There {
            return vec![Act::Go(Slot::Main)];
        }
        self.tries().now = true;
        vec![Act::Local]
    }
}

/// The sign-in that a message has. The web view may write a whole number as 1.79e12.
fn said(m: &Value) -> Option<SignIn> {
    SignIn::from_pair(&m["pair"], m["at"].as_f64().unwrap_or(0.0) as u64)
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
