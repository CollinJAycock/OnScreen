//! Tests of home.rs and tv_home.rs against two small servers in this process:
//! the main one and the box. The cases are those of the LG app's
//! lib/home.test.ts, and the ones that only a computer has.

use std::collections::HashMap;
use std::io::{BufRead, BufReader, Read, Write};
use std::net::{TcpListener, TcpStream};
use std::sync::{Arc, Mutex};
use std::time::{Duration, Instant};

use serde_json::{json, Value};

use super::*;
use crate::tv_home::{Act, TvShell};

const KEY: &str = "0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f";
/// It closes the connection in the place of an answer.
const LOST: u16 = 0;
/// What a proxy in front of a stopped server says, or a hotel's Wi-Fi.
const PAGE: &str = "<h1>Not here</h1>";
const DAY_MS: u64 = 24 * 60 * 60 * 1000;

#[derive(Clone, Debug)]
struct Seen {
    /// "POST /api/v1/auth/pair/claim"
    what: String,
    bearer: String,
    body: Value,
}

/// A server on this computer. It answers from `routes`, and "/outpost/hello"
/// with the proof for `key` if that is set.
struct Server {
    at: String,
    seen: Arc<Mutex<Vec<Seen>>>,
    routes: Arc<Mutex<HashMap<String, Vec<(u16, Value)>>>>,
    key: Arc<Mutex<Option<String>>>,
    /// How long it takes to answer (ms).
    slow: Arc<std::sync::atomic::AtomicU64>,
}

impl Server {
    fn start() -> Server {
        let listener = TcpListener::bind("127.0.0.1:0").unwrap();
        let s = Server {
            at: format!("http://{}", listener.local_addr().unwrap()),
            seen: Arc::default(),
            routes: Arc::default(),
            key: Arc::default(),
            slow: Arc::default(),
        };
        let (seen, routes, key, slow) = (s.seen.clone(), s.routes.clone(), s.key.clone(), s.slow.clone());
        std::thread::spawn(move || {
            for c in listener.incoming().flatten() {
                let (seen, routes, key, slow) = (seen.clone(), routes.clone(), key.clone(), slow.clone());
                std::thread::spawn(move || {
                    std::thread::sleep(Duration::from_millis(slow.load(std::sync::atomic::Ordering::SeqCst)));
                    answer(c, &seen, &routes, &key)
                });
            }
        });
        s
    }

    /// What it answers from now on; the last of them again and again.
    fn on(&self, what: &str, answers: &[(u16, Value)]) {
        self.routes.lock().unwrap().insert(what.into(), answers.to_vec());
    }

    fn calls(&self) -> Vec<String> {
        self.seen.lock().unwrap().iter().map(|s| s.what.clone()).collect()
    }

    fn count(&self, what: &str) -> usize {
        self.calls().iter().filter(|c| c.as_str() == what).count()
    }

    fn last(&self, what: &str) -> Seen {
        self.seen.lock().unwrap().iter().rev().find(|s| s.what == what).cloned().unwrap_or_else(|| panic!("no {what}"))
    }

    fn forget_calls(&self) {
        self.seen.lock().unwrap().clear();
    }
}

fn answer(
    mut c: TcpStream,
    seen: &Mutex<Vec<Seen>>,
    routes: &Mutex<HashMap<String, Vec<(u16, Value)>>>,
    key: &Mutex<Option<String>>,
) {
    let mut r = BufReader::new(c.try_clone().unwrap());
    let mut line = String::new();
    if r.read_line(&mut line).is_err() || line.is_empty() {
        return;
    }
    let mut parts = line.split_whitespace();
    let (method, target) = (parts.next().unwrap_or("").to_string(), parts.next().unwrap_or("").to_string());
    let (mut bearer, mut len) = (String::new(), 0usize);
    loop {
        let mut h = String::new();
        r.read_line(&mut h).unwrap();
        let h = h.trim();
        if h.is_empty() {
            break;
        }
        let (k, v) = h.split_once(':').unwrap();
        match k.to_ascii_lowercase().as_str() {
            "authorization" => bearer = v.trim().trim_start_matches("Bearer ").to_string(),
            "content-length" => len = v.trim().parse().unwrap(),
            "cookie" => panic!("a cookie"),
            _ => {}
        }
    }
    let mut body = vec![0u8; len];
    r.read_exact(&mut body).unwrap();
    let url = url::Url::parse(&format!("http://x{target}")).unwrap();
    let what = format!("{method} {}", url.path());
    seen.lock().unwrap().push(Seen { what: what.clone(), bearer, body: serde_json::from_slice(&body).unwrap_or(Value::Null) });
    let (status, data) = if url.path() == "/api/v1/outpost/hello" && key.lock().unwrap().is_some() {
        let q: HashMap<_, _> = url.query_pairs().into_owned().collect();
        let k = unhex(key.lock().unwrap().as_ref().unwrap()).unwrap();
        (200, json!({ "proof": proof(&k, &q["person"], &q["at"], &q["nonce"]) }))
    } else {
        let mut routes = routes.lock().unwrap();
        match routes.get_mut(&what) {
            Some(a) if a.len() > 1 => a.remove(0),
            Some(a) => a[0].clone(),
            None => (404, Value::Null),
        }
    };
    if status == LOST {
        return;
    }
    // Something in front of the server answers, or its own error has an "error".
    let html = data == PAGE;
    let extra = match status {
        300..=399 => format!("Location: {}\r\n", data.as_str().unwrap_or("/")),
        _ if html => "Content-Type: text/html\r\n".into(),
        _ => "Content-Type: application/json\r\n".into(),
    };
    let text = match status {
        _ if html => PAGE.to_string(),
        400.. => json!({ "error": { "code": "X" } }).to_string(),
        _ => json!({ "data": data }).to_string(),
    };
    let _ = write!(c, "HTTP/1.1 {status} X\r\n{extra}Content-Length: {}\r\nConnection: close\r\n\r\n{text}", text.len());
}

#[derive(Default)]
struct Kept {
    main: Option<String>,
    sign_ins: HashMap<&'static str, SignIn>,
    notes: HashMap<String, Value>,
}

/// What survives a restart of the app. `true`: the disk is full.
#[derive(Clone, Default)]
struct Memory(Arc<Mutex<Kept>>, bool);

fn name(slot: Slot) -> &'static str {
    if slot == Slot::Main { "main" } else { "box" }
}

impl Vault for Memory {
    fn main_server(&self) -> Option<String> {
        self.0.lock().unwrap().main.clone()
    }
    fn sign_in(&self, slot: Slot) -> Option<SignIn> {
        self.0.lock().unwrap().sign_ins.get(name(slot)).cloned()
    }
    fn keep(&self, slot: Slot, sign_in: Option<&SignIn>) {
        let mut k = self.0.lock().unwrap();
        match sign_in.filter(|_| !self.1) {
            Some(s) => k.sign_ins.insert(name(slot), s.clone()),
            None => k.sign_ins.remove(name(slot)),
        };
    }
    fn note(&self, name: &str) -> Option<Value> {
        self.0.lock().unwrap().notes.get(name).cloned()
    }
    fn set_note(&self, name: &str, value: Option<Value>) {
        let mut k = self.0.lock().unwrap();
        match value.filter(|_| !self.1) {
            Some(v) => k.notes.insert(name.into(), v),
            None => k.notes.remove(name),
        };
    }
}

