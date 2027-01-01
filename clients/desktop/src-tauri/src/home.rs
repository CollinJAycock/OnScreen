//! The box at home (an outpost, docs/outposts.md): a small server in the
//! household's own home that keeps part of what the main server has, and plays
//! it without internet too. The app is signed in on the main server, and hears
//! from it where the box is. In the home it uses the box, and otherwise the
//! main server. The LG app's lib/home.ts does the same.
//!
//! It is done here and not in the page for two reasons. In TV mode the page
//! comes from the server itself, so a page of `https://main` can't ask
//! `http://192.168.1.20`. And the page that is shown belongs to one server at
//! a time: nobody else could keep the sign-in on the other one alive.
//!
//! So there is one rule about who renews a sign-in, because two uses of the
//! same refresh token sign the user out on every device: **the page renews the
//! one of the server it shows, and this module the one of the main server
//! while the box is shown.** Nobody renews the box's meanwhile; that one is
//! made anew when it has run out.
//!
//! The app belongs to one person at a time. When somebody else is signed in on
//! one of the two (another account, or a child's profile that was opened with
//! its PIN), the sign-in on the other is dropped, so a change never ends up in
//! the parent's account.
//!
//! What is known about the box outlives the sign-ins, without any token: people
//! can sign in there when the internet is down. Only a change of the main server
//! forgets it, or that server saying that there is no box.
//!
//! [`Home`] is all of it but the storage ([`Vault`]) and the window. The
//! desktop UI drives it through the commands in lib.rs, the TV app through
//! tv_home.rs.

use std::sync::{mpsc, Mutex, MutexGuard, PoisonError};
use std::time::{Duration, Instant};

use serde::{Deserialize, Serialize};
use serde_json::{json, Value};

/// The longest the app waits for the box before it uses the main server.
pub const FIND_WAIT: Duration = Duration::from_millis(1500);
/// The same while the box is in use: one that is only busy isn't left.
pub const BUSY_WAIT: Duration = Duration::from_secs(3);
/// What the box signs, before who asks, where, and the number it was asked
/// with (internal/linkshare/home.go).
const PROOF: &str = "onscreen outpost at home\n";
const REQUEST_WAIT: Duration = Duration::from_secs(20);
/// How long the main server has to say that it is there.
const MAIN_WAIT: Duration = Duration::from_secs(3);
/// Apart from the time for the answer: what never got through was never used.
const CONNECT_WAIT: Duration = Duration::from_secs(10);
const SIGN_IN_TRIES: u32 = 20;
/// The main server's sign-in is renewed after this long while the box is used.
/// It lasts 30 days, and each renewal is a chance to lose the answer.
const RENEW_AFTER_MS: u64 = 24 * 60 * 60 * 1000;
/// A renewal whose answer didn't come is tried again after these, all within
/// the two minutes in which the server only refuses a token that was used
/// already (refreshReuseGrace, cmd/server/auth_service.go). Later it takes that
/// for theft, and signs the user out on every device.
#[cfg(not(test))]
const RENEW_AGAIN: [Duration; 3] = [Duration::from_secs(5), Duration::from_secs(15), Duration::from_secs(25)];
#[cfg(test)]
const RENEW_AGAIN: [Duration; 3] = [Duration::from_millis(10); 3];
/// Until when a token whose renewal had no answer may be used once more.
const RENEW_GRACE_MS: u64 = 90 * 1000;
/// How long an access token is sure to work (it lasts an hour).
const ACCESS_MS: u64 = 50 * 60 * 1000;
/// How long the box is left alone after the page couldn't use it, although it
/// had proven itself. Twice as long each time.
const AVOID: Duration = Duration::from_secs(10 * 60);
/// How long a proof is good for: a laptop that slept may be somewhere else.
const PROOF_MS: u64 = 10_000;
/// The longest that closing the app waits for a renewal.
const CLOSE_WAIT: Duration = Duration::from_secs(3);

/// Settings of this module: the box, and what this device told about it.
pub const NOTE_BOX: &str = "home_box";
const NOTE_DEVICE: &str = "home_device_id";
const NOTE_MISSED: &str = "home_missed";
const NOTE_LAST: &str = "home_last";
/// Since when the main server's sign-in is being renewed: there until the
/// answer is, so an app that was closed meanwhile knows.
const NOTE_RENEWING: &str = "home_renewing";

/// Which of the two servers.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Slot {
    /// The main server, whose address was entered.
    Main,
    /// The box at home that belongs to it.
    Box,
}

/// The box as it was last heard of.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct HomeBox {
    pub id: String,
    pub name: String,
    pub key: String,
    #[serde(default)]
    pub addresses: Vec<String>,
    /// Whose key it is: the box proves itself to this person.
    #[serde(default)]
    pub person: String,
}

/// One entry of the main server's answer (GET /api/v1/outposts/home).
#[derive(Debug, Clone, Deserialize)]
pub struct HomeAnswer {
    #[serde(flatten)]
    pub at: HomeBox,
    /// In the same home as this device; None when that can't be told.
    #[serde(default)]
    pub near: Option<bool>,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct User {
    pub user_id: String,
    #[serde(default)]
    pub username: String,
    #[serde(default)]
    pub is_admin: bool,
}

/// A sign-in on one server.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct SignIn {
    pub access: String,
    /// Empty for a profile that was opened with its PIN: it ends with the
    /// access token, and can't approve a code either.
    pub refresh: String,
    pub asset: String,
    /// None: stored by a build that didn't note who it is.
    pub user: Option<User>,
    /// When it was made or renewed, by this device's clock (ms).
    pub at: u64,
}

impl SignIn {
    fn person(&self) -> Option<&str> {
        self.user.as_ref().map(|u| u.user_id.as_str()).filter(|id| !id.is_empty())
    }

