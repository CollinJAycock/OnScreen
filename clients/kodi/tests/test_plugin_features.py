"""The 0.2 features against the Kodi stand-ins and the fake server: track
choices, burn-in, explicit start, photos, Live TV, Up Next and "Play on…"."""

import base64
import json
import urllib.parse

from conftest import sign_in
from test_plugin import playback_prop, resolved, run

FILE = {
    "id": "f1",
    "stream_token": "ST",
    "container": "matroska",
    "video_codec": "h264",
    "duration_ms": 600000,
    "audio_streams": [
        {"index": 1, "codec": "ac3", "channels": 6, "language": "eng"},
        {"index": 2, "codec": "ac3", "channels": 6, "language": "spa"},
    ],
    "subtitle_streams": [
        {"index": 3, "codec": "subrip", "language": "eng"},
        {"index": 4, "codec": "hdmv_pgs_subtitle", "language": "spa", "image_based": True},
        {"index": 5, "codec": "subrip", "language": "spa"},
    ],
}
ITEM = {"id": "m1", "type": "movie", "title": "Two Tracks", "duration_ms": 600000, "view_offset_ms": 0, "files": [FILE]}


def setup(server, decision, prefs=None, session=None):
    server.routes[("GET", "/api/v1/items/m1")] = (200, {"data": ITEM})
    server.routes[("POST", "/api/v1/items/m1/playback-decision")] = (200, {"data": {"decision": decision}})
    server.routes[("GET", "/api/v1/users/me/preferences")] = (200, {"data": prefs or {}})
    for idx in (3, 5):
        server.routes[("GET", "/media/subtitles/f1/%d" % idx)] = (200, b"WEBVTT\n", "text/vtt")
    server.routes[("POST", "/api/v1/items/m1/transcode")] = session or (
        200,
        {"data": {"session_id": "S", "token": "T", "playlist_url": "/p.m3u8", "full_timeline": True}},
    )


def test_direct_play_switches_to_the_preferred_language(kodi, server):
    sign_in(kodi)
    setup(server, "directPlay", {"preferred_audio_lang": "es", "preferred_subtitle_lang": "es"})
    run("action=play&id=m1")
    assert resolved(kodi)[0]
    # Kodi lists the file's own tracks: Spanish audio is the second; of the
    # two Spanish subtitles the text one (third stream) beats the PGS one.
    assert playback_prop(kodi)["select"] == {"audio": 1, "subtitle": 2, "subtitles_off": False}


FOREIGN = {"preferred_audio_lang": "spa", "preferred_subtitle_lang": "en", "subtitle_mode": "foreign"}


def test_foreign_audio_turns_on_the_full_track(kodi, server):
    sign_in(kodi)
    setup(server, "directPlay", FOREIGN)
    run("action=play&id=m1")
    prop = playback_prop(kodi)
    # Spanish audio isn't in the subtitle language: the English text track.
    assert prop["select"] == {"audio": 1, "subtitle": 0, "subtitles_off": False}
    # A switch to the English audio in Kodi's menu turns it off again.
    assert prop["repick"] == {
        "by_audio": {"0": {"subtitle": None, "subtitles_off": True}, "1": {"subtitle": 0, "subtitles_off": False}},
        "audio": 1,
    }


def test_audio_in_the_subtitle_language_keeps_them_off(kodi, server):
    sign_in(kodi)
    setup(server, "directPlay", dict(FOREIGN, preferred_audio_lang="eng"))
    run("action=play&id=m1")
    prop = playback_prop(kodi)
    assert prop["select"] == {"audio": 0, "subtitle": None, "subtitles_off": False}  # Kodi's own (forced only)
    assert prop["repick"]["audio"] == 0


def test_older_server_forced_switch_still_works(kodi, server):
    sign_in(kodi)
    setup(
        server,
        "directPlay",
        {"preferred_audio_lang": "spa", "preferred_subtitle_lang": "en", "forced_subtitles_only": True},
    )
    run("action=play&id=m1")
    prop = playback_prop(kodi)
    assert prop["select"]["subtitle"] is None and prop["repick"] is None  # forced only: no English forced track