fn pair(user: &str, n: u32) -> Value {
    json!({
        "access_token": format!("access-{user}-{n}"), "refresh_token": format!("refresh-{user}-{n}"), "asset_token": "asset",
        "user_id": user, "username": user, "is_admin": false,
    })
}

fn signed_in(user: &str, n: u32) -> SignIn {
    SignIn::from_pair(&pair(user, n), now_ms()).unwrap()
}

/// A child's profile that was opened with its PIN.
fn by_pin(user: &str) -> SignIn {
    SignIn { refresh: String::new(), ..signed_in(user, 1) }
}

struct World {
    main: Server,
    home: Server,
    kept: Memory,
}

fn here(a: &str) -> bool {
    a.starts_with("http://127.0.0.1:") || a.starts_with("http://10.255.255.1:")
}

impl World {
    /// anna is signed in on the main server, and the box is there.
    fn new() -> World {
        let w = World { main: Server::start(), home: Server::start(), kept: Memory::default() };
        w.kept.0.lock().unwrap().main = Some(w.main.at.clone());
        w.kept.keep(Slot::Main, Some(&signed_in("anna", 1)));
        w.main.on("GET /api/v1/outposts/home", &[(200, json!([w.answer(json!({}))]))]);
        w.main.on("POST /api/v1/outposts/o1/tried", &[(204, Value::Null)]);
        w.main.on("POST /api/v1/auth/pair/claim", &[(200, json!({}))]);
        w.main.on("POST /api/v1/auth/logout", &[(204, Value::Null)]);
        w.main.on("POST /api/v1/auth/refresh", &[(200, pair("anna", 2))]);
        w.main.on("GET /api/v1/system/capabilities", &[(200, json!({}))]);
        *w.home.key.lock().unwrap() = Some(KEY.into());
        w.home.on("POST /api/v1/auth/pair/code", &[(201, json!({ "pin": "123456", "device_token": "device", "on_main": true }))]);
        w.home.on("GET /api/v1/auth/pair/poll", &[(202, Value::Null), (200, pair("anna", 1))]);
        w.home.on("POST /api/v1/auth/logout", &[(204, Value::Null)]);
        w
    }

    /// The app is started (again).
    fn app(&self) -> Home<Memory> {
        Home::with_allowed(self.kept.clone(), "KITCHEN-PC (Windows)".into(), here)
    }

    /// One entry of the main server's answer. The first address is nobody's.
    fn answer(&self, over: Value) -> Value {
        let mut a = json!({ "id": "o1", "name": "Cabin", "key": KEY, "addresses": ["http://127.0.0.1:1", self.home.at], "near": true });
        for (k, v) in over.as_object().unwrap() {
            a[k] = v.clone();
        }
        a
    }

    fn homes(&self, over: Value) -> Vec<HomeAnswer> {
        serde_json::from_value(json!([self.answer(over)])).unwrap()
    }

    /// The app has learnt about the box, and shows it.
    fn on_box(&self) -> Home<Memory> {
        let app = self.app();
        assert!(app.look(self.homes(json!({}))).ready);
        app.change(Slot::Box).unwrap();
        assert_eq!(app.start().box_name.as_deref(), Some("Cabin"));
        app
    }

    fn box_is_off(&self) {
        // Its address is somebody else's now, who can't prove anything.
        *self.home.key.lock().unwrap() = None;
    }
}

fn until(what: &str, f: impl Fn() -> bool) {
    let end = Instant::now() + Duration::from_secs(5);
    while !f() {
        assert!(Instant::now() < end, "{what} didn't happen");
        std::thread::sleep(Duration::from_millis(5));
    }
}

#[test]
fn the_proof_is_the_one_that_the_server_makes() {
    // internal/linkshare/home_test.go, TestProve.
    let key = unhex("481e4d02c933a41dd29ee51089dd6ea94ec5fba514b1d25687578cf74a4411e0").unwrap();
    let got = proof(&key, "11111111-2222-4333-8444-555555555555", "http://192.168.1.20:7070", &"a1".repeat(16));
    assert_eq!(got, "e715a981f9acfbe238a8b5f30d237958b6b5e82be5ad38ee6385743018ca44f9");
    assert_eq!(unhex("0f"), None);
    assert_eq!(unhex(&"zz".repeat(32)), None);
}

#[test]
fn goes_only_to_addresses_in_a_home() {
    for a in ["http://192.168.1.20:7070", "http://10.0.0.1:80", "http://172.16.0.1:7070", "http://172.31.255.1:7070", "http://[fd00::7]:7070"] {
        assert!(is_home_address(a), "{a}");
    }
    for a in [
        "http://203.0.113.7:7070", "https://192.168.1.20:7070", "http://172.32.0.1:7070", "http://192.168.1.20:7070/x",
        "http://192.168.1.20", "http://nas:7070", "http://127.0.0.1:7070", "http://192.168.1.20.example.net:7070",
        "http://a@192.168.1.20:7070", "http://192.168.1.20:7070?x=1", "http://3232235796:7070", "http://100.100.1.1:7070",
        "http://[2001:db8::1]:7070", "http://[::ffff:203.0.113.7]:7070", "file:///etc/passwd", "",
    ] {
        assert!(!is_home_address(a), "{a}");
    }
}

#[test]
fn hears_of_it_signs_in_there_without_anybody_typing_and_uses_it_from_then_on() {
    let w = World::new();
    let app = w.app();
    let s = app.start();
    assert_eq!((s.server.as_deref(), s.box_name.as_deref(), s.changed), (Some(w.main.at.as_str()), None, false));
    assert!(w.home.calls().is_empty() && w.main.calls().is_empty(), "nothing is asked without a known box");

    assert_eq!(app.look(w.homes(json!({}))), Look { ready: true, usable: true, ..Look::default() });
    assert_eq!(app.active(), Slot::Main, "it is the page that decides when");
    // The code is approved only as one of this box's.
    let claim = w.main.last("POST /api/v1/auth/pair/claim");
    assert_eq!(claim.bearer, "access-anna-1");
    assert_eq!(claim.body, json!({ "pin": "123456", "device_name": "KITCHEN-PC (Windows)", "outpost": "o1" }));
    assert_eq!(w.home.last("GET /api/v1/auth/pair/poll").bearer, "device");
    // What the main server gave the app never goes to the box.
    assert!(w.home.seen.lock().unwrap().iter().all(|s| !s.bearer.contains("access-anna") && !s.body.to_string().contains("anna")));

    app.change(Slot::Box).unwrap();
    let s = app.start();
    assert_eq!((s.server.as_deref(), s.box_name.as_deref(), s.changed), (Some(w.home.at.as_str()), Some("Cabin"), true));
    assert_eq!(s.user.unwrap().user_id, "anna");
    assert!(!app.start().changed, "a reload");

    // Started again: at the box at once. Once is enough for signing in.
    let app = w.app();
    w.home.forget_calls();
    let s = app.start();
    assert_eq!((s.server.as_deref(), s.changed), (Some(w.home.at.as_str()), false));
    assert_eq!(w.home.calls(), ["GET /api/v1/outpost/hello"]);
}

