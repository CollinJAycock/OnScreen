"""The box at home (onscreen/home.py, kodi/servers.py), against two fake
servers: the main one and the box. The cases of the LG app's
(clients/webos/src/lib/home.test.ts), and what is Kodi's own: folders and
favourites whose URLs are from the other server, and sign-ins that more than
one interpreter uses."""

import ipaddress
import json
import re
import socket
import threading
import time
import urllib.parse

import pytest
from conftest import FakeOnScreen

from resources.lib.onscreen import api, artproxy, home

KEY = "0f" * 32
BASE = "plugin://plugin.video.onscreen/"
HUB = ("GET", "/api/v1/hub")


def pair(user, n=1):
    return {
        "access_token": "access-%s-%s" % (user, n),
        "refresh_token": "refresh-%s-%s" % (user, n),
        "asset_token": "asset-%s" % n,
        "user_id": user,
        "username": user,
    }


class Pair:
    """A main server and a box, and what they were asked."""

    def __init__(self):
        self.main, self.box = FakeOnScreen(), FakeOnScreen()
        self.key = KEY  # what the server at the box's address proves with
        self.user = None  # whom the box signs in
        self.on_main = True
        self.polls = 0
        self.homes = [self.home()]
        m, b = self.main.routes, self.box.routes
        m[("GET", "/api/v1/outposts/home")] = self._homes
        m[("POST", "/api/v1/auth/pair/claim")] = self._claim
        m[("POST", "/api/v1/outposts/o1/tried")] = (204, None)
        b[("GET", "/api/v1/outpost/hello")] = self._hello
        b[("POST", "/api/v1/auth/pair/code")] = self._code
        b[("GET", "/api/v1/auth/pair/poll")] = self._poll
        for r in (m, b):
            r[("POST", "/api/v1/auth/logout")] = (204, None)

    def home(self, **over):
        return dict({"id": "o1", "name": "Cabin", "key": KEY, "addresses": [self.box.url], "near": True}, **over)

    def _homes(self, _req):
        return (self.homes, {"error": "not found"}) if isinstance(self.homes, int) else (200, {"data": self.homes})

    def _claim(self, _req):
        self.user = "anna"
        return 200, {"data": {"status": "claimed"}}

    def _hello(self, req):
        q = req.query
        return 200, {"data": {"proof": home.proof(self.key, q["person"], q["at"], q["nonce"])}}

    def _code(self, _req):
        return 201, {"data": {"pin": "123456", "device_token": "device", "on_main": self.on_main}}

    def _poll(self, _req):
        self.polls += 1
        if self.polls < 2 or not self.user:
            return 202, {"status": "pending"}
        return 200, {"data": pair(self.user)}

    def asked(self, server, path):
        return [r for r in server.requests if r.path == path]

    def told(self):
        return [r.json() for r in self.asked(self.main, "/api/v1/outposts/o1/tried")]


@pytest.fixture
def two(monkeypatch):
    # The fake servers are on this computer, which is no address in a home.
    monkeypatch.setattr(home, "_AT_HOME", home._AT_HOME + (ipaddress.ip_network("127.0.0.0/8"),))
    monkeypatch.setattr(home, "FIND_SEC", 0.5)
    monkeypatch.setattr(home, "IN_USE_SEC", 1)
    p = Pair()
    yield p
    p.main.close()
    p.box.close()


def signed_in(two, user="anna", file=None, run=None):
    main = api.Client(two.main.url, api.MemoryTokenStore(pair(user)))
    box = api.Client("", api.MemoryTokenStore())
    file = file or api.MemoryTokenStore(fields=home.FIELDS)
    return home.Home(main, box, file, "Test Kodi", lambda _s: False, run)


# ── is it the right one? ────────────────────────────────────────────────────


def test_the_proof_is_the_servers():
    # The one that the server's test has (internal/linkshare/home_test.go).
    assert (
        home.proof(
            "481e4d02c933a41dd29ee51089dd6ea94ec5fba514b1d25687578cf74a4411e0",
            "11111111-2222-4333-8444-555555555555",
            "http://192.168.1.20:7070",
            "a1" * 16,
        )
        == "e715a981f9acfbe238a8b5f30d237958b6b5e82be5ad38ee6385743018ca44f9"
    )


@pytest.mark.parametrize(
    "address", ["http://192.168.1.20:7070", "http://10.0.0.1:80", "http://172.16.0.1:7070", "http://[fd00::7]:7070"]
)
def test_addresses_in_a_home(address):
    assert home.home_address(address)


@pytest.mark.parametrize(
    "address",
    [
        "",
        None,
        "http://203.0.113.7:7070",
        "https://192.168.1.20:7070",
        "http://172.32.0.1:7070",
        "http://192.168.1.20:7070/x",
        "http://192.168.1.20:7070\n",
        "http://192.168.1.20",
        "http://192.168.1.20:0",
        "http://192.168.1.20:70700",
        "http://192.168.1.999:7070",
        "http://nas:7070",
        "http://127.0.0.1:7070",
        "http://100.64.0.1:7070",
        "http://[fe80::1]:7070",
        "http://[2001:db8::1]:7070",
        "http://192.168.1.20.example.net:7070",
        "http://a:b@192.168.1.20:7070",
    ],
)
def test_goes_nowhere_else(address):
    assert home.home_address(address) is None