def test_no_repick_in_a_session_or_with_options(kodi, server):
    sign_in(kodi)
    setup(server, "directStream", FOREIGN)
    run("action=play&id=m1")
    prop = playback_prop(kodi)
    assert prop["repick"] is None
    assert prop["select"] == {"audio": None, "subtitle": 0, "subtitles_off": False}  # the English file
    kodi["gui"].answers["select"].extend([0, 1, 1])  # night mode: off; audio: Spanish; subtitles: English
    setup(server, "directPlay", FOREIGN)
    run("action=play&id=m1&options=1")
    assert playback_prop(kodi)["repick"] is None


def test_service_follows_audio_switches_until_the_viewer_picks(kodi, server):
    from resources.lib.kodi import service

    sign_in(kodi)
    setup(server, "directPlay", FOREIGN)
    run("action=play&id=m1")
    url = playback_prop(kodi)["url"]
    xbmc = kodi["xbmc"]
    svc = service.Service()
    svc.player.is_playing = True
    svc.player.playing_file = url
    svc.adopt()
    assert svc.player.switched == [("audio", 1), ("subtitle", 0), ("show", True)]
    svc.player.switched = []

    def state(audio, on, sub=None):
        xbmc.player_props = {
            "currentaudiostream": {"index": audio},
            "subtitleenabled": on,
            "currentsubtitle": {"index": sub} if sub is not None else {},
        }
        svc.av_changed = True
        svc.tick()

    state(1, True, 0)  # Kodi shows what the service set
    assert svc.player.switched == []
    state(0, True, 0)  # the viewer picks the English audio
    assert svc.player.switched == [("show", False)]
    state(0, False)  # the switch lands
    state(1, False)  # back to Spanish: the full English track again
    assert svc.player.switched == [("show", False), ("subtitle", 0), ("show", True)]
    state(1, True, 0)
    svc.repick["settle_until"] = 0
    state(1, True, 2)  # the viewer picks another subtitle themselves
    assert svc.repick is None
    svc.player.switched = []
    state(0, True, 2)  # later audio switches leave it alone
    assert svc.player.switched == []
    svc.finish(ended=False)


def test_service_sees_subtitles_turned_off_at_the_next_audio_switch(kodi, server):
    from resources.lib.kodi import service

    sign_in(kodi)
    setup(server, "directPlay", FOREIGN)
    run("action=play&id=m1")
    xbmc = kodi["xbmc"]
    svc = service.Service()
    svc.player.is_playing = True
    svc.player.playing_file = playback_prop(kodi)["url"]
    svc.adopt()
    svc.player.switched = []
    xbmc.player_props = {"currentaudiostream": {"index": 1}, "subtitleenabled": True, "currentsubtitle": {"index": 0}}
    svc.av_changed = True
    svc.tick()  # settled on what the service set
    # The viewer turns them off in the player: Kodi 21.3 sends no onAVChange
    # for that, so the service's poll sees it.
    xbmc.player_props = {"currentaudiostream": {"index": 1}, "subtitleenabled": False, "currentsubtitle": {"index": 0}}
    svc._repick_polled = 0.0
    svc.tick()
    assert svc.repick is None
    xbmc.player_props = {"currentaudiostream": {"index": 0}, "subtitleenabled": False, "currentsubtitle": {"index": 0}}
    svc.av_changed = True
    svc.tick()  # a later audio switch leaves them off
    assert svc.player.switched == []
    svc.finish(ended=False)