#[test]
fn uses_the_main_server_when_the_box_does_not_answer_and_finds_it_without_internet() {
    let w = World::new();
    w.on_box();
    w.box_is_off();
    let app = w.app();
    let s = app.start();
    assert_eq!((s.server.as_deref(), s.box_name, s.changed), (Some(w.main.at.as_str()), None, true));
    assert_eq!(s.user.unwrap().user_id, "anna");
    // It is back, and the main server can't be reached.
    *w.home.key.lock().unwrap() = Some(KEY.into());
    w.kept.0.lock().unwrap().main = Some("http://127.0.0.1:1".into());
    assert_eq!(app.check(true).to, Some(Slot::Box));
    assert_eq!(w.app().start().server.as_deref(), Some(w.home.at.as_str()));
}

#[test]
fn does_not_wait_long_for_an_address_that_says_nothing() {
    // It takes the connection, and that's all.
    let silent = TcpListener::bind("127.0.0.1:0").unwrap();
    let at = format!("http://{}", silent.local_addr().unwrap());
    let b = HomeBox { id: "o1".into(), name: String::new(), key: KEY.into(), addresses: vec![at], person: "anna".into() };
    let from = Instant::now();
    assert_eq!(find(&b, FIND_WAIT, here, None), None);
    assert!(from.elapsed() < Duration::from_millis(2500), "{:?}", from.elapsed());
}

#[test]
fn says_nothing_to_another_server_at_the_same_address() {
    let w = World::new();
    *w.home.key.lock().unwrap() = Some("ab".repeat(32));
    assert!(!w.app().look(w.homes(json!({}))).ready);
    assert_eq!(w.kept.sign_in(Slot::Box), None);
    assert!(w.home.calls().iter().all(|c| c == "GET /api/v1/outpost/hello"), "{:?}", w.home.calls());
    // Nor to one that sends the app on to the box.
    let other = Server::start();
    other.on("GET /api/v1/outpost/hello", &[(302, json!(format!("{}/api/v1/outpost/hello", w.home.at)))]);
    w.home.forget_calls();
    assert!(!w.app().look(w.homes(json!({ "addresses": [other.at] }))).ready);
    assert!(w.home.calls().is_empty());
}

#[test]
fn approves_nothing_that_the_box_says_the_main_server_does_not_know() {
    let w = World::new();
    w.home.on("POST /api/v1/auth/pair/code", &[(201, json!({ "pin": "123456", "device_token": "device", "on_main": false }))]);
    assert!(!w.app().look(w.homes(json!({}))).ready);
    assert_eq!(w.main.count("POST /api/v1/auth/pair/claim"), 0);
}

#[test]
fn tells_the_main_server_that_this_device_cannot_reach_the_box_and_when_it_can_again() {
    let w = World::new();
    w.box_is_off();
    let app = w.app();
    app.look(w.homes(json!({ "near": null })));
    app.look(w.homes(json!({ "near": null })));
    assert_eq!(w.main.count("POST /api/v1/outposts/o1/tried"), 1);
    let said = w.main.last("POST /api/v1/outposts/o1/tried").body;
    let id = said["device_id"].as_str().unwrap().to_string();
    assert!(id.len() == 32 && id.chars().all(|c| c.is_ascii_hexdigit()));
    assert_eq!(said, json!({ "device_id": id, "device": "KITCHEN-PC (Windows)", "address": "http://127.0.0.1:1", "reached": false, "stays": false }));

    *w.home.key.lock().unwrap() = Some(KEY.into());
    let app = w.app();
    assert!(app.look(w.homes(json!({}))).ready);
    let said = w.main.last("POST /api/v1/outposts/o1/tried").body;
    assert_eq!((said["device_id"].as_str(), said["reached"].as_bool()), (Some(id.as_str()), Some(true)));
    w.main.forget_calls();
    app.look(w.homes(json!({})));
    assert_eq!(w.main.count("POST /api/v1/outposts/o1/tried"), 0);
}

#[test]
fn does_not_look_for_it_away_from_home() {
    let w = World::new();
    assert!(!w.app().look(w.homes(json!({ "near": false }))).ready);
    assert!(w.home.calls().is_empty() && w.main.calls().is_empty());
    assert_eq!(w.app().known_box().unwrap().name, "Cabin", "for the next time at home");
}

#[test]
fn forgets_a_box_that_is_gone_or_was_set_up_again() {
    let w = World::new();
    let app = w.on_box();
    // Set up again, with another key. The page is told to go.
    w.main.on("GET /api/v1/outposts/home", &[(200, json!([w.answer(json!({ "key": "cd".repeat(32) }))]))]);
    assert_eq!(app.look_from_box(), Look { leave: true, ..Look::default() });
    assert_eq!(w.kept.sign_in(Slot::Box), None);
    assert!(w.kept.sign_in(Slot::Main).is_some());
    app.change(Slot::Main).unwrap();
    assert_eq!(app.start().server.as_deref(), Some(w.main.at.as_str()));
    // And learnt anew.
    *w.home.key.lock().unwrap() = Some("cd".repeat(32));
    assert!(app.look(w.homes(json!({ "key": "cd".repeat(32) }))).ready);
    // Gone.
    assert_eq!(app.look(vec![]), Look::default());
    assert_eq!((app.known_box(), w.kept.sign_in(Slot::Box)), (None, None));
}

#[test]
fn never_as_somebody_else() {
    let w = World::new();
    drop(w.on_box());
    // ben signs in on the main server: the box goes on without anna.
    let app = w.app();
    app.keep_from(&format!("{}/api/v1", w.main.at), &signed_in("ben", 1));
    assert_eq!(w.kept.sign_in(Slot::Box), None);
    until("ending her session there", || w.home.count("POST /api/v1/auth/logout") == 1);
    assert_eq!(app.start().server.as_deref(), Some(w.main.at.as_str()));
    assert!(app.change(Slot::Box).is_err());
}

#[test]
fn a_childs_profile_on_the_box_does_not_end_up_in_the_parents_account() {
    let w = World::new();
    let app = w.on_box();
    app.keep_from(&format!("{}/api/v1", w.home.at), &by_pin("kid"));
    assert_eq!(w.kept.sign_in(Slot::Main), None, "the parent isn't signed in anywhere any more");
    until("ending the parent's session", || w.main.count("POST /api/v1/auth/logout") == 1);
    assert_eq!(w.main.last("POST /api/v1/auth/logout").body, json!({ "refresh_token": "refresh-anna-1" }));
    // It stays there, also when the box is gone for a moment, and approves nothing.
    assert_eq!(app.start().server.as_deref(), Some(w.home.at.as_str()));
    w.box_is_off();
    assert_eq!(app.check(true), Check::default());
    assert_eq!(app.look_from_box(), Look::default());
    // Its hour is over, or the app is started again: the main server, signed out.
    let again = w.app();
    assert_eq!(again.start().server.as_deref(), Some(w.main.at.as_str()));
    app.refused_by_box();
    app.change(Slot::Main).unwrap();
    let s = app.start();
    assert_eq!((s.server.as_deref(), s.user), (Some(w.main.at.as_str()), None));
}