def test_the_question_says_nothing_about_the_add_on(two):
    assert home.ask([two.box.url], KEY, "anna", 1) == two.box.url
    asked = two.box.requests[0]
    assert set(asked.headers) == {"Host", "Accept", "Connection"}
    assert set(asked.query) == {"person", "at", "nonce"}
    assert asked.query["at"] == two.box.url and re.fullmatch("[0-9a-f]{32}", asked.query["nonce"])
    assert home.ask([two.box.url], KEY, "anna", 1)
    assert two.box.requests[1].query["nonce"] != asked.query["nonce"]


@pytest.mark.parametrize(
    "answer",
    [
        (302, None),
        (404, {"error": {}}),
        (200, {"data": {"proof": "00" * 32}}),
        (200, {"data": {"proof": None}}),
        (200, {"data": []}),
        (200, [1]),
        (200, b"\xff\xfe not json"),
        (200, b"x" * 100000),
    ],
)
def test_another_server_at_the_address(two, answer):
    two.box.routes[("GET", "/api/v1/outpost/hello")] = answer
    assert home.ask([two.box.url], KEY, "anna", 1) == ""


def test_something_that_does_not_speak_http_or_never_answers():
    import socket

    with socket.create_server(("127.0.0.1", 0)) as s:
        at = "http://127.0.0.1:%d" % s.getsockname()[1]
        mp = pytest.MonkeyPatch()
        mp.setattr(home, "_AT_HOME", (ipaddress.ip_network("127.0.0.0/8"),))
        try:
            started = time.monotonic()
            assert home.ask([at], KEY, "anna", 0.3) == ""  # it takes the connection, and that's all
            assert time.monotonic() - started < 2
        finally:
            mp.undo()


def test_the_first_that_proves_itself_does_not_wait_for_the_others(two):
    import socket

    with socket.create_server(("127.0.0.1", 0)) as silent:
        first = "http://127.0.0.1:%d" % silent.getsockname()[1]
        started = time.monotonic()
        assert home.ask([first, two.box.url], KEY, "anna", 20) == two.box.url
        assert time.monotonic() - started < 5
    assert home.ask([two.box.url], "x", "anna", 1) == ""
    assert home.ask([two.box.url], KEY, "", 1) == ""


# ── the box at home (home.test.ts) ──────────────────────────────────────────


def test_hears_of_it_and_signs_in_there_without_anybody_typing(two):
    h = signed_in(two)
    assert h.find() is False
    assert two.main.requests == [] and two.box.requests == []  # nothing known: nothing asked
    assert h.learn() is True
    assert h.box.server_url == two.box.url and h.box.box_id == "o1"
    assert h.box.store.load()["user_id"] == "anna"
    claim = two.asked(two.main, "/api/v1/auth/pair/claim")[0]
    assert claim.headers["Authorization"] == "Bearer access-anna-1"
    # The code is approved only as one of this box's.
    assert claim.json() == {"pin": "123456", "device_name": "Test Kodi", "outpost": "o1"}
    assert two.asked(two.box, "/api/v1/auth/pair/poll")[0].headers["Authorization"] == "Bearer device"
    # What the main server gave the add-on never goes to the box.
    assert not [r for r in two.box.requests if "access-anna" in r.headers.get("Authorization", "")]
    assert h.find() is True
    assert h.main.server_url == two.main.url
    # Once is enough.
    two.box.requests.clear()
    assert h.learn() is True
    assert not [r for r in two.box.requests if "/auth/pair/" in r.path]


def test_uses_the_main_server_when_the_box_is_gone_and_finds_it_without_internet(two):
    h = signed_in(two)
    h.learn()
    hello = two.box.routes.pop(("GET", "/api/v1/outpost/hello"))
    assert h.find() is False
    two.box.routes[("GET", "/api/v1/outpost/hello")] = hello
    two.homes = 503
    assert h.learn() is None  # it didn't say: what is known still counts
    assert h.find() is True


def test_says_nothing_to_another_server_at_the_same_address(two):
    h = signed_in(two)
    two.key = "ab" * 32
    assert h.learn() is False
    assert h.box.store.load() == {}
    assert {r.path for r in two.box.requests} == {"/api/v1/outpost/hello"}


def test_never_as_somebody_else(two):
    h = signed_in(two)
    h.learn()
    h.main.store.save(pair("ben"))
    assert h.find() is False
    h.main.store.save(pair("anna"))
    assert h.find() is True
    h.box.store.clear()
    assert h.find() is False


def test_a_sign_in_of_somebody_else_is_not_kept(two):
    h = signed_in(two)
    two.main.routes[("POST", "/api/v1/auth/pair/claim")] = lambda _r: setattr(two, "user", "ben") or (200, {"data": {}})
    assert h.learn() is False
    assert h.box.store.load() == {}
    assert two.asked(two.box, "/api/v1/auth/logout")  # and doesn't stay on the box


