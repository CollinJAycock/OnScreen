# Microsoft Store listing (English, United States)

Partner Center: OnScreen (Store ID 9N58M48F5XMW), device family Xbox.

## Description

OnScreen plays the media library on your own OnScreen Media Server, free open-source software you install on your own computer or NAS. The app includes no movies, shows, music or channels: connect it to your server to browse and play the videos, music, audiobooks and photos you have added there.

To use this app you need your own OnScreen Media Server set up and running, with media you have added to it. OnScreen does not provide, sell, host or link to any movies, shows, music or TV channels. It has no web browser, no add-ons and no way to open stream links or playlists; it works only with your OnScreen server. Please add only media you own or have the right to use.

On Xbox Series X|S, OnScreen plays your own 4K video in HDR10 and Dolby Vision on TVs that support them, and switches your TV into the right mode for each film.

Getting started:
1. Install OnScreen Media Server on a computer or NAS on your network (see github.com/CollinJAycock/OnScreen).
2. Add your own media to it.
3. Open this app, enter your server's address, and sign in.

No ads, no analytics and no tracking. The app talks only to the server you choose, and loads the images it points to (such as film posters). Privacy policy: https://onscreen.wolverscreen.com/privacy

## What's new in this version

The first submission (0.1.12.0, 2026-11-04) left this blank. For the next
one, Xbox 0.1.13.0 plus, if it goes in, the Windows desktop package 3.2.0.0
(see [Windows desktop package](#windows-desktop-package)):

```
• On Xbox, the app now stays on your OnScreen server: it won't follow a link or redirect to any other site, and the console's video player plays only from your server.
• The Xbox app's new features arrive with your OnScreen server's updates. The latest server adds subtitles that come on when the audio isn't in your language.
```

With the desktop package, add:

```
• OnScreen for Windows PCs: the desktop app, with the same library, player and settings as on the web.
```

## Windows desktop package

`OnScreen-MicrosoftStore-Windows-3.2.0.0.msix` (built by
`clients/build-packages.ps1 -Target microsoft-desktop` from the v3.2.0 desktop
code). It goes in the same product as the Xbox app (PR #296), as a second
package for the Windows.Desktop device family. Partner Center asks for a
`runFullTrust` justification and PC screenshots.

## Product features

- Home screen with Continue Watching, Next Up and recently added items from your libraries
- Movies, TV shows, music, audiobooks and photos, with posters, descriptions and search
- 4K HDR10 and Dolby Vision on TVs that support them, with the TV switched to the right mode
- Plays HEVC, MKV and Dolby Digital Plus files from your server as they are
- Resume where you left off, with watch progress shared with your other OnScreen apps
- Audio track, subtitle and chapter choices, and Skip Intro / Skip Credits where your server has marked them
- Music and audiobooks with a now-playing screen and playback speed, and photo slideshows
- Designed for the Xbox controller
- Sign in with your username and password, or from your phone or computer with a PIN
- No ads, no analytics, no tracking

## Short description

Watch and listen to your own media library on Xbox. OnScreen connects to your OnScreen Media Server, the free open-source server you run on your own computer or NAS, and plays your movies, shows, music, audiobooks and photos, in 4K HDR10 and Dolby Vision.

## Keywords (7)

- media player
- home media server
- self-hosted
- 4K HDR
- Dolby Vision
- movies and TV
- music and audiobooks

## Copyright and trademark info

Copyright © 2026 OnScreen. OnScreen is open-source software.

## Developed by

OnScreen

## Images

| Partner Center field | File |
|---|---|
| Screenshots (Xbox) | `../01-home.png` … `../07-show.png` (3840×2160) |
| 9:16 Poster art (required on Xbox) | `images/poster-art-1440x2160.png` |
| 1:1 Box art | `images/box-art-2160x2160.png` |
| 1:1 App tile icon | `images/tile-icon-300x300.png`, `-150x150`, `-71x71` |
| 16:9 Super hero art (no title) | `images/super-hero-art-3840x2160.png` |
| Xbox: Branded key art (title in top 3/4) | `images/branded-key-art-584x800.png` |
| Xbox: Titled hero art | `images/titled-hero-art-1920x1080.png` |
| Xbox: Featured promotional square (no title) | `images/promo-square-1080x1080.png` |

## Submission notes

- **Restricted capability `hevcPlayback`:** "OnScreen plays the user's own 4K video (HEVC, HDR10 and Dolby Vision) from their own media server. The capability enables 4K HEVC decoding and HDR10 / Dolby Vision display modes."
- **Notes for certification:** "OnScreen needs an OnScreen Media Server. A test server with open-licence demo media (Blender open movies, Creative Commons music) is at https://onscreen-beta.wolverscreen.com. Sign in with the `reviewer` account: enter the server address on first launch, then the username and password. The app shows only the media on that server and has no store, purchases or ads."
