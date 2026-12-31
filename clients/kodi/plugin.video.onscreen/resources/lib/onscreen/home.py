"""The box at home (an outpost, docs/outposts.md), without Kodi.

A small server in the household's own home that keeps part of what the main
server has, and plays it without internet too. The add-on is signed in on the
main server and hears from it where the box is. At home it uses the box, and
otherwise the main server.

Two sign-ins are kept, one for each, always the same person's. What is known
about the box is in a file of its own beside them (home.json): that is how it
is found without internet too.

Another device can have the box's address on another network. So before the
add-on says anything about itself, the box proves with a key that it is the
one (ask, internal/linkshare/home.go). ask() speaks its bit of HTTP itself: it
asks every address at once and stops at a set time, without leaving threads
behind (Kodi waits for a plugin's threads), and nothing goes through a proxy,
follows a redirect or names the program.
"""

import errno
import hashlib
import hmac
import http.client
import io
import ipaddress
import json
import re
import secrets
import selectors
import socket
import time
import urllib.parse

from resources.lib.onscreen import api

# The longest the add-on waits for the box before it uses the main server.
FIND_SEC = 1.5
# And while it is the server in use: it may only be busy.
IN_USE_SEC = 3
# Before the last report of a film: as long as the report itself may take.
STILL_SEC = 10
# What the box signs, before who asks, where, and the number it was asked with.
PROOF = "onscreen outpost at home\n"
SIGN_IN_TRIES = 20
# What home.json holds: the box as it was last heard of, what this Kodi calls
# itself to the page of the box, and whether that lists it as one that couldn't
# reach the box.
FIELDS = ("box", "device_id", "missed")