#[test]
fn a_childs_profile_on_the_main_server_does_not_end_up_in_the_parents_account_either() {
    let w = World::new();
    drop(w.on_box());
    let app = w.app();
    w.box_is_off();
    app.start();
    *w.home.key.lock().unwrap() = Some(KEY.into());
    app.keep_from(&format!("{}/api/v1", w.main.at), &by_pin("kid"));
    assert_eq!(app.check(true), Check::default());
    w.home.forget_calls();
    assert!(!app.look(w.homes(json!({}))).ready);
    assert_eq!(w.home.count("POST /api/v1/auth/pair/code"), 0, "a PIN approves no code");
    assert_eq!(app.start().server.as_deref(), Some(w.main.at.as_str()));
}

#[test]
fn drops_a_sign_in_on_the_box_that_came_too_late() {
    let w = World::new();
    let app = Arc::new(w.app());
    // The box takes its time, and meanwhile ben signs in on the main server.
    w.home.on("GET /api/v1/auth/pair/poll", &[(202, Value::Null)]);
    let (looking, homes) = (app.clone(), w.homes(json!({})));
    let look = std::thread::spawn(move || looking.look(homes));
    until("the claim", || w.main.count("POST /api/v1/auth/pair/claim") == 1);
    app.keep_from(&w.main.at, &signed_in("ben", 1));
    w.home.on("GET /api/v1/auth/pair/poll", &[(200, pair("anna", 1))]);
    assert!(!look.join().unwrap().ready);
    assert_eq!(w.kept.sign_in(Slot::Box), None);
    assert_eq!(w.home.last("POST /api/v1/auth/logout").body, json!({ "refresh_token": "refresh-anna-1" }));
}

#[test]
fn when_only_the_box_refuses_the_sign_in_the_other_one_stays() {
    let w = World::new();
    let app = w.on_box();
    app.refused_by_box();
    app.change(Slot::Main).unwrap();
    let s = app.start();
    assert_eq!((s.server.as_deref(), s.user.map(|u| u.user_id)), (Some(w.main.at.as_str()), Some("anna".into())));
    // No second try in this run: the two could go back and forth for good.
    assert!(!app.look(w.homes(json!({}))).ready);
    assert!(w.app().look(w.homes(json!({}))).ready);
}

#[test]
fn renews_the_main_servers_sign_in_while_the_box_is_used() {
    let w = World::new();
    let app = w.on_box();
    w.main.forget_calls();
    let aged = |ms: u64| w.kept.keep(Slot::Main, Some(&SignIn { at: now_ms() - ms, ..signed_in("anna", 1) }));

    // Its access token works: nothing to renew.
    assert!(app.look_from_box().ready);
    // It has run out, but the renewal isn't due.
    aged(5 * 60 * 60 * 1000);
    app.look_from_box();
    assert_eq!(w.main.count("POST /api/v1/auth/refresh"), 0);
    // Due.
    aged(3 * DAY_MS);
    assert!(app.look_from_box().ready);
    assert_eq!(w.main.last("POST /api/v1/auth/refresh").body, json!({ "refresh_token": "refresh-anna-1" }));
    assert_eq!(w.main.last("GET /api/v1/outposts/home").bearer, "access-anna-2");
    assert_eq!(w.kept.sign_in(Slot::Main).unwrap().refresh, "refresh-anna-2");
    // Can't be reached, or has a bad day: later, with the same token.
    for status in [500, 503, 429] {
        aged(3 * DAY_MS);
        w.main.on("POST /api/v1/auth/refresh", &[(status, Value::Null)]);
        assert_eq!(app.look_from_box(), Look::default());
        assert_eq!(w.kept.sign_in(Slot::Main).unwrap().refresh, "refresh-anna-1");
    }
}

#[test]
fn signed_out_when_the_main_server_refuses_the_sign_in() {
    let w = World::new();
    let app = w.on_box();
    w.kept.keep(Slot::Main, Some(&SignIn { at: 0, ..signed_in("anna", 1) }));
    w.main.on("POST /api/v1/auth/refresh", &[(401, Value::Null)]);
    assert_eq!(app.look_from_box(), Look { leave: true, signed_out: true, ..Look::default() });
    assert_eq!((w.kept.sign_in(Slot::Main), w.kept.sign_in(Slot::Box)), (None, None));
    // The page goes on until nothing plays, and what it says about its tokens
    // meanwhile doesn't sign anybody in again.
    app.keep_from(&w.home.at, &signed_in("anna", 7));
    assert_eq!(w.kept.sign_in(Slot::Box), None);
    app.change(Slot::Main).unwrap();
    let s = app.start();
    assert_eq!((s.server.as_deref(), s.user), (Some(w.main.at.as_str()), None));
}

fn main_is_off(w: &World) {
    w.main.on("GET /api/v1/system/capabilities", &[(502, json!(PAGE))]);
}

// ── Without internet ────────────────────────────────────────────────────────

/// An hour after a child's profile was opened, or after signing out: the box is
/// there, and people can sign in on it.
#[test]
fn opens_the_box_to_sign_in_when_the_main_server_is_not_there() {
    for by_the_box in [true, false] {
        let w = World::new();
        let app = w.on_box();
        if by_the_box {
            app.keep_from(&w.home.at, &by_pin("kid"));
            app.leave_refused();
        } else {
            app.sign_out(Some(Slot::Box));
        }
        main_is_off(&w);
        for app in [app, w.app()] {
            let s = app.start();
            assert_eq!((s.server.as_deref(), s.user), (Some(w.home.at.as_str()), None));
            assert_eq!(app.slot_of(&w.home.at), Some(Slot::Box));
        }
        // Somebody signs in there, and is in their own account, and stays there.
        let app = w.app();
        app.start();
        app.keep_from(&w.home.at, &signed_in("ben", 1));
        assert_eq!(w.app().start().user.unwrap().user_id, "ben");
        assert_eq!(w.kept.sign_in(Slot::Main), None);
        // With the main server back, somebody who is signed out goes there.
        app.sign_out(Some(Slot::Box));
        w.main.on("GET /api/v1/system/capabilities", &[(200, json!({}))]);
        assert_eq!(w.app().start().server.as_deref(), Some(w.main.at.as_str()));
    }
}

#[test]
fn goes_on_with_a_childs_profile_after_a_restart_and_never_with_the_parents() {
    let w = World::new();
    w.on_box().keep_from(&w.home.at, &by_pin("kid"));
    assert_eq!(w.app().start().user.unwrap().user_id, "kid");
    main_is_off(&w);
    assert_eq!(w.app().start().user.unwrap().user_id, "kid");
}

#[test]
fn a_sign_in_on_the_box_is_somebody_elses_on_the_main_server() {
    let w = World::new();
    w.kept.keep(Slot::Main, Some(&signed_in("anna", 1)));
    w.kept.set_note(NOTE_BOX, Some(w.answer(json!({ "person": "anna" }))));
    main_is_off(&w);
    let app = w.app();
    assert_eq!(app.start().server.as_deref(), Some(w.home.at.as_str()));
    app.keep_from(&w.home.at, &signed_in("ben", 1));
    assert_eq!(w.kept.sign_in(Slot::Main), None, "ben doesn't get anna's account when the internet is back");
}