def test_signing_out_while_the_box_signs_in_keeps_nothing(two):
    h = signed_in(two)
    poll = two.box.routes[("GET", "/api/v1/auth/pair/poll")]
    two.box.routes[("GET", "/api/v1/auth/pair/poll")] = lambda r: h.main.store.clear() or poll(r)
    assert h.learn() is False
    assert h.box.store.load() == {} and two.asked(two.box, "/api/v1/auth/logout")


def test_tells_the_main_server_that_it_cannot_reach_the_box_and_when_it_can_again(two):
    file = api.MemoryTokenStore(fields=home.FIELDS)
    run = {}
    hello = two.box.routes.pop(("GET", "/api/v1/outpost/hello"))
    two.homes = [two.home(near=None)]  # it never leaves the home, so it says so all the same
    assert signed_in(two, file=file, run=run).learn() is False
    assert signed_in(two, file=file, run=run).learn() is False
    assert len(two.told()) == 1  # once until Kodi closes
    said = two.told()[0]
    device_id = said.pop("device_id")
    assert said == {"device": "Test Kodi", "address": two.box.url, "reached": False, "stays": True}
    assert re.fullmatch("[0-9a-f]{32}", device_id)
    two.box.routes[("GET", "/api/v1/outpost/hello")] = hello
    h = signed_in(two, file=file)
    assert h.learn() is True
    assert two.told()[1] == dict(said, device_id=device_id, reached=True)
    h.learn()
    assert len(two.told()) == 2


def test_approves_nothing_that_the_box_says_the_main_server_does_not_know(two):
    two.on_main = False
    assert signed_in(two).learn() is False
    assert not two.asked(two.main, "/api/v1/auth/pair/claim")


def test_does_not_look_for_it_away_from_home(two):
    two.homes = [two.home(near=False)]
    h = signed_in(two)
    assert h.learn() is False
    assert two.box.requests == [] and two.told() == []
    assert h.stored()["name"] == "Cabin"  # for the next time at home


def test_forgets_a_box_that_is_gone_or_was_set_up_again(two):
    h = signed_in(two)
    h.learn()
    two.homes = [two.home(key="cd" * 32)]
    assert h.learn() is False  # the one at the address isn't it (any more)
    assert h.box.store.load() == {} and h.stored()["key"] == "cd" * 32
    two.key, two.user = "cd" * 32, None
    assert h.learn() is True  # learned anew
    two.homes = []
    assert h.learn() is False
    assert h.stored() is None and h.box.store.load() == {} and h.box.box_id == ""


@pytest.mark.parametrize("answer", [404, []])
def test_a_main_server_without_boxes(two, answer):
    two.homes = answer
    h = signed_in(two)
    assert h.learn() is False
    assert h.file.load() == {} and two.box.requests == []


def test_a_box_of_another_main_server_does_not_count(two):
    h = signed_in(two)
    h.learn()
    h.main.server_url = "https://other.example"
    assert h.recall() == "" and h.find() is False


def test_signs_out_on_both(two):
    h = signed_in(two)
    h.learn()
    h.sign_out()
    assert h.main.store.load() == {} and h.box.store.load() == {} and h.stored() is None
    for server in (two.main, two.box):
        assert two.asked(server, "/api/v1/auth/logout")[0].json() == {"refresh_token": "refresh-anna-1"}


def test_signing_out_away_from_home_sends_the_box_sign_in_to_nobody(two):
    h = signed_in(two)
    h.learn()
    two.key = "ab" * 32  # another device has the address here
    h.sign_out()
    assert h.box.store.load() == {} and h.main.store.load() == {}
    assert not two.asked(two.box, "/api/v1/auth/logout")


# ── two sign-ins ────────────────────────────────────────────────────────────


def refreshes(server, user="anna"):
    """Renew each refresh token once: a second use ends the sign-in, as on a
    real server."""
    used = []

    def refresh(req):
        token = req.json()["refresh_token"]
        if token in used:
            return 401, {"error": {"code": "UNAUTHORIZED"}}
        used.append(token)
        return 200, {"data": pair(user, len(used) + 1)}

    server.routes[("POST", "/api/v1/auth/refresh")] = refresh
    return used


def expired(route, old="Bearer access-anna-1"):
    """The route, for an access token that has run out."""

    def answer(req):
        if req.headers.get("Authorization") == old:
            return 401, {"error": {"code": "UNAUTHORIZED"}}
        return route(req) if callable(route) else route

    return answer


def test_a_refresh_ends_with_the_server_that_it_began_with(two):
    h = signed_in(two)
    h.learn()
    under_way, go_on = threading.Event(), threading.Event()
    two.main.routes[HUB] = expired((200, {"data": {"from": "main"}}))

    def slow(_req):
        under_way.set()
        go_on.wait(5)
        return 200, {"data": pair("anna", 2)}

    two.main.routes[("POST", "/api/v1/auth/refresh")] = slow
    got = []
    asks = threading.Thread(target=lambda: got.append(h.main.hub()))
    asks.start()
    assert under_way.wait(5)
    two.box.routes[HUB] = (200, {"data": {"from": "box"}})
    assert h.find() and h.box.hub() == {"from": "box"}  # meanwhile the box is in use
    go_on.set()
    asks.join(5)
    assert got == [{"from": "main"}]
    assert h.main.store.load()["refresh_token"] == "refresh-anna-2"
    assert h.box.store.load()["refresh_token"] == "refresh-anna-1"