# Matched as a whole: "$" would let a line break at the end pass.
_V4 = re.compile(r"http://([0-9]{1,3}(?:\.[0-9]{1,3}){3}):([0-9]{1,5})")
_V6 = re.compile(r"http://\[([0-9a-f:]+)\]:([0-9]{1,5})")
_KEY = re.compile(r"[0-9a-f]{64}")
_AT_HOME = tuple(ipaddress.ip_network(n) for n in ("10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "fc00::/7"))
_ANSWER_LIMIT = 8192
_CONNECTING = (0, errno.EINPROGRESS, errno.EWOULDBLOCK, getattr(errno, "WSAEWOULDBLOCK", 0))


def home_address(address):
    """(host, port) of an address in a home, else None. Whatever the answer of
    the main server says, the add-on goes nowhere else by itself."""
    m = _V4.fullmatch(address or "") or _V6.fullmatch(address or "")
    if not m:
        return None
    try:
        ip = ipaddress.ip_address(m.group(1))
    except ValueError:
        return None
    port = int(m.group(2))
    if not 0 < port < 65536 or not any(ip in net for net in _AT_HOME):
        return None
    return m.group(1), port


def proof(key, person, address, nonce):
    """What the box answers with. key is 64 hexadecimal digits."""
    text = PROOF + "\n".join((person, address, nonce))
    return hmac.new(bytes.fromhex(key), text.encode("utf-8"), hashlib.sha256).hexdigest()


class _Asked:
    """One address that is being asked."""

    def __init__(self, address, host, port, person):
        self.address = address
        self.nonce = secrets.token_hex(16)
        query = urllib.parse.urlencode({"person": person, "at": address, "nonce": self.nonce})
        self.left = (
            "GET %s/outpost/hello?%s HTTP/1.1\r\nHost: %s\r\nAccept: application/json\r\nConnection: close\r\n\r\n"
            % (api.API, query, address[len("http://") :])
        ).encode("ascii")
        self.got = b""
        self.sock = socket.socket(socket.AF_INET6 if ":" in host else socket.AF_INET, socket.SOCK_STREAM)
        self.sock.setblocking(False)
        self.failed = self.sock.connect_ex((host, port)) not in _CONNECTING

    def step(self):
        """Send or read what can be. True while there is more to come."""
        if self.failed or self.sock.getsockopt(socket.SOL_SOCKET, socket.SO_ERROR):
            raise OSError("no connection")
        if self.left:
            self.left = self.left[self.sock.send(self.left) :]
            return True
        part = self.sock.recv(4096)
        self.got += part
        return bool(part) and len(self.got) <= _ANSWER_LIMIT

    def proves(self, key, person):
        try:
            resp = http.client.HTTPResponse(_Received(self.got))
            resp.begin()
            body = json.loads(resp.read().decode("utf-8")) if resp.status == 200 else None
            said = body["data"]["proof"].encode("ascii")
        except (http.client.HTTPException, OSError, ValueError, KeyError, TypeError, AttributeError, RecursionError):
            return False
        return hmac.compare_digest(said, proof(key, person, self.address, self.nonce).encode("ascii"))


class _Received:
    """What http.client reads an answer from that is there already."""

    def __init__(self, raw):
        self.raw = raw

    def makefile(self, *_args, **_kwargs):
        return io.BytesIO(self.raw)


def ask(addresses, key, person, sec):
    """The first of the addresses at which the box proves that it is the one,
    or "". Another server at such an address is told nothing."""
    if not person or not _KEY.fullmatch(key or ""):
        return ""
    until = time.monotonic() + sec
    asked = []
    waiting = selectors.DefaultSelector()
    try:
        for address in addresses:
            at = home_address(address)
            if not at:
                continue
            try:
                one = _Asked(address, at[0], at[1], person)
            except OSError:
                continue  # no such kind of address on this device
            asked.append(one)
            waiting.register(one.sock, selectors.EVENT_WRITE, one)
        while waiting.get_map():
            left = until - time.monotonic()
            if left <= 0:
                break
            for ready, _events in waiting.select(left):
                one = ready.data
                try:
                    more = one.step()
                except BlockingIOError:
                    continue
                except OSError:
                    waiting.unregister(one.sock)  # nobody there
                    continue
                if more:
                    waiting.modify(one.sock, selectors.EVENT_WRITE if one.left else selectors.EVENT_READ, one)
                    continue
                waiting.unregister(one.sock)
                if one.proves(key, person):
                    return one.address
        return ""
    finally:
        waiting.close()
        for one in asked:
            one.sock.close()


def _box(d):
    """An outpost of the main server's answer, or of home.json, or None when it
    isn't one."""
    if not isinstance(d, dict) or not isinstance(d.get("id"), str) or not d["id"]:
        return None
    if not isinstance(d.get("key"), str) or not _KEY.fullmatch(d["key"]) or not isinstance(d.get("addresses"), list):
        return None
    return {
        "id": d["id"],
        "name": d["name"] if isinstance(d.get("name"), str) else "",
        "key": d["key"],
        "addresses": [a for a in d["addresses"] if isinstance(a, str) and home_address(a)],
    }


class Home:
    """The two servers. main and box are api.Clients, each with a store of its
    own; box has an address only once the box has proven itself there.

    file: a store for FIELDS (api.FileTokenStore). device: what the page of the
    box calls this Kodi. wait(seconds) waits, and is True when Kodi is closing.
    run: what is remembered until Kodi closes ("told": the main server knows
    that the box wasn't reached; "away": this Kodi isn't at home, it says)."""

    def __init__(self, main, box, file, device="", wait=None, run=None):
        self.main = main
        self.box = box
        self.file = file
        self.device = device
        self.wait = wait or time.sleep
        self.run = run if run is not None else {}
        # Signed out on the main server: so is the box.
        main.on_rejected = self.forget
        self.recall()

    # ── what is known ──

    def person(self):
        """Who is signed in on the main server ("" for nobody)."""
        return self.main.store.load().get("user_id") or ""

    def stored(self):
        """The box as it was last heard of, or None. One that another main
        server has told of (the address in the settings was changed) isn't
        this one's."""
        d = self.file.load().get("box")
        box = _box(d)
        return box if box and d.get("main") == self.main.server_url else None

    def recall(self):
        """The id of the box, "" without one. Another interpreter may have
        learned of it, or forgotten it."""
        box = self.stored()
        self.box.box_id = box["id"] if box else ""
        return self.box.box_id

    def same_person(self):
        """Never as somebody else: both sign-ins have to be the same person's."""
        there, here = self.box.store.load(), self.main.store.load()
        return bool(
            there.get("user_id")
            and there["user_id"] == here.get("user_id")
            and all(t.get("access_token") and t.get("refresh_token") for t in (there, here))
        )

    def _note(self, **changes):
        with self.file.lock():
            self.file.save(dict(self.file.load(), **changes))

    def forget(self):
        """Forget the box and the sign-in there."""
        if self.file.load().get("box"):
            self._note(box=None)
        if self.box.store.load():
            self.box.forget()
        self.box.server_url = ""
        self.box.box_id = ""

    # ── which one ──

    def find(self, in_use=False):
        """True when the box can be used: there is a sign-in on both, and it
        answers. Without a box nothing is asked, and it costs no time."""
        box = self.stored()
        if not box or not self.same_person():
            return False
        at = ask(box["addresses"], box["key"], self.person(), IN_USE_SEC if in_use else FIND_SEC)
        if at:
            self.box.server_url = at
        return bool(at)

    def learn(self):
        """Ask the main server about the box, and sign in there if it can be
        reached. True when the box can be used, None when the main server
        didn't say. (Asking also keeps the sign-in on the main server alive
        while the box is used: it renews a token that has run out.)"""
        person = self.person()
        if not self.main.server_url or not self.main.signed_in():
            return False
        resp = self.main.request("GET", api.API + "/outposts/home", timeout=10)
        if resp.status == 404 and isinstance(resp.body, dict):
            # An older main server, or the box itself, typed in by hand. Only
            # when OnScreen says so: a proxy in front of a main server that is
            # stopped can answer 404 too, and that is when the box is needed.
            self.forget()
            return False
        if resp.status == 401 and not self.main.signed_in():
            return False
        if not resp.ok or not isinstance(resp.data, list):
            return None
        homes = [(_box(h), h.get("near")) for h in resp.data if _box(h)]
        before = _box(self.file.load().get("box"))
        known = [h for h in homes if before and h[0]["id"] == before["id"]]
        pick = next(iter([h for h in homes if h[1]] + known + homes), None)
        if not pick or self.person() != person:
            self.forget()
            return False
        box, near = pick
        if before and before["key"] != box["key"]:
            self.forget()  # another box, or one that was set up again, or another person
        self._note(box=dict(box, main=self.main.server_url))
        self.box.box_id = box["id"]
        self.run["away"] = near is False
        if near is False:
            return False  # not at home: the address is somebody else's here
        at = ask(box["addresses"], box["key"], person, 2 * FIND_SEC)
        if not at:
            # Whoever looks after the box sees which device can't reach it.
            if box["addresses"] and not self.run.get("told"):
                self._tell(box, False)
            return False
        if self.file.load().get("missed"):
            self._tell(box, True)
        self.box.server_url = at
        return self.same_person() or self._sign_in(box["id"], person)

    def _tell(self, box, reached):
        """Tell the main server whether this Kodi could reach the box. It counts
        as a device that never leaves the home, as a TV does."""
        device_id = self.file.load().get("device_id")
        if not device_id:
            device_id = secrets.token_hex(16)
            self._note(device_id=device_id)
        resp = self.main.request(
            "POST",
            api.API + "/outposts/%s/tried" % urllib.parse.quote(box["id"], safe=""),
            {
                "device_id": device_id,
                "device": self.device,
                "address": box["addresses"][0],
                "reached": reached,
                "stays": True,
            },
            timeout=10,
        )
        if resp.ok:  # else the next time
            self.run["told"] = not reached
            self._note(missed=not reached or None)

    def _sign_in(self, outpost, person):
        """Sign in on the box as the one who is signed in on the main server:
        the box makes a code, and the add-on approves it there. It says which
        box the code is for: a fake one could pass on a code of the main
        server, and be signed in there."""
        code = self.box.pair_code()
        got = code.data if code.ok and isinstance(code.data, dict) else {}
        if not got.get("on_main") or not got.get("pin") or not got.get("device_token"):
            return False
        claim = self.main.request(
            "POST",
            api.API + "/auth/pair/claim",
            {"pin": got["pin"], "device_name": self.device, "outpost": outpost},
            timeout=10,
        )
        if not claim.ok:
            return False
        # The sign-in goes to the store only once it is this person's, and only
        # while they are still signed in on the main server.
        new = self.box.like(api.MemoryTokenStore())
        for _ in range(SIGN_IN_TRIES):
            poll = new.pair_poll(got["device_token"])
            if poll.status == 200:
                break
            if poll.status not in (0, 202) or self.wait(1):
                return False  # expired, or Kodi is closing
            # The account is still on its way to the box.
        pair = new.store.load()
        if not pair.get("user_id") or pair["user_id"] != person or self.person() != person:
            new.logout()
            return False
        with self.box.store.lock():
            self.box.store.save(pair)
        return True

    def still_at(self, address):
        """Whether the box is at an address where it was before. Asked before
        something goes there that belongs to it: after a change of network
        somebody else's device can have the address."""
        box = self.stored()
        return bool(box and address and ask([address], box["key"], self.person(), STILL_SEC))

    # ── signing out ──

    def leave(self):
        """Sign out on the box, and forget it. The sign-in goes only to a
        server that proves to be the box; one that isn't there keeps a
        sign-in that ends by itself."""
        if self.box.store.load() and self.find():
            self.box.logout()
        self.forget()

    def sign_out(self):
        """Sign out on both."""
        self.leave()
        self.main.logout()