    /// From the server's token pair.
    pub fn from_pair(pair: &Value, at: u64) -> Option<SignIn> {
        let text = |k: &str| pair.get(k).and_then(Value::as_str).unwrap_or("").to_string();
        let sign_in = SignIn {
            access: text("access_token"),
            refresh: text("refresh_token"),
            asset: text("asset_token"),
            user: serde_json::from_value(pair.clone()).ok(),
            at,
        };
        (!sign_in.access.is_empty()).then_some(sign_in)
    }

    /// The other way round, for the page.
    pub fn to_pair(&self) -> Value {
        let user = self.user.clone().unwrap_or(User { user_id: String::new(), username: String::new(), is_admin: false });
        json!({
            "access_token": self.access, "refresh_token": self.refresh, "asset_token": self.asset,
            "user_id": user.user_id, "username": user.username, "is_admin": user.is_admin,
        })
    }
}

/// Where things are kept.
pub trait Vault: Send + Sync {
    /// The main server's address, as the user entered it.
    fn main_server(&self) -> Option<String>;
    fn sign_in(&self, slot: Slot) -> Option<SignIn>;
    /// Keep a sign-in, or delete the one that is kept.
    fn keep(&self, slot: Slot, sign_in: Option<&SignIn>);
    fn note(&self, name: &str) -> Option<Value>;
    fn set_note(&self, name: &str, value: Option<Value>);
}

/// What came of asking the main server about the box.
#[derive(Debug, Default, Clone, Copy, PartialEq, Eq, Serialize)]
pub struct Look {
    /// The box can be used, by the same person.
    pub ready: bool,
    /// The box that is shown isn't this household's any more: back to the main server.
    pub leave: bool,
    /// The main server doesn't know the sign-in any more. The box goes with it.
    pub signed_out: bool,
    /// There is a box with a sign-in, whether it answers now or not: worth
    /// looking again before long.
    pub usable: bool,
}

/// What the page starts with.
#[derive(Debug, Clone, PartialEq, Eq, Serialize)]
pub struct Start {
    pub server: Option<String>,
    /// The main server, whichever is shown: the page can ask it as well.
    pub main: Option<String>,
    /// The name of the box, when that is what the page starts on.
    #[serde(rename = "box")]
    pub box_name: Option<String>,
    /// The last page was the other server's.
    pub changed: bool,
    /// Who is signed in on this one, when that isn't what the page thinks: after
    /// a change, and always on the box.
    pub user: Option<User>,
}

/// What came of looking for the box, or of a server that gives no answer.
#[derive(Debug, Default, Clone, Copy, PartialEq, Eq)]
pub struct Check {
    /// The one to change to now.
    pub to: Option<Slot>,
    /// The main server is shown and answers, and the box can be used as well:
    /// a good moment is soon enough.
    pub later: bool,
    /// Nothing speaks for the box that is shown, and what the main server says
    /// isn't its answer: only the web view can find out whether it is there.
    pub ask: Option<MainServer>,
}

/// Whether the main server is there, as far as this part of the app can tell.
/// The web view may get through where this doesn't: it goes by the certificates
/// and the proxy of the computer, which a private CA or a virus scanner that
/// reads along needs, and something in front of the server may turn away
/// whatever isn't a browser. The other way round, many routers answer for every
/// server while the internet is down. So where the answer isn't the server's
/// own, the page has the last word.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum MainServer {
    /// Its own answer.
    There,
    /// Something answers, or a certificate isn't trusted here.
    Unclear,
    /// Nothing does, or a proxy says that it is down.
    Gone,
}

struct State {
    active: Slot,
    /// Where the box is that the page shows.
    box_at: Option<String>,
    /// Where it was found last.
    found_at: Option<String>,
    /// The next page is the one that was decided on, not to be decided again.
    settled: bool,
    /// Said that this device can't reach the box; once is enough.
    told: bool,
    avoid: Duration,
    avoid_until: Option<Instant>,
    /// The box threw the sign-in out. Another one waits for the next start:
    /// if that fared the same, the app would change back and forth for good.
    refused: bool,
    /// When the box that is shown proved itself last. By the clock and not an
    /// Instant, which on Linux doesn't count while the computer sleeps.
    proven_at: u64,
    /// The app is closing: nothing is renewed any more.
    closing: bool,
    /// The main server ended the sign-ins, or the box is another one now, and
    /// the page of the old one is still there, under a film: what it renews
    /// doesn't count any more.
    over: bool,
    /// The box that is shown, when the main server has taken it away or set it
    /// up again: until the page has left it, a film goes on asking for its next
    /// piece, and that takes the proof of this one.
    old: Option<HomeBox>,
}

pub struct Home<V: Vault> {
    vault: V,
    /// What to call this device on the box's page.
    device: String,
    /// Which addresses the app goes to by itself ([`is_home_address`]; a test
    /// has its servers elsewhere).
    allowed: fn(&str) -> bool,
    state: Mutex<State>,
    /// Held while the main server's sign-in is renewed here, and while the
    /// page changes: then it is the page's to renew.
    renewing: Mutex<()>,
    looking: Mutex<()>,
}

enum Renewed {
    Yes(SignIn),
    Rejected,
    /// The answer was lost, and the old token is of no use any more. That is
    /// over on this device, and nowhere else.
    Lost,
    /// No verdict: offline, a time-out, a server that is starting.
    Failed,
}

impl<V: Vault> Home<V> {
    pub fn new(vault: V, device: String) -> Self {
        Self::with_allowed(vault, device, is_home_address)
    }

    fn with_allowed(vault: V, device: String, allowed: fn(&str) -> bool) -> Self {
        let state = State {
            active: Slot::Main,
            box_at: None,
            found_at: None,
            settled: false,
            told: false,
            avoid: AVOID,
            avoid_until: None,
            refused: false,
            proven_at: 0,
            closing: false,
            over: false,
            old: None,
        };
        Home { vault, device, allowed, state: Mutex::new(state), renewing: Mutex::new(()), looking: Mutex::new(()) }
    }

    pub fn vault(&self) -> &V {
        &self.vault
    }