def test_service_overrides_kodis_own_forced_switch(kodi, server):
    from resources.lib.kodi import service

    sign_in(kodi)
    setup(server, "directPlay", dict(FOREIGN, preferred_audio_lang="eng"))
    run("action=play&id=m1")
    xbmc = kodi["xbmc"]
    svc = service.Service()
    svc.player.is_playing = True
    svc.player.playing_file = playback_prop(kodi)["url"]
    svc.adopt()
    xbmc.player_props = {"currentaudiostream": {"index": 0}, "subtitleenabled": False, "currentsubtitle": {}}
    svc.av_changed = True
    svc.tick()  # English audio, nothing forced in English: off, the baseline
    svc.player.switched = []
    # Spanish audio. Kodi follows a forced track to the new language by
    # itself, so the subtitles may have moved with the switch.
    xbmc.player_props = {"currentaudiostream": {"index": 1}, "subtitleenabled": True, "currentsubtitle": {"index": 2}}
    svc.av_changed = True
    svc.tick()
    assert svc.player.switched == [("subtitle", 0), ("show", True)]  # the full English track
    svc.finish(ended=False)


def test_session_gets_the_audio_track_and_the_subtitle_file(kodi, server):
    sign_in(kodi)
    setup(server, "directStream", {"preferred_audio_lang": "spa", "preferred_subtitle_lang": "es"})
    run("action=play&id=m1")
    body = server.calls("POST", "/api/v1/items/m1/transcode")[0].json()
    assert body["audio_stream_index"] == 1 and "burn_subtitle_stream_index" not in body
    ok, li = resolved(kodi)
    # Text tracks only (the PGS one can't become a file): Spanish first.
    assert [p.rsplit("\\", 1)[-1].rsplit("/", 1)[-1] for p in li.subtitles] == ["Track 3.spa.vtt", "Track 1.eng.vtt"]
    assert playback_prop(kodi)["select"] == {"audio": None, "subtitle": 0, "subtitles_off": False}


def test_play_with_options_burns_in_a_picture_subtitle(kodi, server):
    sign_in(kodi)
    setup(server, "directStream")
    kodi["gui"].answers["select"].extend([0, 1, 2])  # night mode: off; audio: Spanish; subtitles: the PGS track
    run("action=play&id=m1&options=1")
    sels = [s for s in kodi["gui"].shown if s[0] == "select"]
    assert sels.pop(0)[1:] == ("Night mode", ["Off", "On · Quieter loud scenes, clearer speech"])
    assert sels[0][2] == ["English (AC3 5.1)", "Spanish (AC3 5.1)"]
    assert sels[1][2] == ["Off", "English", "Spanish (burned in)", "Spanish"]
    body = server.calls("POST", "/api/v1/items/m1/transcode")[0].json()
    assert body["burn_subtitle_stream_index"] == 4 and body["video_copy"] is False and body["audio_stream_index"] == 1
    prop = playback_prop(kodi)
    assert prop["decision"] == "transcode" and prop["select"]["subtitle"] is None


def test_refused_burn_in_plays_without_it(kodi, server):
    sign_in(kodi)
    calls = []

    def start(req):
        calls.append(req.json())
        if len(calls) == 1:
            return 503, {"error": {"code": "BURN_IN_UNAVAILABLE", "message": "no worker"}}
        return 200, {"data": {"session_id": "S", "token": "T", "playlist_url": "/p.m3u8", "full_timeline": True}}

    setup(server, "directStream", session=start)
    kodi["gui"].answers["select"].extend([0, 0, 2])
    run("action=play&id=m1&options=1")
    assert "burn_subtitle_stream_index" in calls[0] and "burn_subtitle_stream_index" not in calls[1]
    assert any(s[0] == "ok" and "can't burn" in s[2] for s in kodi["gui"].shown)
    assert resolved(kodi)[0]


def test_options_subtitles_off_in_a_direct_play(kodi, server):
    sign_in(kodi)
    setup(server, "directPlay")
    kodi["gui"].answers["select"].extend([0, 0, 0])
    run("action=play&id=m1&options=1")
    assert playback_prop(kodi)["select"] == {"audio": 0, "subtitle": None, "subtitles_off": True}


def test_explicit_start_skips_the_resume_question(kodi, server):
    sign_in(kodi)
    setup(server, "directPlay")
    server.routes[("GET", "/api/v1/items/m1")] = (200, {"data": dict(ITEM, view_offset_ms=120000)})
    run("action=play&id=m1&start=90000")
    assert not [s for s in kodi["gui"].shown if s[0] == "contextmenu"]
    assert resolved(kodi)[1].video.fields["ResumePoint"] == (90.0, 600.0)