#[test]
fn only_another_main_server_forgets_the_box() {
    let w = World::new();
    let app = w.on_box();
    app.sign_out(None);
    app.drop_sign_ins();
    assert!(app.known_box().is_some());
    app.forget_all();
    main_is_off(&w);
    assert_eq!((app.known_box(), w.app().start().server.as_deref()), (None, Some(w.main.at.as_str())));
}

/// One request that failed says little.
#[test]
fn has_a_second_look_before_it_leaves_the_main_server() {
    let w = World::new();
    drop(w.on_box());
    let app = w.app();
    w.box_is_off();
    app.start();
    *w.home.key.lock().unwrap() = Some(KEY.into());
    assert_eq!(app.check(true), Check { to: None, later: true });
    assert_eq!(app.check(false), Check { to: None, later: true });
    main_is_off(&w);
    assert_eq!(app.check(false), Check { to: None, later: true }, "nobody said that something is wrong");
    assert_eq!(app.check(true), Check { to: Some(Slot::Box), later: false });
}

#[test]
fn stays_at_the_address_that_works() {
    let w = World::new();
    let app = w.on_box();
    let other = Server::start();
    *other.key.lock().unwrap() = Some(KEY.into());
    w.kept.set_note(NOTE_BOX, Some(w.answer(json!({ "addresses": [other.at, w.home.at], "person": "anna" }))));
    // The one in use is the slower one now.
    w.home.slow.store(400, std::sync::atomic::Ordering::SeqCst);
    for _ in 0..5 {
        assert_eq!(app.check(true), Check::default());
    }
    w.box_is_off();
    assert_eq!(app.check(true).to, Some(Slot::Box));
    app.change(Slot::Box).unwrap();
    assert_eq!(app.start().server.as_deref(), Some(other.at.as_str()));
}

// ── Renewals whose answer is lost ───────────────────────────────────────────

fn due(w: &World) {
    w.kept.keep(Slot::Main, Some(&SignIn { at: 0, ..signed_in("anna", 1) }));
    w.main.forget_calls();
}

#[test]
fn tries_a_renewal_again_at_once_when_its_answer_is_lost() {
    // The request never got through: the second try works.
    let w = World::new();
    let app = w.on_box();
    due(&w);
    w.main.on("POST /api/v1/auth/refresh", &[(LOST, Value::Null), (200, pair("anna", 2))]);
    assert!(app.look_from_box().ready);
    assert_eq!(w.kept.sign_in(Slot::Main).unwrap().refresh, "refresh-anna-2");
    // It did, and the server refuses the old token now. That is over on this
    // device. The box isn't, and nor is anybody's other device.
    due(&w);
    w.main.on("POST /api/v1/auth/refresh", &[(LOST, Value::Null), (401, Value::Null)]);
    assert_eq!(app.look_from_box(), Look::default());
    assert_eq!(w.main.count("POST /api/v1/auth/refresh"), 2);
    assert_eq!(w.kept.sign_in(Slot::Main), None);
    assert!(w.kept.sign_in(Slot::Box).is_some());
    assert_eq!(app.check(true), Check::default());
    assert_eq!(w.app().start().user.unwrap().user_id, "anna");
}

#[test]
fn does_not_use_the_old_token_hours_later() {
    let w = World::new();
    let app = w.on_box();
    due(&w);
    w.main.on("POST /api/v1/auth/refresh", &[(LOST, Value::Null)]);
    app.look_from_box();
    let tries = w.main.count("POST /api/v1/auth/refresh");
    assert_eq!(tries, 1 + RENEW_AGAIN.len());
    // The app is started again: soon after, it may ask once more.
    w.main.on("POST /api/v1/auth/refresh", &[(200, pair("anna", 2))]);
    let soon = w.app();
    soon.start();
    let kept = w.kept.0.lock().unwrap().notes.clone();
    assert!(kept.contains_key(NOTE_RENEWING));
    // Hours later it doesn't.
    w.kept.set_note(NOTE_RENEWING, Some(json!(now_ms() - 3 * 60 * 60 * 1000)));
    let later = w.app();
    later.start();
    later.look_from_box();
    assert_eq!(w.main.count("POST /api/v1/auth/refresh"), tries);
    assert_eq!((w.kept.sign_in(Slot::Main), later.active()), (None, Slot::Box));
}

#[test]
fn nor_does_the_page_get_such_a_token() {
    let w = World::new();
    let app = w.on_box();
    due(&w);
    w.main.on("POST /api/v1/auth/refresh", &[(LOST, Value::Null)]);
    app.look_from_box();
    app.change(Slot::Main).unwrap();
    assert_eq!(app.start().user, None);
    assert_eq!(w.kept.sign_in(Slot::Main), None);
}

#[test]
fn a_renewal_that_was_never_sent_is_no_reason_to_doubt() {
    let w = World::new();
    let app = w.on_box();
    due(&w);
    w.kept.0.lock().unwrap().main = Some("http://127.0.0.1:1".into());
    assert_eq!(app.look_from_box(), Look::default());
    assert!(w.kept.sign_in(Slot::Main).is_some() && w.kept.note(NOTE_RENEWING).is_none());
}

#[test]
fn renews_nothing_while_the_app_is_closing_and_waits_for_what_is_under_way() {
    let w = World::new();
    let app = Arc::new(w.on_box());
    due(&w);
    w.main.slow.store(500, std::sync::atomic::Ordering::SeqCst);
    let looking = app.clone();
    let look = std::thread::spawn(move || looking.look_from_box());
    until("the renewal", || w.kept.note(NOTE_RENEWING).is_some());
    app.close();
    assert_eq!(w.kept.sign_in(Slot::Main).unwrap().refresh, "refresh-anna-2");
    look.join().unwrap();
    due(&w);
    app.look_from_box();
    assert_eq!(w.main.count("POST /api/v1/auth/refresh"), 0);
}

/// A proxy in front of a main server that is down answers for it, and just then
/// the box is needed.
#[test]
fn only_the_main_server_itself_says_that_there_is_no_box() {
    let w = World::new();
    let app = w.on_box();
    let aged = || w.kept.keep(Slot::Main, Some(&SignIn { at: 0, ..signed_in("anna", 1) }));
    for (status, body) in
        [(404, json!(PAGE)), (200, json!(PAGE)), (200, json!({})), (200, json!([{ "id": "o1" }])), (502, json!(PAGE)), (500, Value::Null)]
    {
        w.main.on("GET /api/v1/outposts/home", &[(status, body)]);
        assert_eq!(app.look_from_box(), Look::default(), "{status}");
        assert!(app.known_box().is_some() && w.kept.sign_in(Slot::Box).is_some(), "{status}");
    }
    // Nor that the sign-in is over.
    for (status, body) in [(401, json!(PAGE)), (403, json!(PAGE)), (200, json!(PAGE))] {
        aged();
        w.main.on("POST /api/v1/auth/refresh", &[(status, body)]);
        assert_eq!(app.look_from_box(), Look::default(), "{status}");
        assert_eq!(w.kept.sign_in(Slot::Main).unwrap().refresh, "refresh-anna-1");
    }
    // It is back, and an older version now: that is an answer.
    w.kept.keep(Slot::Main, Some(&signed_in("anna", 1)));
    w.main.on("GET /api/v1/outposts/home", &[(404, Value::Null)]);
    assert!(app.look_from_box().leave);
    assert_eq!(app.known_box(), None);
}