def test_asking_about_the_box_keeps_the_main_sign_in_alive(two):
    h = signed_in(two)
    h.learn()
    used = refreshes(two.main)
    two.main.routes[("GET", "/api/v1/outposts/home")] = expired((200, {"data": two.homes}))
    assert h.learn() is True
    assert used == ["refresh-anna-1"]
    assert h.main.store.load()["refresh_token"] == "refresh-anna-2"
    assert h.box.store.load()["refresh_token"] == "refresh-anna-1"


def test_a_box_without_power_is_noticed_soon_and_a_slow_answer_is_waited_for(two, monkeypatch):
    asked = []

    def connect(address, timeout=None, *_args, **_kwargs):
        asked.append(timeout)
        raise socket.timeout("timed out")  # nobody there to refuse it

    box = api.Client(two.box.url, api.MemoryTokenStore(pair("anna")), opener=api.direct_opener())
    with monkeypatch.context() as m:
        m.setattr(socket, "create_connection", connect)
        assert box.request(*HUB).status == 0
    assert asked == [api.NEAR_SEC]

    def slowly(_req):
        time.sleep(0.6)
        return 200, {"data": {"here": True}}

    monkeypatch.setattr(api, "NEAR_SEC", 0.2)
    two.box.routes[HUB] = slowly
    assert box.request(*HUB).data == {"here": True}


@pytest.mark.parametrize("status", [404, 200])
def test_an_answer_that_is_not_the_main_servers_changes_nothing(two, status):
    """A proxy in front of a main server that is stopped, or a hotel's sign-in page."""
    h = signed_in(two)
    assert h.learn()
    two.main.routes[("GET", "/api/v1/outposts/home")] = (status, b"404 page not found", "text/html")
    assert h.learn() is None
    assert h.stored() and h.box.signed_in() and h.find()


@pytest.mark.parametrize("said", ["\\ud800", None, 7, {}])
def test_an_odd_proof_is_no_proof(two, said):
    raw = '{"data": {"proof": %s}}' % ('"%s"' % said if isinstance(said, str) else json.dumps(said))
    one = home._Asked.__new__(home._Asked)
    one.address, one.nonce = two.box.url, "a1" * 16
    one.got = b"HTTP/1.1 200 OK\r\nContent-Length: %d\r\n\r\n" % len(raw) + raw.encode()
    assert not one.proves(KEY, "anna")
    deep = b'{"data":' * 1000
    one.got = b"HTTP/1.1 200 OK\r\nContent-Length: %d\r\n\r\n" % len(deep) + deep
    assert not one.proves(KEY, "anna")


def test_a_new_pair_is_stored_while_somebody_reads_the_file(tmp_path, monkeypatch):
    """Windows refuses to replace a file that is open."""
    store = api.FileTokenStore(str(tmp_path / "auth.json"))
    store.save(pair("anna"))
    replace, refused = api.os.replace, []

    def busy(a, b):
        if len(refused) < 3:
            refused.append(b)
            raise PermissionError(13, "Access is denied")
        replace(a, b)

    monkeypatch.setattr(api.os, "replace", busy)
    store.save(pair("anna", 2))
    assert refused and store.load()["refresh_token"] == "refresh-anna-2"


def test_a_box_that_is_in_use_may_be_busy(two, monkeypatch):
    h = signed_in(two)
    assert h.learn()
    hello = two.box.routes[("GET", "/api/v1/outpost/hello")]

    def slowly(req):
        time.sleep(0.7)
        return hello(req)

    two.box.routes[("GET", "/api/v1/outpost/hello")] = slowly
    assert not h.find() and h.find(in_use=True) and h.still_at(two.box.url)


def test_signing_out_while_somebody_reads_the_file(tmp_path):
    """Windows refuses to delete a file that is open."""
    store = api.FileTokenStore(str(tmp_path / "auth.json"))
    store.save(pair("anna"))
    with open(store.path, encoding="utf-8"):
        store.clear()
    assert store.load() == {}


def test_signed_out_on_the_main_server_is_signed_out_on_the_box(two):
    h = signed_in(two)
    h.learn()
    unauthorized = (401, {"error": {"code": "UNAUTHORIZED"}})
    two.main.routes[("GET", "/api/v1/outposts/home")] = unauthorized
    two.main.routes[("POST", "/api/v1/auth/refresh")] = unauthorized
    assert h.learn() is False
    assert h.main.store.load() == {} and h.box.store.load() == {} and h.stored() is None


def test_signed_out_on_the_box_alone_is_the_main_server(two):
    h = signed_in(two)
    h.learn()
    two.box.routes[HUB] = two.box.routes[("POST", "/api/v1/auth/refresh")] = (401, {"error": {}})
    with pytest.raises(api.ApiError):
        h.box.hub()
    assert h.find() is False
    assert h.main.signed_in() and h.stored()["id"] == "o1"