    fn state(&self) -> MutexGuard<'_, State> {
        self.state.lock().unwrap_or_else(PoisonError::into_inner)
    }

    pub fn active(&self) -> Slot {
        self.state().active
    }

    /// The address of the server that the page shows.
    pub fn active_server(&self) -> Option<String> {
        self.box_in_use().or_else(|| self.vault.main_server())
    }

    /// Which of the two a server address is. Tokens come from an address and go
    /// to one, so it says whose they are, and not what this module takes for
    /// the server that is shown.
    pub fn slot_of(&self, server: &str) -> Option<Slot> {
        let origin = |u: &str| url::Url::parse(u).ok().map(|u| u.origin());
        let from = origin(server)?;
        if self.state().box_at.as_deref().and_then(origin).as_ref() == Some(&from) {
            return Some(Slot::Box);
        }
        (self.vault.main_server().as_deref().and_then(origin) == Some(from)).then_some(Slot::Main)
    }

    pub fn known_box(&self) -> Option<HomeBox> {
        serde_json::from_value(self.vault.note(NOTE_BOX)?).ok()
    }

    /// Never as somebody else: both sign-ins have to be the same person's, and
    /// neither a profile that was opened with its PIN.
    fn same_person(&self) -> bool {
        let (Some(main), Some(at_home)) = (self.vault.sign_in(Slot::Main), self.vault.sign_in(Slot::Box)) else { return false };
        let same = main.person().is_some() && main.person() == at_home.person();
        same && !main.refresh.is_empty() && !at_home.refresh.is_empty()
    }

    fn box_in_use(&self) -> Option<String> {
        let s = self.state();
        (s.active == Slot::Box).then(|| s.box_at.clone()).flatten()
    }

    /// Where the box is. The address in use comes first: another one that works
    /// as well is no reason to change.
    fn find_box(&self, b: &HomeBox, wait: Duration) -> bool {
        let found = find(b, wait, self.allowed, self.box_in_use().as_deref());
        let ok = found.is_some();
        if ok {
            self.state().found_at = found;
        }
        ok
    }

    /// Which of the two to use at the start. Without a box nothing is asked, and
    /// it costs no time. `main`: what is known about the main server already.
    fn choose(&self, main: Option<MainServer>) -> Slot {
        let Some(b) = self.usable_box() else { return Slot::Main };
        if self.vault.sign_in(Slot::Box).is_some() {
            return if self.find_box(&b, FIND_WAIT) { Slot::Box } else { Slot::Main };
        }
        // Nobody is signed in on the box. People can do that there when the main
        // server can't be reached. Both at once, but a main server that is there
        // isn't kept waiting.
        let (other, allowed, first) = (b.clone(), self.allowed, self.box_in_use());
        let there = std::thread::spawn(move || find(&other, FIND_WAIT, allowed, first.as_deref()));
        if main.unwrap_or_else(|| self.main_state()) != MainServer::Gone {
            return Slot::Main;
        }
        match there.join().ok().flatten() {
            Some(at) => {
                self.state().found_at = Some(at);
                Slot::Box
            }
            None => Slot::Main,
        }
    }

    /// The box, unless its page couldn't be used a while ago, or somebody else
    /// is signed in there.
    fn usable_box(&self) -> Option<HomeBox> {
        let avoided = self.state().avoid_until.is_some_and(|t| Instant::now() < t);
        let both = self.vault.sign_in(Slot::Main).is_some() && self.vault.sign_in(Slot::Box).is_some();
        self.known_box().filter(|_| !avoided && (!both || self.same_person()))
    }

    /// Choose, and go by it from now on.
    pub fn decide(&self) {
        self.settle_renewal();
        self.set_active(self.choose(None));
    }

    /// The same when the page got no answer from the main server, asked twice.
    pub fn decide_without_main(&self) {
        self.settle_renewal();
        self.set_active(self.choose(Some(MainServer::Gone)));
    }

    /// A page is starting: which server it shows. Decided anew each time (a
    /// "Try again", say), unless the page was loaded to change servers.
    pub fn start(&self) -> Start {
        let settled = std::mem::take(&mut self.state().settled);
        if !settled {
            self.decide();
        }
        let active = self.active();
        let was = if self.vault.note(NOTE_LAST).is_some() { Slot::Box } else { Slot::Main };
        let changed = was != active;
        if changed {
            self.vault.set_note(NOTE_LAST, (active == Slot::Box).then_some(json!(true)));
        }
        let says_who = changed || active == Slot::Box;
        Start {
            server: self.active_server(),
            main: self.vault.main_server(),
            box_name: self.box_name(),
            changed,
            user: says_who.then(|| self.vault.sign_in(active).and_then(|s| s.user)).flatten(),
        }
    }

    /// The same where the box isn't used: the desktop UI under TV mode, which
    /// has a TV app that does. `choosing`: it is there to enter another server.
    /// Then nobody is signed in on it: a sign-in that is over would lead from
    /// there to the sign-in page, and so back to the TV app.
    pub fn start_on_main(&self, choosing: bool) -> Start {
        let main = self.vault.main_server();
        Start { server: main.clone(), main, box_name: None, changed: choosing, user: None }
    }

    /// Where the box was found last.
    pub fn found_at(&self) -> Option<String> {
        self.state().found_at.clone()
    }

    /// The name of the box while the page shows it.
    pub fn box_name(&self) -> Option<String> {
        (self.active() == Slot::Box).then(|| self.known_box().map(|b| b.name).unwrap_or_default())
    }

    fn set_active(&self, to: Slot) {
        {
            let mut s = self.state();
            if to == Slot::Box && s.found_at.is_some() && s.found_at != s.box_at {
                s.box_at = s.found_at.clone();
                s.proven_at = 0;
            }
            s.active = if to == Slot::Box && s.box_at.is_none() { Slot::Main } else { to };
            s.over = false;
            s.old = None;
        }
        // The page would use a token that maybe was renewed, and not at once.
        if to == Slot::Main && self.vault.note(NOTE_RENEWING).is_some() {
            self.vault.keep(Slot::Main, None);
            self.vault.set_note(NOTE_RENEWING, None);
        }
    }

    /// Whether the main server is there: the answer has to be its own.
    pub fn main_state(&self) -> MainServer {
        let Some(server) = self.vault.main_server() else { return MainServer::Gone };
        match call("GET", &format!("{server}/api/v1/system/capabilities"), None, None, MAIN_WAIT) {
            Ok(r) if r.status == 200 && r.data()["server"].is_object() && r.data()["features"].is_object() => MainServer::There,
            Ok(r) if (502..=504).contains(&r.status) => MainServer::Gone,
            Ok(_) => MainServer::Unclear,
            Err(e) if is_tls(&e) => MainServer::Unclear,
            Err(e) if not_sent(&e) || matches!(e, ureq::Error::Timeout(_)) => MainServer::Gone,
            Err(_) => MainServer::Unclear,
        }
    }

    /// The server that is shown gave no answer (`silent`), or it is time to look
    /// whether the other one is there. `heard`: whether the page got an answer
    /// from the main server when it asked once more; None: it can't ask, or
    /// didn't. One request that failed says little about that server.
    pub fn check(&self, silent: bool, heard: Option<bool>) -> Check {
        let main = || match heard {
            Some(true) => MainServer::There,
            Some(false) => MainServer::Gone,
            None => self.main_state(),
        };
        let nobody = self.vault.sign_in(Slot::Box).is_none();
        if self.active() == Slot::Main {
            // Nobody is signed in on the box: that is only for when the main
            // server can't be reached.
            let Some(b) = self.usable_box().filter(|_| !nobody || (silent && main() == MainServer::Gone)) else {
                return Check::default();
            };
            if !self.find_box(&b, FIND_WAIT) {
                return Check::default();
            }
            // With a sign-in on the box alone there is nothing to stay for.
            let gone = nobody || self.vault.sign_in(Slot::Main).is_none() || (silent && main() == MainServer::Gone);
            return Check { to: gone.then_some(Slot::Box), later: !gone, ask: None };
        }
        // Both at once: when the box is gone, somebody is waiting.
        let (found, main) = std::thread::scope(|s| {
            let main = s.spawn(main);
            let found = self.usable_box().is_some_and(|b| self.find_box(&b, BUSY_WAIT));
            (found, main.join().unwrap_or(MainServer::Unclear))
        });
        let moved = found && {
            let s = self.state();
            s.found_at.is_some() && s.found_at != s.box_at
        };
        let there = Check { to: moved.then_some(Slot::Box), ..Check::default() };
        if found && !nobody {
            return there;
        }
        // A box that gives no answer isn't left for a server that doesn't
        // either: what is on the screen is better than nothing.
        match main {
            MainServer::There => Check { to: Some(Slot::Main), ..Check::default() },
            _ if moved => there,
            MainServer::Gone if !nobody => there,
            unsure => Check { ask: Some(unsure), ..there },
        }
    }

    /// Whether the box that is shown is still what is at its address. Asked
    /// before anything with a token goes there: a laptop wakes up in another
    /// network, where the address is somebody else's.
    pub fn proves_now(&self, wait: Duration) -> bool {
        let Some(at) = self.state().box_at.clone() else { return true };
        let shown = self.state().old.clone().or_else(|| self.known_box());
        let ok = shown.is_some_and(|b| unhex(&b.key).is_some_and(|k| proves(&at, &k, &b.person, wait)));
        self.state().proven_at = if ok { now_ms() } else { 0 };
        ok
    }

    /// The same before a request for `url`, unless it has done so a few seconds
    /// ago. True for anything that isn't on the box.
    pub fn may_ask(&self, url: &str) -> bool {
        if self.slot_of(url) != Some(Slot::Box) {
            return true;
        }
        let age = now_ms().checked_sub(self.state().proven_at);
        age.is_some_and(|a| a < PROOF_MS) || self.proves_now(BUSY_WAIT)
    }

    /// What a page of the box needs to ask for that proof itself.
    pub fn proof_for_page(&self) -> Option<Value> {
        let at = self.active_server().filter(|_| self.active() == Slot::Box)?;
        let b = self.known_box()?;
        Some(json!({ "key": b.key, "person": b.person, "at": at }))
    }

    /// The page is about to start over on the other server. It has no renewal
    /// of its own under way any more, and this waits for the one that this
    /// module may have.
    pub fn change(&self, to: Slot) -> Result<(), &'static str> {
        // With nobody signed in on one of the two there is nobody to mix up.
        let both = self.vault.sign_in(Slot::Main).is_some() && self.vault.sign_in(Slot::Box).is_some();
        if to == Slot::Box && both && !self.same_person() {
            return Err("not the same person on both servers");
        }
        let _mine = self.renewing.lock().unwrap_or_else(PoisonError::into_inner);
        self.set_active(to);
        self.state().settled = true;
        if self.active() == to { Ok(()) } else { Err("the box isn't there") }
    }

    /// The box doesn't know the sign-in any more. The next page starts where
    /// one can sign in: on the main server, or there when that can't be reached.
    pub fn leave_refused(&self) {
        self.refused_by_box();
        self.state().settled = false;
    }

    /// The page couldn't use the box, although it had proven itself: a build
    /// without the TV app, say.
    pub fn avoid_box(&self) {
        let mut s = self.state();
        s.avoid_until = Some(Instant::now() + s.avoid);
        s.avoid *= 2;
    }

    /// New tokens from a server: a sign-in there, or a renewal.
    pub fn keep_from(&self, server: &str, sign_in: &SignIn) {
        match self.slot_of(server) {
            Some(slot) => self.keep(slot, sign_in),
            None => eprintln!("home: tokens of a server that isn't in use any more; dropped"),
        }
    }

    pub fn keep(&self, slot: Slot, sign_in: &SignIn) {
        if slot == Slot::Box && (self.known_box().is_none() || self.state().over) {
            return; // forgotten meanwhile
        }
        self.vault.keep(slot, Some(sign_in));
        if slot == Slot::Main {
            self.vault.set_note(NOTE_RENEWING, None);
        } else {
            self.state().refused = false; // signed in there by hand
        }
        // One person at a time (see the top of this file).
        let other = if slot == Slot::Main { Slot::Box } else { Slot::Main };
        if sign_in.person().is_some() {
            if let Some(o) = self.vault.sign_in(other) {
                if o.person() != sign_in.person() {
                    self.end(other, o);
                }
            }
        }
    }

    /// Drop a sign-in, and end it on its server if that can be reached.
    fn end(&self, slot: Slot, sign_in: SignIn) {
        self.vault.keep(slot, None);
        if sign_in.refresh.is_empty() {
            return;
        }
        let main = self.vault.main_server();
        let known = self.known_box();
        let allowed = self.allowed;
        std::thread::spawn(move || {
            let server = match slot {
                Slot::Main => main,
                // The box has to prove itself first, as always.
                Slot::Box => known.and_then(|b| find(&b, FIND_WAIT, allowed, None)),
            };
            if let Some(server) = server {
                let body = json!({ "refresh_token": sign_in.refresh });
                let _ = call("POST", &format!("{server}/api/v1/auth/logout"), Some(&sign_in.access), Some(&body), REQUEST_WAIT);
            }
        });
    }

    /// The sign-in on the box is over: forget it, and nothing else.
    pub fn refused_by_box(&self) {
        self.vault.keep(Slot::Box, None);
        self.state().refused = true;
    }

    /// Signed out on both, by the user. The page has ended the session of the
    /// server that it shows, which it names; this ends the other. True: there
    /// is a box, where people can sign in too.
    pub fn sign_out(&self, shown: Option<Slot>) -> bool {
        let other = if shown.unwrap_or(self.active()) == Slot::Main { Slot::Box } else { Slot::Main };
        // A renewal that is under way replaces what would be ended here.
        let _mine = self.renewing.lock().unwrap_or_else(PoisonError::into_inner);
        if let Some(o) = self.vault.sign_in(other) {
            self.end(other, o);
        }
        self.drop_sign_ins();
        self.known_box().is_some()
    }

    /// The main server's sign-in is over, and the one on the box goes with it.
    pub fn drop_sign_ins(&self) {
        self.vault.keep(Slot::Box, None);
        self.vault.keep(Slot::Main, None);
        self.vault.set_note(NOTE_RENEWING, None);
        // Whoever signs in next starts afresh.
        let mut s = self.state();
        (s.told, s.refused, s.over, s.avoid, s.avoid_until) = (false, false, false, AVOID, None);
    }

    /// Another main server: nothing is left of this one, or of its box.
    pub fn forget_all(&self) {
        self.forget_box();
        self.drop_sign_ins();
    }

    /// Forget the box and the sign-in there.
    fn forget_box(&self) {
        if self.vault.note(NOTE_BOX).is_some() {
            self.vault.set_note(NOTE_BOX, None);
            self.vault.keep(Slot::Box, None);
        }
        self.state().found_at = None;
    }

    /// The app is closing. A renewal that is under way gets its answer, if that
    /// comes soon, and none starts any more.
    pub fn close(&self) {
        self.state().closing = true;
        let until = Instant::now() + CLOSE_WAIT;
        while self.renewing.try_lock().is_err() && Instant::now() < until {
            std::thread::sleep(Duration::from_millis(20));
        }
    }

    /// The app was closed, or the computer slept, while the main server's
    /// sign-in was being renewed. Within the grace the old token may be used
    /// once more; later that would sign the user out on every device.
    fn settle_renewal(&self) {
        let Some(since) = self.vault.note(NOTE_RENEWING).and_then(|v| v.as_u64()) else { return };
        if now_ms().checked_sub(since).is_none_or(|ago| ago >= RENEW_GRACE_MS) {
            self.vault.keep(Slot::Main, None);
            self.vault.set_note(NOTE_RENEWING, None);
        }
    }

    // ── Asking the main server ──────────────────────────────────────────────

    /// The page shows the main server, and asked it for the boxes: `homes` is
    /// the answer (none from a server without them).
    pub fn look(&self, homes: Vec<HomeAnswer>) -> Look {
        let Some(main) = self.vault.sign_in(Slot::Main) else { return Look::default() };
        let _one = self.looking.lock().unwrap_or_else(PoisonError::into_inner);
        let look = self.learn(homes, &main);
        Look { usable: self.known_box().is_some() && self.same_person(), ..look }
    }

    /// The page shows the box: what does the main server say about it? Its
    /// sign-in is renewed on the way, which is what keeps it from running out
    /// however long the box is used.
    pub fn look_from_box(&self) -> Look {
        let _one = self.looking.lock().unwrap_or_else(PoisonError::into_inner);
        self.settle_renewal();
        let (Some(mut main), Some(server)) = (self.vault.sign_in(Slot::Main), self.vault.main_server()) else {
            return Look::default();
        };
        if self.active() != Slot::Box || main.refresh.is_empty() {
            return Look::default();
        }
        let age = now_ms().saturating_sub(main.at);
        if age >= ACCESS_MS {
            if age < RENEW_AFTER_MS {
                return Look::default(); // asked not long ago
            }
            main = match self.renew_main(&server) {
                Renewed::Yes(s) => s,
                Renewed::Rejected => return self.main_is_over(),
                Renewed::Lost | Renewed::Failed => return Look::default(),
            };
        }
        let mut answer = ask(&server, &main.access);
        if matches!(&answer, Ok(r) if r.status == 401 && r.own_error()) {
            main = match self.renew_main(&server) {
                Renewed::Yes(s) => s,
                Renewed::Rejected => return self.main_is_over(),
                Renewed::Lost | Renewed::Failed => return Look::default(),
            };
            answer = ask(&server, &main.access);
        }
        match answer {
            Ok(r) if r.status == 200 => match serde_json::from_value(r.data()) {
                Ok(homes) => self.learn(homes, &main),
                Err(_) => Look::default(),
            },
            // A server without them. Any other 404 is somebody else's: a proxy
            // in front of a server that is down, say, and just then the box
            // is needed.
            Ok(r) if r.status == 404 && r.own_error() => self.learn(Vec::new(), &main),
            _ => Look::default(),
        }
    }

    fn main_is_over(&self) -> Look {
        self.drop_sign_ins();
        self.state().over = true;
        Look { signed_out: true, leave: true, ..Look::default() }
    }

    /// Only while the box is shown: otherwise the page does it.
    fn renew_main(&self, server: &str) -> Renewed {
        // One that is down, or hangs, gets no chance to lose the answer.
        if self.main_state() != MainServer::There {
            return Renewed::Failed;
        }
        let mut waits = RENEW_AGAIN.iter();
        // The answer to an earlier try was lost, so the server may have renewed it.
        let mut doubtful = self.vault.note(NOTE_RENEWING).is_some();
        loop {
            match self.try_renewal(server, &mut doubtful) {
                Some(done) => return done,
                None => match waits.next() {
                    Some(wait) => std::thread::sleep(*wait),
                    // Not again before it is known what became of it: see settle_renewal.
                    None => return Renewed::Failed,
                },
            }
        }
    }

    /// None: no answer, and maybe the server has renewed it.
    fn try_renewal(&self, server: &str, doubtful: &mut bool) -> Option<Renewed> {
        // Not across the waits: the page may change servers meanwhile, and
        // then it is the page's to renew.
        let _mine = self.renewing.lock().unwrap_or_else(PoisonError::into_inner);
        self.settle_renewal();
        if self.active() != Slot::Box || self.state().closing {
            return Some(Renewed::Failed);
        }
        // Read under the lock: what was read before may have been used since.
        let Some(old) = self.vault.sign_in(Slot::Main).filter(|s| !s.refresh.is_empty()) else { return Some(Renewed::Lost) };
        if self.vault.note(NOTE_RENEWING).is_none() {
            self.vault.set_note(NOTE_RENEWING, Some(json!(now_ms())));
        }
        let body = json!({ "refresh_token": old.refresh });
        let answer = call_as(Some(&self.device), "POST", &format!("{server}/api/v1/auth/refresh"), None, Some(&body), REQUEST_WAIT);
        let done = match answer {
            // Later than the old one whatever the clock does: the page goes by it.
            Ok(r) if r.status == 200 && r.json => match SignIn::from_pair(&r.data(), now_ms().max(old.at + 1)) {
                Some(new) => {
                    self.vault.keep(Slot::Main, Some(&new));
                    Renewed::Yes(new)
                }
                None => {
                    *doubtful = true;
                    return None;
                }
            },
            // The server renewed it at an earlier try, and refuses the old one now.
            Ok(r) if r.status == 401 && r.own_error() && *doubtful => {
                self.vault.keep(Slot::Main, None);
                Renewed::Lost
            }
            Ok(r) if (r.status == 401 || r.status == 403) && r.own_error() => Renewed::Rejected,
            // Something in front of the server gave up on it, and the server may
            // have renewed it all the same. Its own 503 says that it hasn't.
            Ok(r) if (502..=504).contains(&r.status) && !(r.status == 503 && r.own_error()) => {
                *doubtful = true;
                return None;
            }
            // An answer, and none about the token; or it wasn't even sent.
            Ok(_) => {
                if *doubtful {
                    return None;
                }
                Renewed::Failed
            }
            Err(e) if !*doubtful && not_sent(&e) => Renewed::Failed,
            Err(_) => {
                *doubtful = true;
                return None;
            }
        };
        self.vault.set_note(NOTE_RENEWING, None);
        Some(done)
    }

    fn learn(&self, homes: Vec<HomeAnswer>, main: &SignIn) -> Look {
        let known = self.known_box();
        let shown = self.active() == Slot::Box;
        let h = homes
            .iter()
            .find(|h| h.near == Some(true))
            .or_else(|| homes.iter().find(|h| Some(&h.at.id) == known.as_ref().map(|k| &k.id)))
            .or_else(|| homes.first());
        let Some(h) = h else {
            self.forget_box();
            self.leaving(shown, known);
            return Look { leave: shown, ..Look::default() };
        };
        // Another box, or one that was set up again.
        let replaced = known.as_ref().is_some_and(|k| k.key != h.at.key);
        if replaced {
            self.forget_box();
            self.leaving(shown, known);
        }
        let person = main.person().map(String::from).unwrap_or_default();
        let b = HomeBox { person: person.clone(), ..h.at.clone() };
        self.vault.set_note(NOTE_BOX, serde_json::to_value(&b).ok());
        if shown {
            // It is in use, or was a moment ago: nothing to look for.
            return Look { leave: replaced, ready: !replaced, ..Look::default() };
        }
        // A profile's PIN approves no code (403 PAIR_SWITCHED).
        if h.near == Some(false) || person.is_empty() || main.refresh.is_empty() {
            return Look::default();
        }
        let Some(at) = find(&b, 2 * FIND_WAIT, self.allowed, None) else {
            // Whoever looks after the box sees which device can't reach it.
            if !self.state().told && !h.at.addresses.is_empty() {
                self.tell(&h.at, false, main);
            }
            return Look::default();
        };
        if self.vault.note(NOTE_MISSED).is_some() {
            self.tell(&h.at, true, main);
        }
        self.state().found_at = Some(at.clone());
        if !self.same_person() {
            if self.state().refused {
                return Look::default();
            }
            let Some(new) = self.sign_in(&at, &h.at.id, main) else { return Look::default() };
            // Who is signed in on the main server may have changed meanwhile, or
            // somebody signed out: not between the question and the answer.
            let mine = self.renewing.lock().unwrap_or_else(PoisonError::into_inner);
            let still = self.vault.sign_in(Slot::Main).is_some_and(|m| m.person() == new.person() && !m.refresh.is_empty());
            if !still || new.person() != Some(person.as_str()) {
                drop(mine);
                let body = json!({ "refresh_token": new.refresh });
                let _ = call("POST", &format!("{at}/api/v1/auth/logout"), Some(&new.access), Some(&body), REQUEST_WAIT);
                return Look::default();
            }
            self.vault.keep(Slot::Box, Some(&new));
        }
        Look { ready: self.same_person(), ..Look::default() }
    }

    /// The box isn't the one any more, and is still shown.
    fn leaving(&self, shown: bool, old: Option<HomeBox>) {
        let mut s = self.state();
        s.over = shown;
        s.old = s.old.take().or(old).filter(|_| shown);
    }

    /// Tell the main server whether this device could reach the box.
    fn tell(&self, b: &HomeBox, reached: bool, main: &SignIn) {
        let Some(server) = self.vault.main_server() else { return };
        let known = self.vault.note(NOTE_DEVICE).and_then(|v| v.as_str().map(String::from));
        let Some(id) = known.or_else(nonce) else { return };
        self.vault.set_note(NOTE_DEVICE, Some(json!(id)));
        let body = json!({
            "device_id": id, "device": self.device, "address": b.addresses.first().cloned().unwrap_or_default(),
            // A computer may be anywhere, so it doesn't count as being at
            // home where the main server can't tell.
            "reached": reached, "stays": false,
        });
        let url = format!("{server}/api/v1/outposts/{}/tried", b.id);
        if call("POST", &url, Some(&main.access), Some(&body), REQUEST_WAIT).is_ok_and(|r| r.status < 300) {
            self.state().told = !reached;
            self.vault.set_note(NOTE_MISSED, (!reached).then_some(json!(true)));
        }
    }

    /// Sign in on the box as the one who is signed in on the main server: the
    /// box makes a code, and the app approves it there. It says which box the
    /// code is for: a fake one could pass on a code of the main server, and be
    /// signed in there.
    fn sign_in(&self, at: &str, outpost: &str, main: &SignIn) -> Option<SignIn> {
        let server = self.vault.main_server()?;
        let code = call("POST", &format!("{at}/api/v1/auth/pair/code"), None, Some(&json!({})), REQUEST_WAIT).ok()?;
        let code = (code.status == 201 || code.status == 200).then(|| code.data())?;
        if code.get("on_main") != Some(&json!(true)) || outpost.is_empty() {
            return None;
        }
        let device_token = code.get("device_token")?.as_str()?.to_string();
        let claim = json!({ "pin": code.get("pin")?, "device_name": self.device, "outpost": outpost });
        let claimed = call("POST", &format!("{server}/api/v1/auth/pair/claim"), Some(&main.access), Some(&claim), REQUEST_WAIT);
        if !claimed.is_ok_and(|r| r.status == 200) {
            return None;
        }
        for _ in 0..SIGN_IN_TRIES {
            let got = call_as(Some(&self.device), "GET", &format!("{at}/api/v1/auth/pair/poll"), Some(&device_token), None, REQUEST_WAIT).ok()?;
            match got.status {
                200 => return SignIn::from_pair(&got.data(), now_ms()),
                202 => std::thread::sleep(POLL_WAIT), // the account is still on its way there
                _ => return None,
            }
        }
        None
    }
}