def test_growing_session_offers_inputstream_adaptive_once(kodi, server):
    sign_in(kodi)
    setup(server, "transcode", session=(200, {"data": {"session_id": "S", "token": "T", "playlist_url": "/p.m3u8"}}))
    run("action=play&id=m1")
    assert "InstallAddon(inputstream.adaptive)" in kodi["xbmc"].builtins
    assert kodi["addon"].settings["offer_adaptive"] is False
    kodi["xbmc"].builtins.clear()
    kodi["plugin"].reset()
    run("action=play&id=m1")
    assert "InstallAddon(inputstream.adaptive)" not in kodi["xbmc"].builtins  # once


def test_photos_list_the_images(kodi, server):
    sign_in(kodi, asset="AT")
    server.routes[("GET", "/api/v1/libraries")] = (
        200,
        {"data": [{"id": "P", "name": "Photos", "type": "photo"}, {"id": "M", "name": "Movies", "type": "movie"}]},
    )
    run("content_type=image")
    assert [li.label for _, li, _ in kodi["plugin"].directory] == ["Photos", "Settings"]
    kodi["plugin"].reset()
    server.routes[("GET", "/api/v1/libraries/P/items")] = (
        200,
        {
            "data": [{"id": "0ecfaca8-cdd7-44cb-a51e-9f75a90d4330", "type": "photo", "title": "IMG_1"}],
            "meta": {"total": 1},
        },
    )
    kodi["gui"].Window().setProperty("onscreen.artport", "52872")
    run("action=photos&id=P&s=image")
    url, li, folder = kodi["plugin"].directory[0]
    assert url == "http://127.0.0.1:52872/photo/0ecfaca8-cdd7-44cb-a51e-9f75a90d4330.jpg?w=3840" and not folder
    assert li.mime == "image/jpeg" and li.art["thumb"].endswith(".jpg?w=480")
    assert server.requests[-1].query["sort"] == "taken_at" and server.requests[-1].query["sort_dir"] == "desc"
    assert kodi["plugin"].content == ["images"]


def test_live_tv(kodi, server):
    sign_in(kodi, asset="AT")
    server.routes[("GET", "/api/v1/hub")] = (200, {"data": {}})
    server.routes[("GET", "/api/v1/libraries")] = (200, {"data": []})
    server.routes[("GET", "/api/v1/system/capabilities")] = (200, {"data": {"features": {"live_tv": True}}})
    run("content_type=video")
    labels = [li.label for _, li, _ in kodi["plugin"].directory]
    assert "Live TV" in labels
    kodi["plugin"].reset()
    server.routes[("GET", "/api/v1/tv/channels")] = (200, {"data": [{"id": "c1", "number": "2", "name": "Two"}]})
    server.routes[("GET", "/api/v1/tv/channels/now-next")] = (500, {"error": {"code": "X"}})  # guide down
    run("action=channels&s=video")
    url, li, _ = kodi["plugin"].directory[0]
    assert li.label == "2  Two" and li.props["IsPlayable"] == "true"
    kodi["plugin"].reset()
    run(urllib.parse.urlsplit(url).query)
    ok, li = resolved(kodi)
    assert ok and li.path == server.url + "/api/v1/tv/channels/c1/stream.m3u8?token=AT"
    assert li.mime == "application/vnd.apple.mpegurl"
    assert playback_prop(kodi) is None  # nothing to report progress for


def test_live_tv_hidden_without_the_feature(kodi, server):
    sign_in(kodi)
    server.routes[("GET", "/api/v1/hub")] = (200, {"data": {}})
    server.routes[("GET", "/api/v1/libraries")] = (200, {"data": []})
    server.routes[("GET", "/api/v1/system/capabilities")] = (200, {"data": {"features": {"live_tv": False}}})
    run("content_type=video")
    assert "Live TV" not in [li.label for _, li, _ in kodi["plugin"].directory]


