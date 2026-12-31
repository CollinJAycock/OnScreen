"""The add-on's background service (xbmc.service, started at login).

Its jobs:
- the artwork proxy (onscreen/artproxy.py), so list artwork has stable URLs;
- following playback the plugin resolved: a progress report every 10 s
  while playing, one on pause / resume / seek, a final "stopped" (which is
  what moves Continue Watching and marks an item played past 90 %), and
  deleting the remux / transcode session afterwards so its ffmpeg stops;
- switching to the audio / subtitle track the plugin picked once Kodi's
  player is up, and handing the next episode to the Up Next add-on;
- receiving "Play on <this Kodi>" from the other OnScreen apps: it asks the
  server for a waiting transfer every few seconds, as the Roku does, since
  Kodi can't hold the server's event stream open for it either;
- looking for the box at home (onscreen/home.py): asking the main server where
  it is, signing in there, and noticing when it comes and goes, so the plugin
  finds the answer ready (kodi/servers.py).

The plugin leaves what it resolved in Window(10000) property
onscreen.playback; the service adopts it when Kodi's player starts that URL.
A heartbeat the server answers with 403 PLAYBACK_STOPPED (an admin stopped
the stream) or PARENTAL_LIMIT stops the player and says why.
"""

import json
import queue
import threading
import time
import urllib.parse

import xbmc
import xbmcgui

from resources.lib.kodi import common, listitems, servers
from resources.lib.onscreen import api, artproxy, playback, upnext

HEARTBEAT_SEC = 10
DEFAULT_ART_PORT = 52872
# How often to ask for a "Play on…" transfer: every few seconds while Kodi
# is in use, less often once it has sat idle for 10 minutes.
TRANSFER_POLL_SEC = 5
TRANSFER_IDLE_POLL_SEC = 30
# After the service switches the subtitles, how long Kodi may take to show
# the switch before a different state means the viewer changed them.
REPICK_SETTLE_SEC = 3
# How often the service looks at the subtitles between onAVChange calls:
# turning them off in the player sends none (Kodi 21.3).
REPICK_POLL_SEC = 2
# The box at home. The main server is asked about it a moment after Kodi has
# started, when the first screens have what they need, and then only now and
# then: more often while there is a box that can't be used yet.
LEARN_AFTER_SEC = 3
LEARN_SEC = 6 * 3600
LEARN_AGAIN_SEC = 1800
# How often to look whether the box is there: while it's the server in use,
# and while the main server is (servers.MAIN_SEC is longer).
CHECK_BOX_SEC = 60
CHECK_MAIN_SEC = 300
# At the soonest, after a server gave no answer.
CHECK_SILENT_SEC = 30


def _expected(select):
    """The subtitle state a selection leaves Kodi in: ("on", position),
    ("off", None), or None when it leaves Kodi's own choice alone."""
    if not isinstance(select, dict):
        return None
    if isinstance(select.get("subtitle"), int):
        return ("on", select["subtitle"])
    if select.get("subtitles_off"):
        return ("off", None)
    return None


def _jsonrpc(method, params):
    resp = json.loads(xbmc.executeJSONRPC(json.dumps({"jsonrpc": "2.0", "id": 1, "method": method, "params": params})))
    if "error" in resp:
        raise RuntimeError("%s: %s" % (method, resp["error"]))
    return resp.get("result")


def _same_stream(resolved, playing):
    if not resolved or not playing:
        return False
    return playing.split("|", 1)[0] == resolved.split("|", 1)[0]