#[cfg(not(test))]
const POLL_WAIT: Duration = Duration::from_secs(1);
#[cfg(test)]
const POLL_WAIT: Duration = Duration::from_millis(5);

/// An address at which the box answers: `first` if it does so there in time,
/// and otherwise the quickest of the others.
fn find(b: &HomeBox, wait: Duration, allowed: fn(&str) -> bool, first: Option<&str>) -> Option<String> {
    let key = unhex(&b.key)?;
    let (tx, rx) = mpsc::channel();
    let mut first = first.filter(|f| b.addresses.iter().any(|a| a == f));
    for at in b.addresses.iter().filter(|a| allowed(a)).cloned() {
        let (tx, key, person) = (tx.clone(), key, b.person.clone());
        std::thread::spawn(move || {
            let ok = proves(&at, &key, &person, wait);
            let _ = tx.send((at, ok));
        });
    }
    drop(tx);
    let end = Instant::now() + wait;
    let mut other = None;
    loop {
        match rx.recv_timeout(end.saturating_duration_since(Instant::now())) {
            Ok((at, true)) if first.is_none_or(|f| f == at) => return Some(at),
            Ok((at, true)) => {
                other.get_or_insert(at);
            }
            Ok((at, false)) if first == Some(at.as_str()) => {
                if other.is_some() {
                    return other;
                }
                first = None;
            }
            Ok(_) => {}
            Err(_) => return other, // all of them have answered, or the time is up
        }
    }
}