#[test]
fn the_box_proves_itself_again_before_it_is_told_anything() {
    let w = World::new();
    let app = w.on_box();
    assert!(app.may_ask(&w.home.at));
    w.home.forget_calls();
    assert!(app.may_ask(&w.home.at));
    assert!(w.home.calls().is_empty(), "a few seconds ago");
    assert!(app.proves_now(BUSY_WAIT));
    assert_eq!(w.home.calls(), ["GET /api/v1/outpost/hello"]);
    // The laptop slept, and somebody else's device has that address here.
    app.state().proven_at -= 60_000;
    w.box_is_off();
    w.home.forget_calls();
    assert!(!app.may_ask(&w.home.at));
    assert!(!app.may_ask(&w.home.at), "nor a moment later");
    assert!(w.home.calls().iter().all(|c| c == "GET /api/v1/outpost/hello"));
    // A child's profile on the box: the key is the parent's, and works for it.
    *w.home.key.lock().unwrap() = Some(KEY.into());
    app.keep_from(&w.home.at, &by_pin("kid"));
    assert!(app.proves_now(BUSY_WAIT));
    // Nobody has to prove anything on the main server.
    w.home.forget_calls();
    assert!(app.may_ask(&format!("{}/media/stream/1", w.main.at)) && w.home.calls().is_empty());
}

#[test]
fn is_worth_another_look_only_when_there_is_a_box_with_a_sign_in() {
    let w = World::new();
    drop(w.on_box());
    w.box_is_off();
    let app = w.app();
    assert_eq!(app.look(w.homes(json!({}))), Look { usable: true, ..Look::default() });
    assert_eq!(app.look(w.homes(json!({ "near": false }))), Look { usable: true, ..Look::default() });
    *w.home.key.lock().unwrap() = Some(KEY.into());
    assert_eq!(app.look(w.homes(json!({}))), Look { ready: true, usable: true, ..Look::default() });
    assert_eq!(app.look(vec![]), Look::default());
}

/// Two films at once and a scan: its answer takes longer than the app would
/// wait for it at the start.
#[test]
fn a_box_that_is_only_busy_is_not_left() {
    let w = World::new();
    let app = w.on_box();
    w.home.slow.store(2000, std::sync::atomic::Ordering::SeqCst);
    assert_eq!(app.check(true), Check::default());
    assert!(app.proves_now(BUSY_WAIT));
    // The start doesn't wait so long.
    assert_eq!(w.app().start().server.as_deref(), Some(w.main.at.as_str()));
}

#[test]
fn a_full_disk_breaks_nothing() {
    let w = World::new();
    let full = Memory(w.kept.0.clone(), true);
    let app = Home::with_allowed(full, "KITCHEN-PC (Windows)".into(), here);
    for _ in 0..2 {
        assert_eq!(app.look(w.homes(json!({}))), Look::default());
        assert_eq!(app.check(true), Check::default());
    }
    assert_eq!(app.start().server.as_deref(), Some(w.main.at.as_str()));
}

#[test]
fn never_two_uses_of_one_refresh_token() {
    let w = World::new();
    let app = Arc::new(w.on_box());
    w.kept.keep(Slot::Main, Some(&SignIn { at: 0, ..signed_in("anna", 1) }));
    w.main.forget_calls();
    // The page goes back to the main server while the renewal is on its way.
    let looking = app.clone();
    let look = std::thread::spawn(move || looking.look_from_box());
    until("the renewal", || w.main.count("POST /api/v1/auth/refresh") == 1);
    app.change(Slot::Main).unwrap();
    // By then the new one is there for it.
    assert_eq!(w.kept.sign_in(Slot::Main).unwrap().refresh, "refresh-anna-2");
    look.join().unwrap();
    // From here on the page renews it, and nobody else.
    w.kept.keep(Slot::Main, Some(&SignIn { at: 0, ..signed_in("anna", 2) }));
    app.look_from_box();
    assert!(matches!(app.renew_main(&w.main.at), Renewed::Failed));
    assert_eq!(w.main.count("POST /api/v1/auth/refresh"), 1);
}

#[test]
fn tokens_go_to_the_server_that_they_are_from() {
    let w = World::new();
    let app = w.on_box();
    // A renewal that was under way on the main server when the app changed.
    app.keep_from(&format!("{}/api/v1", w.main.at), &signed_in("anna", 5));
    app.keep_from(&format!("{}/api/v1", w.home.at), &signed_in("anna", 6));
    app.keep_from("http://127.0.0.1:1/api/v1", &signed_in("anna", 7));
    assert_eq!(w.kept.sign_in(Slot::Main).unwrap().refresh, "refresh-anna-5");
    assert_eq!(w.kept.sign_in(Slot::Box).unwrap().refresh, "refresh-anna-6");
}

#[test]
fn signs_out_on_both() {
    let w = World::new();
    let app = w.on_box();
    app.sign_out(None);
    until("ending the main server's session", || w.main.count("POST /api/v1/auth/logout") == 1);
    assert_eq!((w.kept.sign_in(Slot::Main), w.kept.sign_in(Slot::Box)), (None, None));
    let s = app.start();
    assert_eq!((s.server.as_deref(), s.changed, s.user), (Some(w.main.at.as_str()), true, None));

    // The other way round, the box has to prove itself before it is told.
    let w = World::new();
    drop(w.on_box());
    w.home.forget_calls();
    w.app().sign_out(None);
    until("ending the box's session", || w.home.count("POST /api/v1/auth/logout") == 1);
    assert_eq!(w.home.calls()[0], "GET /api/v1/outpost/hello");
}

#[test]
fn follows_the_box_to_another_address() {
    let w = World::new();
    let app = w.on_box();
    assert_eq!(app.check(true), Check::default());
    let moved = Server::start();
    *moved.key.lock().unwrap() = Some(KEY.into());
    w.box_is_off();
    w.kept.set_note(NOTE_BOX, Some(w.answer(json!({ "addresses": [w.home.at, moved.at], "person": "anna" }))));
    assert_eq!(app.check(true).to, Some(Slot::Box));
    app.change(Slot::Box).unwrap();
    assert_eq!(app.start().server.as_deref(), Some(moved.at.as_str()));
}

#[test]
fn leaves_the_box_alone_for_a_while_when_the_page_cannot_use_it() {
    let w = World::new();
    let app = w.on_box();
    app.avoid_box();
    app.change(Slot::Main).unwrap();
    assert_eq!(app.start().box_name, None);
    assert_eq!(app.check(true), Check::default());
    assert_eq!(app.start().box_name, None);
}