def test_signing_out_during_a_refresh_stays_signed_out(two, tmp_path):
    store = api.FileTokenStore(str(tmp_path / "box.json"))
    store.save(pair("anna"))
    c = api.Client(two.box.url, store)
    under_way = threading.Event()

    def slow(_req):
        under_way.set()
        time.sleep(0.3)
        return 200, {"data": pair("anna", 2)}

    two.box.routes[("POST", "/api/v1/auth/refresh")] = slow
    other = threading.Thread(target=lambda: c.refresh("refresh-anna-1"))
    other.start()
    assert under_way.wait(5)
    c.forget()
    other.join(5)
    assert store.load() == {}


# ── in Kodi ─────────────────────────────────────────────────────────────────


@pytest.fixture
def at_home(kodi, two):
    """Kodi, signed in on the main server, with the box known and signed in to."""
    from resources.lib.kodi import common, servers

    kodi["addon"].settings["server_url"] = two.main.url
    common.token_store().save(pair("anna"))
    for server, name in ((two.main, "main"), (two.box, "box")):
        server.routes[HUB] = (
            200,
            {"data": {"recently_added": [{"id": name + "-1", "type": "movie", "title": "From the " + name}]}},
        )
        server.routes[("GET", "/api/v1/libraries")] = (
            200,
            {"data": [{"id": name + "-lib", "name": name, "type": "movie"}]},
        )
    h = servers.servers()
    assert h.learn() is True
    two.main.requests.clear()
    two.box.requests.clear()
    return kodi


def run(query=""):
    from resources.lib.kodi import plugin

    plugin.run([BASE, "1", "?" + query if query else ""])


def params(url):
    return dict(urllib.parse.parse_qsl(urllib.parse.urlsplit(url).query))


def urls(kodi):
    return [params(u) for u, _li, _f in kodi["plugin"].directory]


def notes(kodi):
    return [s[1] for s in kodi["gui"].shown if s[0] == "notification"]


AWAY = "This is from the box at home, which can't be used right now. Look for it in OnScreen again."


def test_menu_comes_from_the_box_and_its_urls_say_so(at_home, two):
    run("content_type=video")
    assert {"action": "library", "id": "box-lib", "kind": "movie", "s": "video", "b": "o1"} in urls(at_home)
    settings = [li for u, li, _f in at_home["plugin"].directory if params(u)["action"] == "settings"][0]
    assert settings.video.fields["Plot"].startswith("Playing from Cabin, the box at home.")
    # What has no id is asked of the server in use, so it isn't marked.
    assert {"action": "row", "row": "recently_added", "s": "video"} in urls(at_home)
    at_home["plugin"].reset()
    run("action=row&row=recently_added&s=video")
    assert urls(at_home) == [{"action": "play", "id": "box-1", "s": "video", "b": "o1"}]
    menu = [params(cmd[cmd.index("(") + 1 : -1]) for _label, cmd in at_home["plugin"].directory[0][1].context]
    assert menu and all(m["b"] == "o1" for m in menu)
    assert two.main.requests == []


def test_the_box_is_asked_again_only_after_a_moment(at_home, two):
    run("action=row&row=recently_added")
    run("action=row&row=recently_added")
    assert len(two.asked(two.box, "/api/v1/outpost/hello")) == 1


def test_without_the_box_it_is_the_main_server_with_the_urls_it_always_had(at_home, two):
    two.key = "ab" * 32
    run("action=row&row=recently_added&s=video")
    assert urls(at_home) == [{"action": "play", "id": "main-1", "s": "video"}]
    assert not [r for r in two.box.requests if "Authorization" in r.headers]
    assert len(two.asked(two.box, "/api/v1/outpost/hello")) == 1
    run("")  # remembered
    assert len(two.asked(two.box, "/api/v1/outpost/hello")) == 1


def test_a_url_of_the_main_server_goes_there_while_the_box_is_in_use(at_home, two):
    run("")
    two.box.requests.clear()
    two.main.routes[("GET", "/api/v1/libraries/main-lib/items")] = (
        200,
        {"data": [{"id": "m1", "type": "movie", "title": "M"}], "meta": {"total": 300}},
    )
    at_home["plugin"].reset()
    run("action=items&id=main-lib&kind=movie&s=video")  # a favourite from before
    assert two.box.requests == []
    assert two.main.requests[-1].headers["Authorization"] == "Bearer access-anna-1"
    assert ["b" in u for u in urls(at_home)] == [False, False]  # the title and the next page


def test_a_url_of_the_box_goes_there_while_the_main_server_is_in_use(at_home, two):
    from resources.lib.kodi import servers

    servers.keep(servers.servers(), False)
    two.box.routes[("GET", "/api/v1/items/s1/children")] = (200, {"data": [{"id": "e1", "type": "episode"}]})
    run("action=children&id=s1&b=o1&s=video")
    assert urls(at_home) == [{"action": "play", "id": "e1", "s": "video", "b": "o1"}]
    assert two.main.requests == []


@pytest.mark.parametrize("url", ["action=children&id=s1&b=o1", "action=children&id=s1&b=another"])
def test_a_folder_of_a_box_that_is_not_there(at_home, two, url):
    two.key = "ab" * 32
    run(url)
    assert at_home["plugin"].ended == [False] and notes(at_home) == [AWAY]
    assert two.main.requests == []  # its ids mean nothing there
    assert not [r for r in two.box.requests if r.path != "/api/v1/outpost/hello"]