def service_with(kodi, data, url):
    from resources.lib.kodi import service

    kodi["gui"].Window().setProperty("onscreen.playback", json.dumps(dict(data, url=url)))
    svc = service.Service()
    svc._worker.start()
    svc.player.is_playing = True
    svc.player.playing_file = url
    return svc


def finish(svc):
    svc.jobs.put(None)
    svc._worker.join(10)


def test_service_applies_the_track_choice(kodi, server):
    sign_in(kodi)
    server.routes[("PUT", "/api/v1/items/m1/progress")] = (204, None)
    svc = service_with(
        kodi, {"item_id": "m1", "select": {"audio": 1, "subtitle": 2, "subtitles_off": False}}, "http://x/a"
    )
    svc.adopt()
    finish(svc)
    assert svc.player.switched == [("audio", 1), ("subtitle", 2), ("show", True)]


def test_service_hands_up_next_the_next_episode(kodi, server):
    sign_in(kodi)
    kodi["xbmc"].conditions["System.AddonIsEnabled(service.upnext)"] = True
    server.routes[("PUT", "/api/v1/items/e1/progress")] = (204, None)
    server.routes[("GET", "/api/v1/items/s1")] = (
        200,
        {"data": {"id": "s1", "type": "season", "index": 1, "parent_id": "sh"}},
    )
    server.routes[("GET", "/api/v1/items/s1/children")] = (
        200,
        {
            "data": [
                {"id": "e1", "type": "episode", "index": 1},
                {"id": "e2", "type": "episode", "index": 2, "title": "Two"},
            ]
        },
    )
    server.routes[("GET", "/api/v1/items/sh")] = (200, {"data": {"id": "sh", "type": "show", "title": "Kodi Show"}})
    server.routes[("GET", "/api/v1/items/e1")] = (
        200,
        {"data": {"id": "e1", "type": "episode", "index": 1, "title": "One"}},
    )
    item = {"type": "episode", "index": 1, "parent_id": "s1", "grandparent_id": "sh"}
    svc = service_with(kodi, {"item_id": "e1", "item": item}, "http://x/e1")
    svc.adopt()
    finish(svc)
    sent = kodi["xbmc"].notifications
    assert len(sent) == 1 and sent[0]["message"] == "upnext_data"
    data = json.loads(base64.b64decode(sent[0]["data"][0]))
    assert data["current_episode"]["title"] == "One" and data["next_episode"]["title"] == "Two"
    assert data["next_episode"]["showtitle"] == "Kodi Show" and data["next_episode"]["season"] == 1
    assert "action=play" in data["play_url"] and "id=e2" in data["play_url"]


def test_service_skips_up_next_when_it_is_not_installed(kodi, server):
    sign_in(kodi)
    server.routes[("PUT", "/api/v1/items/e1/progress")] = (204, None)
    svc = service_with(kodi, {"item_id": "e1", "item": {"type": "episode", "parent_id": "s1"}}, "http://x/e1")
    svc.adopt()
    finish(svc)
    assert kodi["xbmc"].notifications == []


def test_play_on_transfer_starts_playback(kodi, server):
    from resources.lib.kodi import service

    sign_in(kodi)
    server.routes[("POST", "/api/v1/playback/transfer/claim")] = (
        200,
        {"data": {"item_id": "m1", "position_ms": 754000}},
    )
    service.Service().claim_transfer()
    claim = server.calls("POST", "/api/v1/playback/transfer/claim")[0]
    assert claim.json()["client_name"].startswith("Kodi")
    cmd = kodi["xbmc"].builtins[-1]
    assert cmd.startswith("PlayMedia(plugin://plugin.video.onscreen/?") and "id=m1" in cmd and "start=754000" in cmd


def test_play_on_nothing_waiting(kodi, server):
    from resources.lib.kodi import service

    sign_in(kodi)
    server.routes[("POST", "/api/v1/playback/transfer/claim")] = (204, None)
    service.Service().claim_transfer()
    assert kodi["xbmc"].builtins == []


# ── Night mode ──────────────────────────────────────────────────────────────

UNAVAILABLE = ("notification", "Night mode isn't available for this video on this server.")