/// Whether the server at an address is the box: another one in some other
/// network can have the same address, and is told nothing.
fn proves(at: &str, key: &[u8; 32], person: &str, wait: Duration) -> bool {
    let Some(n) = nonce() else { return false };
    let query: String = url::form_urlencoded::Serializer::new(String::new())
        .append_pair("person", person)
        .append_pair("at", at)
        .append_pair("nonce", &n)
        .finish();
    let Ok(r) = call("GET", &format!("{at}/api/v1/outpost/hello?{query}"), None, None, wait) else { return false };
    r.status == 200 && r.data().get("proof").and_then(Value::as_str) == Some(proof(key, person, at, &n).as_str())
}

fn proof(key: &[u8; 32], person: &str, at: &str, nonce: &str) -> String {
    let key = aws_lc_rs::hmac::Key::new(aws_lc_rs::hmac::HMAC_SHA256, key);
    hex(aws_lc_rs::hmac::sign(&key, format!("{PROOF}{person}\n{at}\n{nonce}").as_bytes()).as_ref())
}

/// Only addresses in a home: whatever the answer says, the app goes nowhere
/// else by itself.
pub fn is_home_address(a: &str) -> bool {
    let Ok(u) = url::Url::parse(a) else { return false };
    let private = match u.host() {
        Some(url::Host::Ipv4(ip)) => ip.is_private(),
        Some(url::Host::Ipv6(ip)) => (ip.segments()[0] & 0xfe00) == 0xfc00,
        _ => false,
    };
    // Nothing but scheme, address and port, as the server writes it.
    let bare = || format!("http://{}:{}", u.host_str().unwrap_or_default(), u.port_or_known_default().unwrap_or_default());
    u.scheme() == "http" && private && a == bare()
}