def test_a_title_of_a_box_that_is_not_there_plays_nothing(at_home, two):
    two.key = "ab" * 32
    two.main.routes[("GET", "/api/v1/items/m1")] = (200, {"data": {"id": "m1", "type": "movie", "files": []}})
    run("action=play&id=m1&b=o1")
    assert [ok for ok, _li in at_home["plugin"].resolved] == [False]
    assert notes(at_home) == [AWAY] and two.main.requests == []


def test_an_action_for_a_title_of_the_box_that_is_not_there(at_home, two):
    from resources.lib.kodi import plugin

    two.key = "ab" * 32
    plugin.run([BASE, "-1", "?action=watched&id=m1&on=1&b=o1"])
    assert notes(at_home) == [AWAY] and two.main.requests == []


def test_a_title_of_the_box_plays_and_reports_there(at_home, two):
    from resources.lib.kodi import servers, service

    item = {"id": "m1", "type": "movie", "title": "M", "duration_ms": 888000, "files": [{"id": "f1"}]}
    two.box.routes[("GET", "/api/v1/items/m1")] = (200, {"data": item})
    two.box.routes[("GET", "/api/v1/users/me/preferences")] = (200, {"data": {}})
    two.box.routes[("POST", "/api/v1/items/m1/playback-decision")] = (200, {"data": {"decision": "directPlay"}})
    two.box.routes[("PUT", "/api/v1/items/m1/progress")] = (204, None)
    run("action=play&id=m1&b=o1")
    ok, li = at_home["plugin"].resolved[-1]
    assert ok and li.path.startswith(two.box.url + "/media/stream/f1")
    svc = service.Service()
    svc._worker.start()
    svc.player.is_playing, svc.player.playing_file = True, li.path
    svc.adopt()
    # The main server is in use from now on, but this is still the box's.
    servers.keep(servers.servers(), False)
    assert svc.item_client(svc.current).box_id == "o1"
    assert svc.item_client(dict(svc.current, box="another")) is None
    svc.finish(ended=False)
    svc.jobs.put(None)
    svc._worker.join(10)
    assert [r.json()["state"] for r in two.asked(two.box, "/api/v1/items/m1/progress")] == ["playing", "stopped"]
    assert two.main.requests == []


def test_the_box_gives_no_answer_so_the_menu_is_the_main_servers(at_home, two):
    run("")
    two.box.close()
    at_home["plugin"].reset()
    run("")  # it was there a moment ago, so it's asked first
    assert "main" in [li.label for _u, li, _f in at_home["plugin"].directory]
    assert at_home["plugin"].ended == [True]


def test_the_main_server_gives_no_answer_so_the_menu_is_the_boxs(at_home, two):
    from resources.lib.kodi import servers

    servers.keep(servers.servers(), False)
    two.main.close()
    run("")
    assert "box" in [li.label for _u, li, _f in at_home["plugin"].directory]
    assert servers.in_use() == "o1"


def test_signed_out_on_the_box_alone_shows_the_main_servers_menu(at_home, two):
    run("")
    two.box.routes[HUB] = two.box.routes[("POST", "/api/v1/auth/refresh")] = (401, {"error": {}})
    at_home["plugin"].reset()
    run("")
    assert "main" in [li.label for _u, li, _f in at_home["plugin"].directory]
    assert notes(at_home) == []


def test_sign_out_while_on_the_box(at_home, two):
    from resources.lib.kodi import common, servers

    run("")
    at_home["gui"].answers["yesno"].append(True)
    run("action=signout")
    assert two.asked(two.main, "/api/v1/auth/logout") and two.asked(two.box, "/api/v1/auth/logout")
    h = servers.servers()
    assert common.token_store().load() == {} and h.box.store.load() == {} and h.stored() is None
    at_home["plugin"].reset()
    run("")
    assert [li.label for _u, li, _f in at_home["plugin"].directory] == ["Sign in", "Settings"]


def test_change_server_leaves_the_box(at_home, two, server):
    from resources.lib.kodi import common, servers

    server.routes[("GET", "/api/v1/system/capabilities")] = (200, {"data": {"features": {}}})
    at_home["gui"].answers["input"].append(server.url)
    two.main.requests.clear()
    run("action=server")
    assert at_home["addon"].settings["server_url"] == server.url
    # The old sign-ins end, and the new server doesn't see them.
    assert two.asked(two.main, "/api/v1/auth/logout")
    assert common.token_store().load() == {}
    assert server.requests and not [r for r in server.requests if r.headers.get("Authorization")]
    assert two.asked(two.box, "/api/v1/auth/logout")
    h = servers.servers()
    assert h.stored() is None and h.box.store.load() == {}


def test_the_same_address_again_changes_nothing(at_home, two):
    from resources.lib.kodi import common

    two.main.routes[("GET", "/api/v1/system/capabilities")] = (200, {"data": {"features": {}}})
    at_home["gui"].answers["input"].append(two.main.url.replace("http", "HTTP"))
    run("action=server")
    assert common.token_store().load() and not two.asked(two.main, "/api/v1/auth/logout")


