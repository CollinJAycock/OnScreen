# LG Content Store: `com.onscreen.tv` (webOS 1.0.0)

## Where this stands

- **2026-12-21:** resubmitted as `com.onscreen.tv` 1.0.0, titled **OnScreen**
  (QA round 3, Seller Lounge status "QA Request"). Next: LG's QA email.
- **2026-12-22:** 1.0.1 built (`OnScreen-LGContentStore-webOS-1.0.1-*.ipk`).
  It adds a message when the server's daily two-factor limit refuses a
  code, and fixes PIN sign-in looping on new PINs after a PIN once expired.
  Build the ipks from a commit that has that fix (PR #393 or later). Hold it until LG finishes with 1.0.0. If 1.0.0 passes,
  1.0.1 goes up as the first update. If LG rejects 1.0.0, fix on top of
  1.0.1, and replace **both** ipks and the Test Info test-IPK zip (round 2
  failed on a stale test IPK).

## History

- **2026-10-19:** 0.2.1 was rejected at the App QA pretest (QA2026100824196,
  "Insufficient UX scenario": no screens in the scenario). The same day
  0.2.2 was resubmitted with the illustrated scenario (commit 437f1b5f).
- **2026-11-05:** `com.onscreen.tv` looked deleted, so a new entry was made
  as `tv.onscreen.webos` 1.0.0. That was a second Seller Lounge account: the
  `com.onscreen.tv` entry was still alive in the first one.
- **2026-11-15:** `tv.onscreen.webos` was rejected at the pretest
  (QA2026111026662, P2, "Already released with the same app title"), most
  likely because of the unreleased `com.onscreen.tv` "OnScreen" entry. Its
  title became "OnScreen Media Player"; it was never resubmitted.
- **2026-12-14:** LG (1:1 inquiry) said `com.onscreen.tv` was in Function
  Testing, past the pretest.
- **2026-12-21:** `com.onscreen.tv` was rejected at Function Testing
  (tested 2026-12-17, consecutive fail 1):
  - TVAPPQA-69366 (P1), black screen at launch, on **webOS 3.0 to 5.0** only.
    The file's Service Platform was "2014 and all later platforms"; the app
    needs webOS 6.0's engine (Chromium 79).
  - TVAPPQA-69367 (P2), no Watchlist menu and no Add to Watchlist button, on
    webOS 6.0 to 26. Test Info's test IPK was still
    `com.onscreen.tv_0.2.2_all.zip`, an old 0.2.2 build without the
    Watchlist.
  - Fixed and resubmitted the same day: `appinfo.json` back to
    `com.onscreen.tv` / "OnScreen", both packages with Service Platform
    "2021 and later", new test-IPK zips, the scenario re-rendered (supported
    TVs, step 11a on Tears of Steel), the Russian title and description
    filled in, and both defects resolved with a note and a proof sheet.

LG's rule: after 5 Function Testing rejections in a row, or the same issue in
3 rounds in a row, the app can't enter QA for 3 months. Check every item
below before each submission.

## Before submitting

1. **Build** both packages: `clients/build-packages.ps1 lg-webos`, or in
   `clients/webos` run `npm run package` and `npm run package:720` (after the
   tests and `npm run check`). Both are `com.onscreen.tv_<ver>_all.ipk`
   (1920×1080 in `clients/webos`, 1280×720 in `clients/webos/dist-720`).
   Later updates must keep the ID `com.onscreen.tv` and raise the version.
2. **On the TV.** Install on the C1 (`ares-install -d tv
   com.onscreen.tv_<ver>_all.ipk`; on Node 26 set
   `NODE_OPTIONS=--require <node-util-shim.cjs>`, see the webOS notes). Run
   the scenario's steps signed in to the review server as `reviewer`,
   including 11a (Watchlist) on both packages.
3. **Review account state.** Sintel stays in `reviewer`'s Plan to Watch;
   Tears of Steel must not be on the watchlist (step 11a adds it).
4. **Render the scenario PDF** from the repo root (`--chrome` prints with
   the installed Chrome, so Playwright's browser isn't needed):
   `REVIEWER_PASSWORD='…' node docs/store-assets/lg-content-store/render-pdf.mjs --chrome ux-scenario.pdf`.
   Check the password line. Never commit the PDF.
5. **Cloudflare.** `onscreen-beta.wolverscreen.com` must serve the API to
   LG's testers in Korea without a challenge (LG's QA IP ranges are in the
   defect help: 182.224.177.1–255, 121.66.144.138, 121.66.144.140–142,
   27.122.242.78).

## In Seller Lounge (Applications › Edit)

- **File Upload:** both packages as Type **Web**, Chipset **All** (LG's rule
  for web apps), Service Platform **2021 and later**, Resolution 1920,1080
  and 1280,720 : (FHD device). Never "2014 and all later platforms".
- **Display Info:** title **OnScreen**; descriptions `description-en.txt`
  and, for the Russian service language, `description-ru.txt` (both need
  50 to 4,000 bytes, no emoji).
- **Test Info:**
  - UX scenario: the rendered PDF.
  - Test IPK: replace the zip every time, with the same packages zipped
    (`com.onscreen.tv_<ver>_all.zip`, and `…_1280x720.zip`). The testers
    install from it.
  - Test account: `reviewer` and its password.
  - Note for Tester: what changed and how each defect was fixed.
- **Defect Info:** open each issue, Resolve it with a comment; proof images
  help (one attachment per issue).
- **Privacy policy URL:** https://onscreen.wolverscreen.com/privacy (it names
  `com.onscreen.tv`). QA must be up while LG reviews.
- `requiredACG` is `["systemconfig.query"]` (needed from March 2027).
