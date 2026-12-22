# Release notes — TV client 1.7.0 (versionCode 30)

For Google Play (Android TV / Google TV, `googletv` flavor) and the Amazon
Appstore (Fire TV, `firetv` flavor). Follows 1.6.0 (29), which is in
production on Play and was submitted to Amazon on 2026-11-23.

This release brings the v3.1 subtitle and audio-language rules to the TV
app, fixes a crash in Change server, and names the v3.2 server's daily
two-factor limit. It needs no particular server version. Against a server
older than v3.1.0, Settings offers no "With foreign audio" choice, and the
other two choices behave as before.

The Fire TV build still leaves out online subtitle search and Live TV /
Recordings (`ONLINE_SUBTITLE_SEARCH` / `LIVE_TV` = false, pinned by
`FlavorFeaturesTest`), so nothing that Amazon's Deceptive and Malicious
Behavior finding was about comes back.

---

## What's New — Amazon Appstore (Fire TV) and Google Play (Android TV)

426 characters (the limit is 500 on both stores). On Play, wrap it in the
listing's language tag (`<en-US>` … `</en-US>`). Play has one release-notes
box for the TV and phone bundles together; see
[release-notes-phone-0.7.0.md](release-notes-phone-0.7.0.md) for a combined
text.

```
• Subtitles when the audio isn't in your language: a new "Show subtitles" setting turns on full subtitles for foreign-language audio and keeps to forced subtitles otherwise.
• When your server converts a video, it now starts in your preferred audio language.
• Fixed: "Change server" on the sign-in screen closed the app.
• After too many wrong two-factor codes in a day, the app now says so and points you to a recovery code.
```

---

## Device test

2026-12-22, Fire TV Stick 4K Max (10.0.0.84), QA server on v3.2.0, account
akadmin. The firetv store APK was re-signed with the debug key, so it updated
the 1.6.0 (28) sideload in place and kept the sign-in. Passed:

- cold start to a signed-in Home, Continue Watching and library rows;
- the Browse row is Favorites, Watchlist, History, Settings, with no Live TV
  or Recordings;
- Settings shows **Show subtitles**, set to "When the audio isn't in my
  subtitle language";
- Mushoku Tensei S3 E9 (Japanese audio) resumed with the full English
  subtitle track on by itself, and Back returned to the title page;
- nothing in the crash buffer.

Not tried: the googletv build on a Google TV, Change server, the 2FA lockout
message, and a remux whose preferred audio language isn't the first track.

## Artifacts

Built 2026-12-22 by `clients/build-packages.ps1` from commit 4e6971dc (clean
tree), upload key SHA-256 `579bd037…fa3cac75`, target 36, min 24, into
`clients/packages`:

- Google Play: `OnScreen-GooglePlay-AndroidTV-1.7.0-30.aab`, sha256
  `76ab4197…9659617f`.
- Amazon: `OnScreen-AmazonAppstore-FireTV-1.7.0-30.apk`, sha256
  `a08e95ec…595a98d4` (`aapt2 dump badging`: leanback-launchable,
  screen.landscape not required).

---

## Internal changelog (since 1.6.0 / 29)

- English audio and subtitles by default (c3754c70): "Forced subtitles
  only" now selects the forced track itself (`forcedSubtitleChoice`) or
  leaves text off. It used to hand the language to Media3, whose
  `DefaultTrackSelector` ranks a full track above a forced one.
- Subtitles when the audio isn't in your language (97d4d60c): one pick for
  every subtitle mode, made by the app and applied as a manual selection.
  The pick runs again on an audio switch unless the viewer chose a
  subtitle. A remux / transcode starts on the preferred language's audio
  track (`audio_stream_index`), and fallbacks keep it. Settings gain a
  "Show subtitles" row, saved with the quality profile (en, es, zh-Hans).
- Change server no longer crashes (679c39b8): the prefill moved from
  `onCreateActions` to `onViewCreated`.
- The daily 2FA cap (1298226b): `totpVerifyErrorRes` maps 401
  `TOTP_LOCKED` to `totp_error_locked`.
- Dependencies: the Gradle minor/patch groups of 2026-11-25, 12-02, 12-09
  and 12-16; kotlin-metadata-jvm 2.5.0 on the KSP path for Hilt 2.61
  (dae9dcf3).
- Test only: the notifications stream test waits for sign-out to close the
  stream (6f7f6cb5).