def test_what_is_kept_is_readable_by_its_owner_only(at_home, two):
    import os
    import stat

    folder = at_home["addon"].PROFILE
    assert sorted(os.listdir(folder)) == ["auth.json", "box.json", "home.json"]
    with open(os.path.join(folder, "home.json"), encoding="utf-8") as f:
        assert json.load(f)["box"]["main"] == two.main.url
    if os.name != "nt":
        assert {stat.S_IMODE(os.stat(os.path.join(folder, n)).st_mode) for n in os.listdir(folder)} == {0o600}


def test_artwork_says_which_server_it_is_from():
    url = artproxy.proxy_url(5000, "M/p.jpg", 500, 7, "o1")
    assert url == "http://127.0.0.1:5000/artwork/M/p.jpg?w=500&v=7&b=o1"
    path = url[len("http://127.0.0.1:5000") :]
    assert artproxy.box_of(path) == "o1" and artproxy.server_path(path) == "/artwork/M/p.jpg?w=500"
    assert artproxy.box_of("/artwork/M/p.jpg?w=500&v=7") == ""
    assert artproxy.photo_url(5000, "p1", 480, "o1") == "http://127.0.0.1:5000/photo/p1.jpg?w=480&b=o1"


def test_the_artwork_proxy_goes_to_the_server_it_is_from(at_home, two):
    import http.client

    from resources.lib.kodi import servers, service

    for server, body in ((two.main, b"MAIN"), (two.box, b"BOX")):
        server.routes[("GET", "/artwork/M/p.jpg")] = (200, body, "image/jpeg")
    at_home["addon"].settings["art_port"] = 53900
    svc = service.Service()
    svc.start_proxy()

    def get(query):
        conn = http.client.HTTPConnection("127.0.0.1", svc.proxy.port, timeout=5)
        conn.request("GET", "/artwork/M/p.jpg?w=500" + query)
        r = conn.getresponse()
        out = r.status, r.read()
        conn.close()
        return out

    try:
        assert get("&b=o1") == (200, b"BOX") and get("") == (200, b"MAIN")
        servers.keep(servers.servers(), False)
        assert get("&b=o1")[0] == 404 and get("") == (200, b"MAIN")
    finally:
        svc.proxy.stop()


# ── the service ─────────────────────────────────────────────────────────────


@pytest.fixture
def svc(kodi, two):
    """The service of a Kodi that is signed in, and has never heard of a box."""
    from resources.lib.kodi import common, service

    kodi["addon"].settings["server_url"] = two.main.url
    common.token_store().save(pair("anna"))
    s = service.Service()
    s.kodi = kodi
    kodi["xbmc"].info_labels["Container.FolderPath"] = ""
    yield s
    kodi["xbmc"].info_labels.pop("Container.FolderPath")


def due(svc):
    """Everything that would be due in a while, now."""
    svc.learn_at = svc.check_at = 0
    svc.look()


def test_the_service_finds_the_box_after_the_first_screen(svc, two):
    from resources.lib.kodi import servers

    svc.look()
    assert two.main.requests == []  # the first screen goes first
    svc.kodi["xbmc"].info_labels["Container.FolderPath"] = BASE + "?content_type=video"
    due(svc)
    assert servers.in_use() == "o1"
    assert svc.kodi["xbmc"].builtins == ["Container.Refresh"]  # they're on the menu
    assert svc.kodi["addon"].settings["at_home"].startswith("Playing from Cabin")


def test_somebody_who_is_elsewhere_stays_there(svc, two):
    from resources.lib.kodi import servers

    svc.look()
    svc.kodi["xbmc"].info_labels["Container.FolderPath"] = BASE + "?action=items&id=main-lib"
    due(svc)
    assert servers.in_use() == "o1" and svc.kodi["xbmc"].builtins == []


def test_not_under_something_that_plays(svc, two):
    from resources.lib.kodi import servers

    svc.look()
    svc.player.is_playing = True
    due(svc)
    svc.look()
    assert not servers.in_use() and svc.waiting
    svc.player.is_playing = False
    svc.look()
    assert servers.in_use() == "o1" and not svc.waiting


def test_starts_over_when_the_box_is_gone(svc, two):
    from resources.lib.kodi import servers

    svc.look()
    due(svc)
    svc.kodi["xbmc"].info_labels["Container.FolderPath"] = BASE + "?action=children&id=s1&b=o1&s=video"
    two.key = "ab" * 32
    svc.learn_at, svc.check_at = float("inf"), 0
    svc.look()
    assert servers.in_use() == ""
    assert svc.kodi["xbmc"].builtins == ["Container.Update(%s?s=video,replace)" % BASE]
    assert svc.kodi["addon"].settings["at_home"] == ""


def test_starts_over_after_the_film_when_the_box_went_during_it(svc, two):
    from resources.lib.kodi import servers

    svc.look()
    due(svc)
    svc.kodi["xbmc"].builtins.clear()
    svc.kodi["xbmc"].info_labels["Container.FolderPath"] = BASE + "?action=children&id=s1&b=o1&s=video"
    svc.player.is_playing = True
    two.key = "ab" * 32
    svc.learn_at, svc.check_at = float("inf"), 0
    svc.look()
    assert servers.in_use() == "" and svc.kodi["xbmc"].builtins == []
    svc.player.is_playing = False
    svc.look()
    assert svc.kodi["xbmc"].builtins == ["Container.Update(%s?s=video,replace)" % BASE]