// ── The TV app's page (tv_home.rs) ──────────────────────────────────────────

fn tv(w: &World) -> TvShell<Memory> {
    TvShell::new(w.app(), |_| true)
}

fn say(acts: &[Act]) -> Value {
    match acts {
        [Act::Say(v)] => v.clone(),
        other => panic!("{other:?}"),
    }
}

fn param(shell: &TvShell<Memory>, k: &str) -> Option<String> {
    shell.page_params().into_iter().find(|(n, _)| *n == k).map(|(_, v)| v)
}

/// The page on the main server has asked it, and moves.
fn tv_on_box(w: &World) -> TvShell<Memory> {
    w.kept.keep(Slot::Main, None); // the TV app's page has it, not the app
    let shell = tv(w);
    let look = json!({ "op": "look", "pair": pair("anna", 1), "at": now_ms(), "homes": [w.answer(json!({}))] });
    assert_eq!(say(&shell.handle(&look)), json!({ "op": "ready", "ready": true, "keep": true }));
    assert_eq!(shell.handle(&json!({ "op": "tokens", "pair": pair("anna", 2), "at": now_ms() })), vec![]);
    assert_eq!(shell.handle(&json!({ "op": "move" })), vec![Act::Go(Slot::Box)]);
    shell
}

#[test]
fn a_tv_page_without_a_box_isnt_troubled() {
    let w = World::new();
    w.kept.keep(Slot::Main, None);
    let shell = tv(&w);
    assert_eq!(shell.page_params(), vec![("home", "1".to_string())]);
    assert_eq!(shell.handle(&json!({ "op": "tokens", "pair": pair("anna", 1), "at": 1 })), vec![]);
    let look = json!({ "op": "look", "pair": pair("anna", 1), "at": 1, "homes": [] });
    assert_eq!(shell.handle(&look), vec![]);
    assert_eq!(w.kept.sign_in(Slot::Main), None, "its sign-in stays its own");
}

#[test]
fn a_tv_page_of_the_box_gets_its_sign_in_and_never_the_other_one() {
    let w = World::new();
    let shell = tv_on_box(&w);
    assert_eq!((param(&shell, "signin").as_deref(), param(&shell, "box").as_deref()), (Some("1"), Some("Cabin")));
    let hello = say(&shell.handle(&json!({ "op": "hello" })));
    assert_eq!((&hello["pair"]["access_token"], &hello["out"], &hello["keep"]), (&json!("access-anna-1"), &json!(false), &json!(true)));
    // And what it needs to ask the box for its proof, later on.
    assert_eq!(hello["prove"], json!({ "key": KEY, "person": "anna", "at": w.home.at }));
    assert_eq!(w.kept.sign_in(Slot::Main).unwrap().access, "access-anna-2");
    // It says when it has renewed it, and the next start has the new one. (The
    // web view on Windows writes the time like this.)
    shell.handle(&json!({ "op": "tokens", "pair": pair("anna", 9), "at": 1.798742904433e12 }));
    assert_eq!(w.kept.sign_in(Slot::Box).unwrap().at, 1_798_742_904_433);
    let shell = tv(&w);
    shell.decide();
    assert_eq!(say(&shell.handle(&json!({ "op": "hello" })))["pair"]["refresh_token"], "refresh-anna-9");
}

#[test]
fn a_tv_page_comes_back_with_what_was_renewed_meanwhile() {
    let w = World::new();
    let shell = tv_on_box(&w);
    w.kept.keep(Slot::Main, Some(&SignIn { at: 0, ..signed_in("anna", 1) }));
    assert_eq!(shell.look_from_box(), vec![]);
    w.box_is_off();
    assert_eq!(say(&shell.handle(&json!({ "op": "check" }))), json!({ "op": "leave", "gone": true }));
    assert_eq!(shell.handle(&json!({ "op": "idle" })), vec![Act::Go(Slot::Main)]);
    assert_eq!((param(&shell, "signin").as_deref(), param(&shell, "box")), (Some("1"), None));
    let hello = say(&shell.handle(&json!({ "op": "hello" })));
    assert_eq!(hello["pair"]["refresh_token"], "refresh-anna-2");
}

#[test]
fn a_tv_page_stays_where_it_is_when_the_main_server_is_not_there_either() {
    let w = World::new();
    let shell = tv_on_box(&w);
    w.box_is_off();
    w.main.on("GET /api/v1/system/capabilities", &[(502, Value::Null)]);
    assert_eq!(shell.handle(&json!({ "op": "check" })), vec![]);
}

/// Where the box was when its plug was pulled: something that still takes the
/// connection and never answers, and an address where nothing does.
#[test]
fn a_box_that_vanished_is_noticed_soon() {
    let w = World::new();
    let shell = tv_on_box(&w);
    let silent = TcpListener::bind("127.0.0.1:0").unwrap();
    for at in [format!("http://{}", silent.local_addr().unwrap()), "http://10.255.255.1:7070".to_string()] {
        w.kept.set_note(NOTE_BOX, Some(w.answer(json!({ "addresses": [at], "person": "anna" }))));
        let from = Instant::now();
        // Several requests of the page wait for it: one of them looks.
        let said: Vec<_> = std::thread::scope(|s| {
            let all: Vec<_> = (0..4).map(|_| s.spawn(|| shell.handle(&json!({ "op": "check" })))).collect();
            all.into_iter().map(|t| t.join().unwrap()).filter(|a| !a.is_empty()).collect()
        });
        assert_eq!(said, vec![vec![Act::Say(json!({ "op": "leave", "gone": true }))]], "{at}");
        assert!(from.elapsed() < BUSY_WAIT + Duration::from_millis(500), "{at}: {:?}", from.elapsed());
        // The same for the desktop UI.
        let from = Instant::now();
        assert_eq!(shell.home.check(true).to, Some(Slot::Main));
        assert!(from.elapsed() < BUSY_WAIT + Duration::from_millis(500), "{at}: {:?}", from.elapsed());
    }
}

#[test]
fn signing_out_on_a_tv_page_of_the_box_counts_for_both() {
    let w = World::new();
    let shell = tv_on_box(&w);
    assert_eq!(shell.handle(&json!({ "op": "signedOut", "rejected": false })), vec![Act::Go(Slot::Main)]);
    until("ending the main server's session", || w.main.count("POST /api/v1/auth/logout") == 1);
    // The main server's page has the old one in its own storage, and is told so once.
    assert_eq!(param(&shell, "signin").as_deref(), Some("1"));
    let hello = say(&shell.handle(&json!({ "op": "hello" })));
    assert_eq!((&hello["out"], &hello["pair"]), (&json!(true), &Value::Null));
    assert_eq!((param(&shell, "signin"), param(&shell, "known").as_deref()), (None, Some("1")));
}