def night_server(server, decision, start_echo=True, **decision_extra):
    """A server with night mode: it echoes the request's night_mode."""
    setup(server, decision)

    def decide(req):
        out = dict(decision_extra, decision=decision)
        if req.json().get("night_mode"):
            out.update(decision="transcode" if decision == "transcode" else "directStream", night_mode=True)
        return 200, {"data": out}

    def start(req):
        out = {"session_id": "S", "token": "T", "playlist_url": "/p.m3u8", "full_timeline": True}
        if req.json().get("night_mode") and start_echo:
            out["night_mode"] = True
        return 200, {"data": out}

    server.routes[("POST", "/api/v1/items/m1/playback-decision")] = decide
    server.routes[("POST", "/api/v1/items/m1/transcode")] = start


def bodies(server, route):
    return [r.json() for r in server.calls("POST", "/api/v1/items/m1/" + route)]


def test_night_mode_off_is_not_sent(kodi, server):
    sign_in(kodi)
    night_server(server, "directStream")
    run("action=play&id=m1")
    assert bodies(server, "playback-decision") == [{"file_id": "f1"}]
    assert "night_mode" not in bodies(server, "transcode")[0]


def test_night_mode_setting_plays_a_filtered_session(kodi, server):
    sign_in(kodi)
    kodi["addon"].settings["night_mode"] = True
    night_server(server, "directPlay")
    run("action=play&id=m1")
    assert bodies(server, "playback-decision") == [{"file_id": "f1", "night_mode": True}]
    body = bodies(server, "transcode")[0]
    assert body["night_mode"] is True and body["video_copy"] is True
    ok, li = resolved(kodi)
    assert ok and li.path.endswith("/p.m3u8") and playback_prop(kodi)["decision"] == "directStream"


def test_night_mode_on_an_older_server_plays_as_before(kodi, server):
    sign_in(kodi)
    kodi["addon"].settings["night_mode"] = True
    setup(server, "directPlay")  # ignores night_mode, echoes nothing
    run("action=play&id=m1")
    assert bodies(server, "transcode") == []
    assert "/media/stream/f1" in resolved(kodi)[1].path
    assert UNAVAILABLE not in kodi["gui"].shown  # not asked for just now


def test_night_mode_without_a_decision_still_starts_a_session(kodi, server):
    sign_in(kodi)
    kodi["addon"].settings["night_mode"] = True
    night_server(server, "directPlay")
    server.routes[("POST", "/api/v1/items/m1/playback-decision")] = (500, {"error": {"code": "INTERNAL"}})
    run("action=play&id=m1")
    body = bodies(server, "transcode")[0]
    assert body["night_mode"] is True and body["video_copy"] is True
    # Nor a session: the file plays by itself, as without night mode.
    server.routes[("POST", "/api/v1/items/m1/transcode")] = (500, {"error": {"code": "INTERNAL"}})
    kodi["plugin"].reset()
    run("action=play&id=m1")
    ok, li = resolved(kodi)
    assert ok and "/media/stream/f1" in li.path


def test_options_turn_night_mode_on_for_one_play(kodi, server):
    sign_in(kodi)
    night_server(server, "directPlay")
    kodi["gui"].answers["select"].extend([1, 0, 0])  # night mode: on; default audio; subtitles off
    run("action=play&id=m1&options=1")
    assert bodies(server, "transcode")[0]["night_mode"] is True
    assert kodi["addon"].settings["night_mode"] is False  # the setting is untouched
    assert UNAVAILABLE not in kodi["gui"].shown


def test_options_say_when_night_mode_is_not_available(kodi, server):
    sign_in(kodi)
    setup(server, "directPlay")  # an older server
    kodi["gui"].answers["select"].extend([1, 0, 0])
    run("action=play&id=m1&options=1")
    assert resolved(kodi)[0] and UNAVAILABLE in kodi["gui"].shown
    # The decision promised it, the session didn't deliver.
    kodi["gui"].shown.clear()
    night_server(server, "directPlay", start_echo=False)
    kodi["gui"].answers["select"].extend([1, 0, 0])
    run("action=play&id=m1&options=1")
    assert resolved(kodi)[0] and UNAVAILABLE in kodi["gui"].shown


