# Release notes — phone client 0.7.0 (versionCode 1015)

For Google Play on the shared `tv.onscreen.android` listing (phone builds use
versionCodes 1000+), and the Meta Horizon Store (`tv.onscreen.quest`, the same
code at the same versionCode). Follows 0.5.0 (1013), which is in production
on Play.

0.7.0 carries 0.6.0 (1014): tablets and Chromebooks, PR #297. 1014 was built
on 2026-11-23 and held until the first production review cleared. If 1014 is
already on Play, drop the tablet line from the text below.

**Needed for OnScreen 3.2 servers:** from v3.2.0, turning on two-factor
sign-in requires the account's current password (`POST /auth/totp/setup`
answers 400 `PASSWORD_REQUIRED` without one). 0.5.0 sends no password, so on
a 3.2 server its Settings › Security › Enable 2FA fails. 0.7.0 asks for the
password first. An older server ignores the extra field.

---

## What's New (Play console)

Wrap it in the listing's language tag in the release-notes box
(`<en-US>` … `</en-US>`).

Phone only (451 characters, limit 500):

```
• Tablets and Chromebooks: a navigation rail, Settings and libraries side by side with what you pick, and title pages that use the whole screen. Keyboard shortcuts and right-click too.
• Collections your admin puts on the home screen show on Home.
• Subtitles come on when the audio isn't in your language, and conversions start in your preferred audio language.
• Turning on two-factor sign-in asks for your password, as OnScreen 3.2 servers require.
```

TV 1.7.0 (30) and phone 0.7.0 (1015) in one release (484 characters):

```
• Subtitles come on when the audio isn't in your language (on TV, a new "Show subtitles" setting), and conversions start in your preferred audio language.
• Tablets and Chromebooks: a navigation rail, side-by-side layouts, keyboard shortcuts and right-click.
• Phone: collections your admin puts on Home show there; turning on two-factor sign-in asks for your password.
• TV: "Change server" no longer closes the app.
• After too many wrong two-factor codes in a day, the apps say so.
```

## Meta Horizon Store (Quest)

The Quest app isn't released yet: build 1011 (0.4.3) has been in Meta's
review since 2026-12-01. 1015 is for after that review, either as the first
update or, if Meta asks for a new build, in place of 1011. The tablet layouts
haven't been tried on a headset, so the Quest text leaves them out (380
characters):

```
• Collections your server's admin puts on the home screen now show on Home.
• Subtitles come on when the audio isn't in your language, and conversions start in your preferred audio language.
• Turning on two-factor sign-in asks for your password, as OnScreen 3.2 servers require.
• After too many wrong two-factor codes in a day, the app says so and points you to a recovery code.
```

---

## Device test

Not run on a device yet. The Galaxy S24 FE needs its wireless debugging
switched on, with Tailscale off, and the Quest wasn't connected. The changes
since 0.6.0 have unit tests only: `WatchStateParsingTest` for the promoted
rows (#310, never run against a server with a promoted collection) and
`AuthRepositoryTotpSetupTest` for 2FA setup.

## Artifacts

Built 2026-12-22 by `clients/build-packages.ps1` from commit 4e6971dc (clean
tree), upload key SHA-256 `579bd037…fa3cac75`, target 36, into
`clients/packages`:

- Google Play: `OnScreen-GooglePlay-Phone-0.7.0-1015.aab`, sha256
  `342a08c6…89df45c3`.
- Meta Horizon Store (`tv.onscreen.quest` 1015, min 29):
  `OnScreen-MetaHorizonStore-Quest-0.7.0-1015.apk`, sha256
  `00330ae2…4adfed63`.

---

## Internal changelog (since 0.6.0 / 1014)

- Promoted collections on Home, #310 (a6c7aa66): a poster row per
  `collection_rows` entry, keyed `collection:<id>`, after Plan to Watch.
- English audio and subtitles by default (c3754c70): forced-only selects
  the forced track itself (`SubtitleTracks.forcedPreferred`) or leaves text
  off.
- Subtitles when the audio isn't in your language (97d4d60c): the app picks
  the track in every mode and picks again on an audio switch. A remux /
  transcode starts on the preferred language's audio track. The phone has
  no language settings and follows the ones made on the web or a TV.
- 2FA enrolment takes the current password (a0ee8798): Settings › Security
  asks for it before `POST /auth/totp/setup` (`AuthRepositoryTotpSetupTest`).
- The daily 2FA cap (baf4337f): the code step maps 401 `TOTP_LOCKED` to a
  recovery-code hint.
- compileSdk 37.1 for Compose 1.13 (1d3ac204); the Gradle minor/patch
  groups of 2026-11-25, 12-02, 12-09 and 12-16; kotlin-metadata-jvm 2.5.0
  on the KSP path (dae9dcf3).

For 0.6.0's own changes see
[release-notes-phone-0.6.0.md](release-notes-phone-0.6.0.md).