def test_a_folder_of_the_main_server_stays_when_the_box_goes(svc, two):
    svc.look()
    due(svc)
    svc.kodi["xbmc"].builtins.clear()
    svc.kodi["xbmc"].info_labels["Container.FolderPath"] = BASE + "?action=children&id=s1&s=video"
    two.key = "ab" * 32
    svc.learn_at, svc.check_at = float("inf"), 0
    svc.look()
    assert svc.used == "" and svc.kodi["xbmc"].builtins == []


def test_another_address_under_a_film_from_the_box_changes_nothing(svc, two):
    from resources.lib.kodi import servers

    svc.look()
    due(svc)
    svc.player.is_playing = True
    svc.kodi["xbmc"].ip_address = "192.168.1.77"
    svc.look()
    assert servers.in_use() == "o1" and not svc.waiting


def test_nothing_goes_to_another_server_at_the_address_of_the_box(svc, two):
    """A film from the box was paused, and Kodi woke up in another network."""
    svc.look()
    due(svc)
    cur = {"box": "o1", "server": two.box.url, "item_id": "m1"}
    assert svc.item_client(cur).server_url == two.box.url
    two.key = "ab" * 32
    two.box.requests.clear()
    svc._do(("progress", cur, "stopped", 1000))
    svc._do(("stop_session", cur, {"id": "s1", "token": "t"}))
    assert {r.path for r in two.box.requests} == {"/api/v1/outpost/hello"}
    assert not [r for r in two.box.requests if r.headers.get("Authorization")]


def test_in_another_network_the_box_proves_itself_again(svc, two):
    from resources.lib.kodi import servers

    svc.look()
    due(svc)
    svc.look()
    two.box.requests.clear()
    svc.look()
    assert two.box.requests == [] and servers.in_use() == "o1"
    two.key = "ab" * 32
    svc.kodi["xbmc"].ip_address = "192.168.1.77"
    svc.look()
    assert servers.in_use() == "" and {r.path for r in two.box.requests} == {"/api/v1/outpost/hello"}


def test_asks_the_main_server_once_when_learning_goes_wrong(svc, two, monkeypatch):
    svc.look()

    def full(*_args):
        raise OSError(28, "No space left on device")

    monkeypatch.setattr(api.FileTokenStore, "save", full)
    svc.learn_at = 0
    for _ in range(3):
        try:
            svc.look()
        except OSError:
            pass
    assert len(two.asked(two.main, "/api/v1/outposts/home")) == 1


def test_another_main_server_does_not_wait_for_the_minute(svc, two, server):
    """Its sign-in is in the token file already."""
    assert svc.home().main.server_url == two.main.url
    svc.kodi["addon"].settings["server_url"] = server.url
    assert svc.home().main.server_url == server.url


def test_away_from_home_it_does_not_look(svc, two):
    from resources.lib.kodi import servers

    two.homes = [two.home(near=False)]
    svc.look()
    due(svc)
    svc.check_at = 0
    svc.look()
    assert two.box.requests == [] and servers.in_use() == ""


def test_a_box_that_answers_stays_in_use_whatever_the_main_server_thinks(svc, two):
    from resources.lib.kodi import servers

    svc.look()
    due(svc)
    two.homes = [two.home(near=False)]  # Kodi reaches the main server through a VPN, say
    due(svc)
    svc.learn_at, svc.check_at = float("inf"), 0
    svc.look()
    assert servers.in_use() == "o1"


def test_a_server_that_gives_no_answer_makes_it_look_sooner(svc, two):
    svc.look()
    due(svc)
    soon = svc.checked + 31
    assert svc.check_at > soon
    svc.heard(api.Response(0))
    assert svc.check_at < soon


def test_a_transfer_from_the_box_plays_from_the_box(svc, two):
    svc.look()
    due(svc)
    two.box.routes[("POST", "/api/v1/playback/transfer/claim")] = (200, {"data": {"item_id": "m1"}})
    svc.claim_transfer()
    cmd = svc.kodi["xbmc"].builtins[-1]
    assert params(cmd[len("PlayMedia(") : -1]) == {"action": "play", "id": "m1", "b": "o1"}


def test_after_sleep_it_looks_again(svc, two):
    from resources.lib.kodi import servers

    svc.look()
    due(svc)
    svc.monitor.onNotification("xbmc", "System.OnWake", "null")
    assert servers.in_use() is None  # nobody goes by what was found before
    two.key = "ab" * 32
    svc.look()
    assert servers.in_use() == ""


def test_without_a_box_nothing_is_kept_or_shown(svc, two):
    from resources.lib.kodi import common, servers

    two.homes = []
    svc.look()
    due(svc)
    svc.check_at = 0
    svc.look()
    assert len(two.asked(two.main, "/api/v1/outposts/home")) == 1  # once in a while
    assert servers.in_use() is None and svc.kodi["xbmc"].builtins == []
    assert svc.client().server_url == common.server_url() and two.box.requests == []
