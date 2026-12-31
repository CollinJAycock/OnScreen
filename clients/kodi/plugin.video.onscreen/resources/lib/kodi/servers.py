"""Which server the add-on talks to: the main server, or the box at home
(onscreen/home.py).

What has an id is only good on the server it came from. So the add-on's URLs
say when that is the box (b=<its id>), and such a URL goes to the box and any
other one with an id to the main server, wherever Kodi kept it: a favourite, a
widget, its own database, the folder on the screen. Only what has no id (the
root menu, the home rows, the watchlist, search) is asked of the server in use.
The main server's URLs are the ones they have always been.

Kodi starts an interpreter for each folder, so the answer to "is the box
there?" is kept in a property of Kodi's main window for a short time. The
service looks after it (kodi/service.py). Without a box there's nothing to ask
and nothing kept.
"""

import json
import os
import time

import xbmc
import xbmcgui

from resources.lib.kodi import common
from resources.lib.onscreen import api, home

# How long an answer counts. The box proves itself again after a few seconds,
# which takes it milliseconds; that it isn't there costs FIND_SEC to find out,
# and the service looks again before this is over.
BOX_SEC = 20
MAIN_SEC = 900


def _window():
    return xbmcgui.Window(10000)


def servers(wait=None, run=None):
    """The two servers as they're set up now (a home.Home)."""
    folder = common.profile_dir()
    main = common.client()
    box = api.Client(
        "", api.FileTokenStore(os.path.join(folder, "box.json")), headers=main.headers, opener=api.direct_opener()
    )
    file = api.FileTokenStore(os.path.join(folder, "home.json"), fields=home.FIELDS)
    return home.Home(main, box, file, common.device_name(), wait, run)


def _kept():
    """{"box": its id or "", "at": its address, "t": when that was found}."""
    try:
        d = json.loads(_window().getProperty(common.PROP_SERVER))
    except ValueError:
        return {}
    return d if isinstance(d, dict) else {}


def in_use():
    """The id of the box while it is the server in use, "" for the main server,
    None when nobody has looked yet."""
    return _kept().get("box")


def keep(h, box):
    """Use the box (at the address where it has just proven itself), or the
    main server."""
    d = {"box": h.box.box_id if box else "", "at": h.box.server_url if box else "", "t": time.monotonic()}
    _window().setProperty(common.PROP_SERVER, json.dumps(d))
    return h.box if box else h.main


def look_again():
    """Have the service ask the main server about the box soon (somebody signed
    in or out, or changed the server), and nobody go by what was found before."""
    _window().clearProperty(common.PROP_SERVER)
    _window().setProperty(common.PROP_LOOK, "1")


def active(h, sec=BOX_SEC):
    """The client of the server in use. sec: for how long it's enough that the
    box was there."""
    if not h.recall() or not h.same_person():
        if in_use():
            keep(h, False)  # signed out on one of the two
        return h.main
    d = _kept()
    age = time.monotonic() - d["t"] if isinstance(d.get("t"), (int, float)) else MAIN_SEC
    if d.get("box") == h.box.box_id and d.get("at") and 0 <= age < sec:
        h.box.server_url = d["at"]
        return h.box
    if d.get("box") == "" and 0 <= age < MAIN_SEC:
        return h.main
    return again(h)


def again(h):
    """Look for the box, whatever was found before."""
    if h.recall():
        return keep(h, h.find(bool(in_use())))
    if in_use():
        keep(h, False)  # signed out on the main server, which ends both
    return h.main


def of_url(h, params):
    """The client that a plugin URL is for. None: it's from a box that can't be
    used now, or isn't there any more."""
    box = params.get("b")
    if not box:
        return h.main if "id" in params else active(h)
    if box != h.recall() or not h.same_person():
        return None
    looked = _kept().get("t")
    if active(h) is h.box:
        return h.box
    if _kept().get("t") != looked or not h.find():
        return None  # it wasn't there just now
    if not xbmc.Player().isPlaying():
        keep(h, True)
    return h.box


def lost(h, client, error):
    """After a request that failed (an api.ApiError): look again when the
    server gave no answer or ended the sign-in. True when another server than
    client is in use from now on."""
    if not h.box.box_id and not client.box_id:
        return False
    if error.status not in (0, 401) or error.code == api.CLEARTEXT_REMOTE:
        return False
    return again(h).box_id != client.box_id


def at_home(h):
    """The sentence that says that the add-on plays from the box, or ""."""
    box = h.stored()
    return common.t("at_home", name=box["name"]) if box and in_use() == box["id"] else ""


def show(h):
    """Have the add-on's settings say so too."""
    text = at_home(h)
    if common.setting("at_home") != text:
        common.addon().setSetting("at_home", text)