#[test]
fn a_tv_page_that_changes_the_server_isnt_replaced_before() {
    let w = World::new();
    let shell = tv_on_box(&w);
    // "Forget server": the page signs out, and asks for the server screen next.
    assert_eq!(shell.handle(&json!({ "op": "signedOut", "rejected": false, "leaving": true })), vec![]);
    assert_eq!(shell.home.active(), Slot::Box, "it is still the page that is listened to");
    shell.forget_server();
    assert_eq!((shell.home.known_box(), w.kept.sign_in(Slot::Main)), (None, None));
    // The main server's page, which wasn't there, has to be told. When it was
    // itself, the next server's page has nothing to hear.
    let shell = tv(&w);
    assert_eq!(param(&shell, "signin").as_deref(), Some("1"));
    shell.handle(&json!({ "op": "signedOut", "rejected": false, "leaving": true }));
    shell.forget_server();
    assert_eq!(shell.page_params(), vec![("home", "1".to_string())]);
}

/// The user pressed "Sign out" just when the shell opened the other page.
#[test]
fn a_tv_page_that_was_just_replaced_signs_out_on_both() {
    let w = World::new();
    let shell = tv_on_box(&w);
    shell.handle(&json!({ "op": "idle" }));
    assert_eq!(shell.handle(&json!({ "op": "move" })), vec![Act::Go(Slot::Box)]);
    shell.signed_out_late();
    until("ending the box's session", || w.home.count("POST /api/v1/auth/logout") == 1);
    assert_eq!((w.kept.sign_in(Slot::Main), w.kept.sign_in(Slot::Box)), (None, None));
    assert_eq!(say(&shell.handle(&json!({ "op": "hello" })))["out"], true);
}

/// The server screen is a page of the desktop UI, whose own sign-in may be over.
#[test]
fn nobody_is_signed_in_where_another_server_is_entered() {
    let w = World::new();
    w.kept.keep(Slot::Main, Some(&signed_in("anna", 1)));
    let s = w.app().start_on_main(true);
    assert_eq!((s.server.as_deref(), s.changed, s.user), (Some(w.main.at.as_str()), true, None));
    assert!(!w.app().start_on_main(false).changed);
}

#[test]
fn a_tv_page_of_the_box_has_people_sign_in_there_without_internet() {
    let w = World::new();
    let shell = tv_on_box(&w);
    main_is_off(&w);
    assert_eq!(say(&shell.handle(&json!({ "op": "signedOut", "rejected": false }))), json!({ "op": "login" }));
    // The same after a restart. What the page has in its own storage is over.
    let shell = tv(&w);
    shell.decide();
    assert_eq!((shell.home.active(), param(&shell, "signin").as_deref()), (Slot::Box, Some("1")));
    let hello = say(&shell.handle(&json!({ "op": "hello" })));
    assert_eq!((&hello["out"], &hello["pair"]), (&json!(true), &Value::Null));
    assert!(hello["prove"].is_object());
    // anna's page of the main server isn't ben's later on.
    shell.handle(&json!({ "op": "tokens", "pair": pair("ben", 1), "at": now_ms() }));
    let shell = tv(&w);
    shell.decide();
    assert_eq!(say(&shell.handle(&json!({ "op": "hello" })))["pair"]["user_id"], "ben");
    w.box_is_off();
    w.main.on("GET /api/v1/system/capabilities", &[(200, json!({}))]);
    shell.decide();
    assert_eq!(shell.home.active(), Slot::Main);
    assert_eq!(say(&shell.handle(&json!({ "op": "hello" })))["out"], true);
}

#[test]
fn a_tv_page_of_the_main_server_is_told_that_what_it_has_was_renewed_and_lost() {
    let w = World::new();
    let shell = tv_on_box(&w);
    due(&w);
    w.main.on("POST /api/v1/auth/refresh", &[(LOST, Value::Null), (401, Value::Null)]);
    assert_eq!(shell.look_from_box(), vec![]);
    shell.handle(&json!({ "op": "idle" }));
    assert_eq!(say(&shell.handle(&json!({ "op": "hello" })))["out"], true);
}

#[test]
fn a_tv_page_that_signs_out_during_the_first_look_isnt_signed_in_on_the_box() {
    let w = World::new();
    w.kept.keep(Slot::Main, None);
    let shell = tv(&w);
    w.home.on("GET /api/v1/auth/pair/poll", &[(202, Value::Null)]);
    let look = json!({ "op": "look", "pair": pair("anna", 1), "at": now_ms(), "homes": [w.answer(json!({}))] });
    std::thread::scope(|s| {
        let look = s.spawn(|| shell.handle(&look));
        until("the claim", || w.main.count("POST /api/v1/auth/pair/claim") == 1);
        assert_eq!(shell.handle(&json!({ "op": "signedOut", "rejected": false })), vec![]);
        w.home.on("GET /api/v1/auth/pair/poll", &[(200, pair("anna", 1))]);
        assert_eq!(look.join().unwrap(), vec![]);
    });
    assert_eq!((w.kept.sign_in(Slot::Main), w.kept.sign_in(Slot::Box)), (None, None));
    let again = tv(&w);
    again.decide();
    assert_eq!(again.home.active(), Slot::Main);
    // Both came at once, and the first takes longer.
    w.main.forget_calls();
    let (look, out) = (json!({ "op": "look", "pair": pair("anna", 1), "at": now_ms(), "homes": [w.answer(json!({}))] }), json!({ "op": "signedOut" }));
    again.hear(&look);
    again.hear(&out);
    again.answer(&out);
    assert_eq!(again.answer(&look), vec![]);
    assert_eq!((w.kept.sign_in(Slot::Main), w.main.count("POST /api/v1/auth/pair/claim")), (None, 0));
}

#[test]
fn a_tv_page_that_the_box_refuses_goes_back_signed_in() {
    let w = World::new();
    let shell = tv_on_box(&w);
    assert_eq!(shell.handle(&json!({ "op": "signedOut", "rejected": true })), vec![Act::Go(Slot::Main)]);
    let hello = say(&shell.handle(&json!({ "op": "hello" })));
    assert_eq!((&hello["out"], &hello["pair"]["access_token"]), (&json!(false), &json!("access-anna-2")));
}

#[test]
fn a_tv_page_is_signed_out_when_the_main_server_says_so() {
    let w = World::new();
    let shell = tv_on_box(&w);
    w.kept.keep(Slot::Main, Some(&SignIn { at: 0, ..signed_in("anna", 1) }));
    w.main.on("POST /api/v1/auth/refresh", &[(401, Value::Null)]);
    assert_eq!(say(&shell.look_from_box()), json!({ "op": "leave" }));
    shell.handle(&json!({ "op": "idle" }));
    assert_eq!(say(&shell.handle(&json!({ "op": "hello" })))["out"], true);
}

#[test]
fn a_box_without_a_tv_app_is_none_for_the_tv_page() {
    let w = World::new();
    let shell = TvShell::new(w.app(), |_| false);
    let look = json!({ "op": "look", "pair": pair("anna", 1), "at": now_ms(), "homes": [w.answer(json!({}))] });
    assert_eq!(say(&shell.handle(&look))["ready"], false);
    shell.decide();
    assert_eq!(shell.home.active(), Slot::Main);
}

#[test]
fn only_the_servers_own_page_is_talked_to() {
    let s = crate::tv_home::say_script("http://192.168.1.20:7070", &json!({ "op": "leave" }));
    assert!(s.starts_with("location.origin === \"http://192.168.1.20:7070\" && "), "{s}");
}