def test_options_turn_the_night_mode_setting_off_for_one_play(kodi, server):
    sign_in(kodi)
    kodi["addon"].settings["night_mode"] = True
    night_server(server, "directPlay")
    kodi["gui"].answers["select"].extend([0, 0, 0])
    run("action=play&id=m1&options=1")
    assert bodies(server, "playback-decision") == [{"file_id": "f1"}]
    assert "/media/stream/f1" in resolved(kodi)[1].path


def test_backing_out_of_the_night_mode_question_does_not_play(kodi, server):
    sign_in(kodi)
    night_server(server, "directPlay")
    run("action=play&id=m1&options=1")
    assert resolved(kodi)[0] is False and bodies(server, "playback-decision") == []


def test_refused_burn_in_keeps_night_mode(kodi, server):
    sign_in(kodi)
    calls = []

    def start(req):
        calls.append(req.json())
        if len(calls) == 1:
            return 503, {"error": {"code": "BURN_IN_UNAVAILABLE", "message": "no worker"}}
        return 200, {"data": {"session_id": "S", "playlist_url": "/p.m3u8", "full_timeline": True, "night_mode": True}}

    night_server(server, "directStream")
    server.routes[("POST", "/api/v1/items/m1/transcode")] = start
    kodi["gui"].answers["select"].extend([1, 0, 2])
    run("action=play&id=m1&options=1")
    assert [c.get("night_mode") for c in calls] == [True, True]
    assert UNAVAILABLE not in kodi["gui"].shown


def test_night_mode_is_not_for_audio_or_silent_files(kodi, server):
    sign_in(kodi)
    kodi["addon"].settings["night_mode"] = True
    track = {"id": "t1", "type": "track", "title": "Song", "files": [{"id": "f9", "audio_codec": "flac"}]}
    server.routes[("GET", "/api/v1/items/t1")] = (200, {"data": track})
    run("action=play&id=t1&options=1")
    assert resolved(kodi)[0] and not server.calls("POST", "/api/v1/items/t1/playback-decision")
    assert not [s for s in kodi["gui"].shown if s[0] == "select"]
    kodi["plugin"].reset()
    night_server(server, "directPlay")
    silent = {"id": "f1", "stream_token": "ST", "video_codec": "h264", "audio_streams": []}
    server.routes[("GET", "/api/v1/items/m1")] = (200, {"data": dict(ITEM, files=[silent])})
    run("action=play&id=m1&options=1")
    assert resolved(kodi)[0] and "Night mode" not in [s[1] for s in kodi["gui"].shown if s[0] == "select"]


# ── External ratings ────────────────────────────────────────────────────────


def test_the_playing_movie_carries_the_named_ratings(kodi, server):
    sign_in(kodi)
    setup(server, "directPlay")
    scores = {"imdb_id": "tt1", "imdb_rating": 9.3, "imdb_votes": 2900000, "rotten_tomatoes": 91, "metacritic": 82}
    server.routes[("GET", "/api/v1/items/m1")] = (200, {"data": dict(ITEM, rating=8.7, external_ratings=scores)})
    run("action=play&id=m1")
    tag = resolved(kodi)[1].video
    assert tag.ratings == {
        "default": (8.7, 0),
        "imdb": (9.3, 2900000),
        "tomatometerallcritics": (9.1, 0),
        "metacritic": (8.2, 0),
    }
    assert tag.default_rating == "default"  # the title's own rating is still the one shown


def test_a_title_without_a_rating_shows_the_first_external_one(kodi, server):
    import xbmcgui

    from resources.lib.kodi import listitems

    for rating in (None, 0):
        info = {"ratings": [("imdb", 9.3, 10), ("metacritic", 8.2, 0)]}
        if rating is not None:
            info["rating"] = float(rating)
        tag = listitems.video_tag(xbmcgui.ListItem(), info, "movie")
        assert tag.default_rating == "imdb" and set(tag.ratings) == {"imdb", "metacritic"}