/// GET /api/v1/outposts/home.
fn ask(server: &str, access: &str) -> Result<Reply, ureq::Error> {
    call("GET", &format!("{server}/api/v1/outposts/home"), Some(access), None, REQUEST_WAIT)
}

/// The other end isn't trusted, or doesn't speak TLS: a request never gets
/// further.
fn is_tls(e: &ureq::Error) -> bool {
    match e {
        ureq::Error::Tls(_) | ureq::Error::Rustls(_) => true,
        ureq::Error::Io(io) => io.get_ref().is_some_and(|inner| inner.is::<rustls::Error>()),
        _ => false,
    }
}

/// The request didn't get as far as the server.
fn not_sent(e: &ureq::Error) -> bool {
    use std::io::ErrorKind::{ConnectionRefused, HostUnreachable, NetworkUnreachable};
    match e {
        e if is_tls(e) => true,
        ureq::Error::HostNotFound | ureq::Error::ConnectionFailed => true,
        ureq::Error::Timeout(ureq::Timeout::Resolve | ureq::Timeout::Connect) => true,
        ureq::Error::Io(io) => {
            matches!(io.kind(), ConnectionRefused | HostUnreachable | NetworkUnreachable) || crate::is_dns_failure(io)
        }
        _ => false,
    }
}