class Tracker(xbmc.Player):
    def __init__(self, service):
        super().__init__()
        self.service = service

    def onAVStarted(self):  # noqa: N802 - Kodi's callback names
        self.service.adopt()

    def onAVChange(self):  # noqa: N802
        # An audio or subtitle switch (also the service's own): tick looks.
        self.service.av_changed = True

    def onPlayBackPaused(self):  # noqa: N802
        self.service.report_now("paused")

    def onPlayBackResumed(self):  # noqa: N802
        self.service.report_now("playing")

    def onPlayBackSeek(self, time_ms, offset_ms):  # noqa: N802
        self.service.report_now("playing")

    def onPlayBackStopped(self):  # noqa: N802
        self.service.finish(ended=False)

    def onPlayBackEnded(self):  # noqa: N802
        self.service.finish(ended=True)

    def onPlayBackError(self):  # noqa: N802
        self.service.finish(ended=False)


class Monitor(xbmc.Monitor):
    def __init__(self, service):
        super().__init__()
        self.service = service

    def onNotification(self, sender, method, data):  # noqa: N802 - Kodi's callback name
        if method == "System.OnWake":
            servers.look_again()  # it may be somewhere else now


class Service:
    def __init__(self):
        self.monitor = Monitor(self)
        self.window = xbmcgui.Window(10000)
        self.lock = threading.Lock()
        self.current = None
        self.jobs = queue.Queue()
        self.player = Tracker(self)
        # Show subtitles across audio switches (start_repick).
        self.repick = None
        self.av_changed = False
        self._repick_polled = 0.0
        self.proxy = None
        self._home = None
        self._home_at = 0.0
        # The box at home: when to ask the main server and when to look, which
        # server was in use the last time (servers.in_use), a change that waits
        # until nothing plays, and what home.Home remembers.
        self.learn_at = self.check_at = self.checked = 0.0
        self.used = None
        self.waiting = False
        self.main_url = self.ip = ""
        self.run_notes = {}
        self._looker = threading.Thread(target=self._look, name="onscreen-home", daemon=True)
        self._worker = threading.Thread(target=self._work, name="onscreen-reports", daemon=True)
        self._poller = threading.Thread(target=self._poll_transfers, name="onscreen-transfers", daemon=True)

    def home(self):
        """The main server and the box at home, with their API clients, rebuilt
        each minute (they carry the capability header, which follows the
        settings), and at once for another main server: the tokens are read
        from the token files on every request, so they are the new one's."""
        url = common.server_url()
        with self.lock:
            if self._home is None or self._home.main.server_url != url or time.monotonic() - self._home_at > 60:
                self._home = servers.servers()
                self._home_at = time.monotonic()
            return self._home

    def client(self):
        """The API client of the server in use. check() has the box prove itself
        each minute, and look() at once in another network."""
        return servers.active(self.home(), CHECK_BOX_SEC + 10)

    def item_client(self, cur):
        """The API client of the server that a playback's item is from, or None
        when that was a box that is no longer known, or no longer there. What
        plays stays with its server, whichever is in use by now."""
        h = self.home()
        if not cur.get("box"):
            return h.main
        if cur["box"] != h.recall():
            return None
        c = h.box.like(h.box.store)
        c.server_url = cur.get("server") or ""
        if not h.still_at(c.server_url):
            self.heard(api.Response(0))
            return None
        return c

    def heard(self, resp):
        """A server gave no answer: look whether it's the other one's turn."""
        if resp.network_error:
            self.check_at = min(self.check_at, self.checked + CHECK_SILENT_SEC)
        return resp

    # ── lifecycle ──

    def run(self):
        common.log("service started")
        self._worker.start()
        self._poller.start()
        self._looker.start()
        self.start_proxy()
        try:
            while not self.monitor.abortRequested():
                if self.monitor.waitForAbort(1):
                    break
                self.tick()
        finally:
            self.finish(ended=False)
            self.jobs.put(None)
            self._worker.join(5)
            if self.proxy:
                self.proxy.stop()
            self.window.clearProperty(common.PROP_ART_PORT)
            common.log("service stopped")

    def start_proxy(self):
        if not common.setting_bool("art_proxy"):
            self.window.clearProperty(common.PROP_ART_PORT)
            return

        def fetch(path, box):
            h = self.home()
            c = h.main
            if box:
                # Only while the box is in use: looking for it is too slow to
                # do for each picture.
                c = self.client()
                if c.box_id != box:
                    return 404, "text/plain", b""
            if not c.server_url or not c.signed_in():
                return 401, "text/plain", b""
            return c.fetch_artwork(path)

        self.proxy = artproxy.ArtProxy(fetch, log=lambda m: common.log(m, xbmc.LOGWARNING))
        port = self.proxy.start(common.setting_int("art_port") or DEFAULT_ART_PORT)
        if port:
            self.window.setProperty(common.PROP_ART_PORT, str(port))
            common.log("artwork proxy on 127.0.0.1:%d" % port)
        else:
            self.proxy = None
            self.window.clearProperty(common.PROP_ART_PORT)
            common.log("artwork proxy: no free port", xbmc.LOGWARNING)

    # ── playback ──

    def adopt(self):
        """The player started something: if it's the stream the plugin just
        resolved, follow it."""
        raw = self.window.getProperty(common.PROP_PLAYBACK)
        try:
            playing = self.player.getPlayingFile()
        except RuntimeError:
            return
        # Kodi reuses its player when another file starts straight away and
        # sends no onPlayBackStopped, so an item still tracked that isn't
        # what plays now has stopped: close it first. Otherwise its position
        # followed the other video's clock (another add-on's video, a local
        # file, OnScreen Live TV) and the end of that one could mark it
        # watched.
        with self.lock:
            cur = self.current
        if cur is not None and not _same_stream(cur.get("url"), playing):
            self.finish(ended=False)
        if not raw:
            return
        try:
            data = json.loads(raw)
        except ValueError:
            self.window.clearProperty(common.PROP_PLAYBACK)
            return
        if not _same_stream(data.get("url"), playing):
            return
        self.window.clearProperty(common.PROP_PLAYBACK)
        self.finish(ended=False)  # a playlist moving on: close the last one
        data["last_ms"] = self._position(data)
        data["reported_at"] = 0.0
        with self.lock:
            self.current = data
        self.report_now("playing")
        self.apply_selection(data.get("select"))
        self.start_repick(data.get("repick"), data.get("select"))
        item = data.get("item") or {}
        if item.get("type") == "episode" and xbmc.getCondVisibility("System.AddonIsEnabled(service.upnext)"):
            self.jobs.put(("upnext", data))

    def apply_selection(self, select):
        """Switch Kodi's player to the tracks the plugin picked (positions
        in Kodi's own audio / subtitle lists, see player.selection)."""
        if not isinstance(select, dict):
            return
        try:
            if isinstance(select.get("audio"), int):
                self.player.setAudioStream(select["audio"])
            if isinstance(select.get("subtitle"), int):
                self.player.setSubtitleStream(select["subtitle"])
                self.player.showSubtitles(True)
            elif select.get("subtitles_off"):
                self.player.showSubtitles(False)
        except RuntimeError as e:  # stopped already
            common.log("track switch: %s" % e, xbmc.LOGWARNING)

    # ── Show subtitles after an audio switch ──

    def start_repick(self, repick, select):
        """Follow audio switches made in Kodi's own menu during a direct play
        under Show subtitles "foreign": each turns on what the new track's
        language calls for (player.repick_map), until the viewer changes
        the subtitles themselves."""
        self.av_changed = False
        if not isinstance(repick, dict) or not isinstance(repick.get("by_audio"), dict):
            self.repick = None
            return
        self.repick = {
            "by_audio": repick["by_audio"],
            "audio": repick.get("audio"),
            "expect": _expected(select),
            "settle_until": time.monotonic() + REPICK_SETTLE_SEC,
        }

    def check_repick(self):
        rp = self.repick
        if rp is None:
            return
        state = self._av_state()
        if state is None:
            return
        audio, subtitle = state
        now = time.monotonic()
        settled = now >= rp["settle_until"]
        if audio == rp["audio"]:
            if rp["expect"] is None or subtitle == rp["expect"]:
                # The baseline, or the service's own switch has landed.
                rp["expect"] = subtitle
                rp["settle_until"] = 0
            elif settled:
                common.log("subtitles changed in the player: audio switches keep them")
                self.repick = None
            return
        # The audio changed. Kodi itself may have moved the subtitles too (it
        # follows a forced track to the new audio language, or turns it off),
        # so they aren't compared here; a viewer's own change was seen while
        # the audio stayed put (the poll in tick).
        rp["audio"] = audio
        sel = rp["by_audio"].get(str(audio))
        if not isinstance(sel, dict):
            rp["expect"] = subtitle
            return
        common.log("audio switched to track %d: subtitles %s" % (audio, sel))
        self.apply_selection(sel)
        rp["expect"] = _expected(sel) or subtitle
        rp["settle_until"] = now + REPICK_SETTLE_SEC

    def _av_state(self):
        """(audio position, ("on", subtitle position) | ("off", None)) of the
        video playing, or None."""
        try:
            players = _jsonrpc("Player.GetActivePlayers", {}) or []
            pid = next((p.get("playerid") for p in players if p.get("type") == "video"), None)
            if pid is None:
                return None
            props = _jsonrpc(
                "Player.GetProperties",
                {"playerid": pid, "properties": ["currentaudiostream", "subtitleenabled", "currentsubtitle"]},
            )
        except (RuntimeError, ValueError, TypeError) as e:
            common.log("player state: %s" % e, xbmc.LOGWARNING)
            return None
        audio = (props.get("currentaudiostream") or {}).get("index")
        if not isinstance(audio, int):
            return None
        sub = props.get("currentsubtitle") or {}
        if props.get("subtitleenabled") and isinstance(sub.get("index"), int):
            return audio, ("on", sub["index"])
        return audio, ("off", None)

    def _position(self, cur):
        try:
            sec = self.player.getTime()
        except RuntimeError:
            return cur.get("last_ms", 0)
        return int(cur.get("offset_ms") or 0) + int(round(max(0.0, sec) * 1000))

    def tick(self):
        with self.lock:
            cur = self.current
        if cur is None or not self.player.isPlaying():
            return
        cur["last_ms"] = self._position(cur)
        if self.av_changed or (self.repick is not None and time.monotonic() - self._repick_polled >= REPICK_POLL_SEC):
            self.av_changed = False
            self._repick_polled = time.monotonic()
            self.check_repick()
        if xbmc.getCondVisibility("Player.Paused"):
            return
        if time.monotonic() - cur["reported_at"] >= HEARTBEAT_SEC:
            self._report(cur, "playing")

    def report_now(self, state):
        with self.lock:
            cur = self.current
        if cur is None:
            return
        cur["last_ms"] = self._position(cur)
        self._report(cur, state)

    def _report(self, cur, state):
        cur["reported_at"] = time.monotonic()
        self.jobs.put(("progress", cur, state, cur["last_ms"]))

    def finish(self, ended):
        with self.lock:
            cur = self.current
            self.current = None
        self.repick = None
        if cur is None:
            return
        duration = cur.get("duration_ms") or 0
        pos = cur.get("last_ms") or 0
        # The end of the stream counts as the end of the item only when the
        # playhead was near it: a session that dropped early mustn't mark
        # the item played.
        if ended and duration and pos >= min(duration * 0.9, duration - 60000):
            pos = duration
        self.jobs.put(("progress", cur, "stopped", pos))
        session = cur.get("session")
        if session and session.get("id"):
            self.jobs.put(("stop_session", cur, session))
        self.jobs.put(("refresh",))

    # ── the report thread ──

    def _work(self):
        while True:
            job = self.jobs.get()
            if job is None:
                return
            try:
                self._do(job)
            except Exception as e:  # noqa: BLE001 - keep the thread alive
                common.log("report: %s" % e, xbmc.LOGWARNING)

    def _do(self, job):
        kind = job[0]
        if kind == "progress":
            _, cur, state, pos = job
            body = {
                "view_offset_ms": int(pos),
                "duration_ms": int(cur.get("duration_ms") or 0),
                "state": state,
                "client_name": common.device_name(),
                "decision": cur.get("decision") or "",
                "file_id": cur.get("file_id") or "",
            }
            c = self.item_client(cur)
            if c is None:
                return
            resp = self.heard(c.report_progress(cur["item_id"], body))
            if state != "stopped":
                self._check_refusal(cur, resp)
        elif kind == "stop_session":
            _, cur, session = job
            c = self.item_client(cur)
            if c is not None:
                c.transcode_stop(session["id"], session.get("token") or "")
        elif kind == "upnext":
            self._send_upnext(job[1])
        elif kind == "refresh":
            if xbmc.getInfoLabel("Container.FolderPath").startswith("plugin://%s/" % common.ADDON_ID):
                xbmc.executebuiltin("Container.Refresh")

    def _send_upnext(self, cur):
        """Hand Up Next the current and next episode (after a lookup that
        takes a few requests, so on this thread)."""
        c = self.item_client(cur)
        if c is None:
            return
        item = dict(cur.get("item") or {}, id=cur.get("item_id"))
        try:
            nxt, next_season = upnext.find_next(c, item)
            if nxt is None:
                return
            season = c.item(item["parent_id"])
            show_id = item.get("grandparent_id") or season.get("parent_id")
            show = c.item(show_id) if show_id else {}
            current = c.item(item["id"])
        except api.ApiError as e:
            common.log("up next: %s" % e, xbmc.LOGWARNING)
            return
        with self.lock:
            if self.current is not cur:
                return  # playback moved on meanwhile
        art = listitems.ArtResolver(c)
        req = upnext.notification(
            common.ADDON_ID,
            upnext.episode_info(current, show, season.get("index"), art.url),
            upnext.episode_info(nxt, show, next_season, art.url),
            listitems.plugin_url("play", id=nxt["id"], s="video", b=c.box_id),
        )
        xbmc.executeJSONRPC(json.dumps(req))
        common.log("up next: %s after %s" % (nxt.get("id"), item.get("id")))

    # ── "Play on…" ──

    def _poll_transfers(self):
        while not self.monitor.abortRequested():
            idle = xbmc.getGlobalIdleTime() > 600
            if self.monitor.waitForAbort(TRANSFER_IDLE_POLL_SEC if idle else TRANSFER_POLL_SEC):
                return
            if not common.setting_bool("receive_transfers"):
                continue
            try:
                self.claim_transfer()
            except Exception as e:  # noqa: BLE001 - keep polling
                common.log("transfer poll: %s" % e, xbmc.LOGWARNING)

    def claim_transfer(self):
        """Start a transfer the server holds for this Kodi, if any."""
        c = self.client()
        if not c.server_url or not c.signed_in():
            return
        resp = self.heard(c.claim_transfer(common.device_name()))
        if resp.status != 200 or not isinstance(resp.data, dict) or not resp.data.get("item_id"):
            return
        start = resp.data.get("position_ms")
        params = {"id": resp.data["item_id"], "b": c.box_id}
        if isinstance(start, int) and start > 0:
            params["start"] = str(start)
        common.log("play-on transfer: %s at %s ms" % (params["id"], start))
        xbmc.executebuiltin("PlayMedia(%s)" % listitems.plugin_url("play", **params))

    # ── the box at home ──

    def _look(self):
        while not self.monitor.abortRequested():
            try:
                self.look()
            except Exception as e:  # noqa: BLE001 - keep looking
                common.log("box at home: %s" % e, xbmc.LOGWARNING)
                self.check_at = time.monotonic() + CHECK_MAIN_SEC
            if self.monitor.waitForAbort(1):
                return

    def look(self):
        """Once a second: whatever is due."""
        now = time.monotonic()
        ip = xbmc.getIPAddress()
        if ip != self.ip:
            self.ip = ip
            servers.look_again()  # another network, where the box isn't, or is
        if common.server_url() != self.main_url or self.window.getProperty(common.PROP_LOOK):
            # Kodi has just started or was asleep, somebody signed in or out,
            # it's another network, or another main server.
            self.window.clearProperty(common.PROP_LOOK)
            self.run_notes.pop("away", None)
            self.main_url = common.server_url()
            self.check_at, self.learn_at = now, now + LEARN_AFTER_SEC
        if self.waiting and not self.player.isPlaying():
            self.waiting = False
            self.check_at = now
        if now >= self.learn_at:
            self.learn()
        elif now >= self.check_at:
            self.check()
        used = servers.in_use()
        if used is not None and used != self.used and not self.player.isPlaying():
            before, self.used = self.used, used
            self.changed(before, used)

    def check(self):
        """Look whether the box is there. Not away from home, unless it has been
        found all the same (the main server goes by the public address)."""
        h = servers.servers(self.monitor.waitForAbort, self.run_notes)
        used = self.in_use()
        self.use(h, not (self.run_notes.get("away") and not used) and h.find(bool(used)))

    def learn(self):
        """Ask the main server about the box, and sign in there."""
        # Not again at once when this goes wrong (a full disk, say).
        self.learn_at = time.monotonic() + LEARN_AGAIN_SEC
        h = servers.servers(self.monitor.waitForAbort, self.run_notes)
        found = h.learn()
        used = self.in_use()
        if found is None or (self.run_notes.get("away") and used):
            found = h.find(bool(used))
        self.use(h, found)
        known = h.box.box_id and not found
        self.learn_at = time.monotonic() + (LEARN_AGAIN_SEC if known else LEARN_SEC)

    def in_use(self):
        """servers.in_use(), or what it was until somebody had to look again: a
        box that is found again then was in use all the time."""
        used = servers.in_use()
        return self.used if used is None else used

    def use(self, h, box):
        """Go by what was found. To the box only while nothing plays: it waits
        until that's over."""
        self.checked = time.monotonic()
        self.check_at = self.checked + (CHECK_BOX_SEC if box else CHECK_MAIN_SEC)
        self.waiting = bool(box and not self.in_use() and self.player.isPlaying())
        if self.waiting:
            box = False
        if h.box.box_id or self.used is not None:
            servers.keep(h, box)  # without a box there's nothing to say

    def changed(self, before, used):
        """Another server is in use, whoever found out. Not told while
        something plays: the folder under it is looked at afterwards."""
        servers.show(servers.servers())
        if before is None and not used:
            return  # Kodi has just started: nothing was on the screen before
        common.log("using %s" % ("the box at home" if used else "the main server"))
        root = "plugin://%s/" % common.ADDON_ID
        path = xbmc.getInfoLabel("Container.FolderPath")
        if not path.startswith(root):
            return
        at = dict(urllib.parse.parse_qsl(urllib.parse.urlsplit(path).query))
        if "action" not in at:
            xbmc.executebuiltin("Container.Refresh")  # the menu, now the other server's
        elif before and ("b" in at or "id" not in at):
            # What's on the screen is on the box, which is gone: start over.
            # A folder of the main server is still good.
            menu = root + ("?s=" + at["s"] if at.get("s") else "")
            xbmc.executebuiltin("Container.Update(%s,replace)" % menu)

    def _check_refusal(self, cur, resp):
        plan = playback.refusal(resp)
        if plan is None:
            return
        with self.lock:
            still = self.current is cur
        if not still:
            return
        from resources.lib.kodi import player as plugin_player  # the sentences

        message = plugin_player.refusal_text(plan)
        common.log("server stopped playback: %s" % plan.code)
        self.player.stop()
        title = common.t("watch_limit") if plan.code == "PARENTAL_LIMIT" else "OnScreen"
        xbmcgui.Dialog().ok(title, message)


def run():
    Service().run()