struct Reply {
    status: u16,
    /// It says that it is JSON.
    json: bool,
    body: Value,
}

impl Reply {
    /// The answer without its envelope.
    fn data(&self) -> Value {
        self.body.get("data").cloned().unwrap_or(Value::Null)
    }

    /// An error of an OnScreen server, and not of something in front of it.
    fn own_error(&self) -> bool {
        self.json && self.body.get("error").is_some()
    }
}

/// One request. Never follows a redirect, which would take a token or a code
/// somewhere else, and an error status is an answer like any other. A body
/// that isn't JSON is none.
fn call(method: &str, url: &str, bearer: Option<&str>, body: Option<&Value>, wait: Duration) -> Result<Reply, ureq::Error> {
    call_as(None, method, url, bearer, body, wait)
}

/// The same, with the name of this computer. The server notes it with the
/// sign-in that it makes or renews, for the list of signed-in devices. Only for
/// those: another server at the box's address isn't told who is asking.
fn call_as(
    device: Option<&str>,
    method: &str,
    url: &str,
    bearer: Option<&str>,
    body: Option<&Value>,
    wait: Duration,
) -> Result<Reply, ureq::Error> {
    let mut config = crate::tls::agent_builder()
        .max_redirects(0)
        .http_status_as_error(false)
        .timeout_connect(Some(wait.min(CONNECT_WAIT)))
        .timeout_global(Some(wait));
    // Plain http is only ever used in the home's own network, which a proxy
    // from the environment is somewhere outside of.
    if url.starts_with("http://") {
        config = config.proxy(None);
    }
    let agent = config.build().new_agent();
    let mut resp = if method == "POST" {
        let mut req = agent.post(url).header("Content-Type", "application/json");
        if let Some(t) = bearer {
            req = req.header("Authorization", format!("Bearer {t}"));
        }
        if let Some(d) = device {
            req = req.header("X-Device-Name", for_a_header(d));
        }
        req.send(body.map(Value::to_string).unwrap_or_default())?
    } else {
        let mut req = agent.get(url).header("Cache-Control", "no-store");
        if let Some(t) = bearer {
            req = req.header("Authorization", format!("Bearer {t}"));
        }
        if let Some(d) = device {
            req = req.header("X-Device-Name", for_a_header(d));
        }
        req.call()?
    };
    let status = resp.status().as_u16();
    let json = resp.headers().get("Content-Type").and_then(|v| v.to_str().ok()).is_some_and(|t| t.starts_with("application/json"));
    let text = resp.body_mut().with_config().limit(256 * 1024).read_to_string().unwrap_or_default();
    Ok(Reply { status, json, body: serde_json::from_str(&text).unwrap_or(Value::Null) })
}

/// A header takes plain letters only, and with others the request wouldn't be
/// sent at all.
fn for_a_header(name: &str) -> &str {
    if !name.is_empty() && name.bytes().all(|b| matches!(b, b' '..=b'~')) {
        name
    } else {
        "OnScreen"
    }
}

pub fn now_ms() -> u64 {
    std::time::SystemTime::now().duration_since(std::time::UNIX_EPOCH).map(|d| d.as_millis() as u64).unwrap_or(0)
}

/// 32 hexadecimal digits that nobody can guess.
fn nonce() -> Option<String> {
    let mut b = [0u8; 16];
    aws_lc_rs::rand::fill(&mut b).ok()?;
    Some(hex(&b))
}

fn hex(b: &[u8]) -> String {
    b.iter().map(|x| format!("{x:02x}")).collect()
}

fn unhex(s: &str) -> Option<[u8; 32]> {
    let mut out = [0u8; 32];
    if s.len() != 64 || !s.is_ascii() {
        return None;
    }
    for (i, b) in out.iter_mut().enumerate() {
        *b = u8::from_str_radix(&s[2 * i..2 * i + 2], 16).ok()?;
    }
    Some(out)
}

/// What to call this computer where people read it: "KITCHEN-PC (Windows)".
pub fn device_name() -> String {
    let os = match std::env::consts::OS {
        "windows" => "Windows",
        "macos" => "Mac",
        _ => "Linux",
    };
    let host = std::env::var("COMPUTERNAME")
        .ok()
        .or_else(|| std::fs::read_to_string("/proc/sys/kernel/hostname").ok())
        .map(|h| h.trim().to_string())
        .filter(|h| !h.is_empty() && h != "localhost");
    match host {
        Some(h) => format!("{} ({os})", h.chars().take(48).collect::<String>()),
        None => format!("OnScreen ({os})"),
    }
}

#[cfg(test)]
#[path = "home_test.rs"]
mod tests;
