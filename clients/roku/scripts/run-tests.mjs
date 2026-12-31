// Run the BrightScript unit tests in tests/ via the `brs` Node-side
// interpreter. brs has no built-in test harness, so we follow the
// idiomatic Roku-channel pattern: each test file prints lines like
//   PASS: <name>
//   FAIL: <name> — <details>
//   DONE: <suite>
// and we grep the output to decide pass/fail.
//
// Each test suite is run with its dependency .brs files loaded in
// the same brs invocation (no include directive in BrightScript;
// the runtime concats every file passed on the CLI into one VM).

import { spawnSync } from 'node:child_process';
import { dirname, join, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';

const __dirname = dirname(fileURLToPath(import.meta.url));
const root = resolve(__dirname, '..');
// Invoke brs through node + the package's cli.js entry rather than
// the .bin/brs.cmd shim. On Windows the shim wraps a `node` call but
// confuses spawnSync with shell=false (cmd files need shell=true,
// which then has its own quoting + path-with-spaces issues). Going
// straight to node + the cli.js path sidesteps both.
// @rokucommunity/brs: RokuCommunity's maintained fork of the brs interpreter
// (the original stopped at 0.45.0, whose decompress / uuid dependencies carry
// unfixed advisories).
const brsCli = join(root, 'node_modules', '@rokucommunity', 'brs', 'bin', 'cli.js');

// Suite definition: the source files the suite depends on (loaded
// into the brs VM alongside it), plus the test file itself. brs
// runs `Main()` from whichever file defines it — here the test
// file; sources contribute the functions under test. Every suite also
// loads source/util/I18n.brs (commonSources): the helpers take their text
// from the catalogs in locale/, which brs reads through pkg:/ (--root).
// preload: a file that gives brs parts of a Roku it doesn't have
// (tests/support), for suites that make requests.
const commonSources = ['source/util/I18n.brs'];
const suites = [
  {
    name: 'I18n',
    sources: ['source/util/WatchState.brs', 'source/util/DetailMeta.brs'],
    test: 'tests/I18n_test.brs',
  },
  {
    name: 'UrlEncodePath',
    sources: ['source/api/Endpoints.brs'],
    test: 'tests/UrlEncodePath_test.brs',
  },
  {
    name: 'AssetUrl',
    sources: ['source/api/Endpoints.brs'],
    test: 'tests/AssetUrl_test.brs',
  },
  {
    name: 'Json',
    sources: ['source/util/Json.brs'],
    test: 'tests/Json_test.brs',
  },
  {
    name: 'Strings',
    sources: ['source/util/Strings.brs'],
    test: 'tests/Strings_test.brs',
  },
  {
    name: 'PlaybackDecide',
    sources: ['source/playback/Decide.brs'],
    test: 'tests/PlaybackDecide_test.brs',
  },
  {
    name: 'PlaybackPlan',
    sources: ['source/util/Json.brs', 'source/api/ApiResult.brs', 'source/playback/PlaybackStop.brs', 'source/playback/Decide.brs'],
    test: 'tests/PlaybackPlan_test.brs',
  },
  {
    name: 'Versions',
    sources: ['source/playback/Decide.brs', 'source/playback/Versions.brs'],
    test: 'tests/Versions_test.brs',
  },
  {
    name: 'TranscodeRequest',
    sources: ['source/util/Json.brs', 'source/api/ApiResult.brs', 'source/playback/TranscodeRequest.brs'],
    test: 'tests/TranscodeRequest_test.brs',
  },
  {
    name: 'Subtitles',
    sources: ['source/playback/Subtitles.brs'],
    test: 'tests/Subtitles_test.brs',
  },
  {
    name: 'NightMode',
    sources: [
      'source/util/Json.brs',
      'source/api/ApiResult.brs',
      'source/playback/PlaybackStop.brs',
      'source/playback/Decide.brs',
      'source/playback/TranscodeRequest.brs',
      'source/playback/Subtitles.brs',
      'source/playback/NightMode.brs',
    ],
    test: 'tests/NightMode_test.brs',
  },
  {
    name: 'Music',
    sources: ['source/api/Endpoints.brs', 'source/playback/Siblings.brs', 'source/util/Music.brs'],
    test: 'tests/Music_test.brs',
  },
  {
    name: 'DeepLink',
    sources: ['source/util/DeepLink.brs'],
    test: 'tests/DeepLink_test.brs',
  },
  {
    name: 'Chapters',
    sources: ['source/playback/Chapters.brs'],
    test: 'tests/Chapters_test.brs',
  },
  {
    name: 'SettingsPrefs',
    sources: ['source/util/SettingsPrefs.brs'],
    test: 'tests/SettingsPrefs_test.brs',
  },
  {
    name: 'LibraryView',
    sources: ['source/util/LibraryView.brs'],
    test: 'tests/LibraryView_test.brs',
  },
  {
    name: 'Capabilities',
    sources: ['source/api/Client.brs'],
    test: 'tests/Capabilities_test.brs',
  },
  {
    name: 'PausedSync',
    sources: ['source/playback/PausedSync.brs'],
    test: 'tests/PausedSync_test.brs',
  },
  {
    name: 'Refresh',
    sources: ['source/util/Prefs.brs', 'source/util/Json.brs', 'source/api/Endpoints.brs', 'source/api/Client.brs'],
    test: 'tests/Refresh_test.brs',
    preload: 'tests/support/household.cjs',
  },
  {
    name: 'HomeBox',
    sources: [
      'source/util/Prefs.brs',
      'source/util/Json.brs',
      'source/util/DeepLink.brs',
      'source/util/HomeBox.brs',
      'source/api/ApiResult.brs',
      'source/api/Endpoints.brs',
      'source/api/Client.brs',
      'source/api/Home.brs',
    ],
    test: 'tests/HomeBox_test.brs',
    preload: 'tests/support/household.cjs',
  },
  {
    // The scene itself, from components/.
    name: 'MainScene',
    sources: ['source/util/Prefs.brs', 'source/util/Json.brs', 'source/util/DeepLink.brs', 'source/util/HomeBox.brs'],
    test: 'tests/MainScene_test.brs',
    preload: 'tests/support/household.cjs',
  },
  {
    name: 'Trickplay',
    sources: ['source/playback/Trickplay.brs'],
    test: 'tests/Trickplay_test.brs',
  },
  {
    name: 'Siblings',
    sources: ['source/playback/Siblings.brs'],
    test: 'tests/Siblings_test.brs',
  },
  {
    name: 'Endpoints',
    sources: ['source/api/Endpoints.brs'],
    test: 'tests/Endpoints_test.brs',
  },
  {
    name: 'ApiResult',
    sources: ['source/util/Json.brs', 'source/api/ApiResult.brs'],
    test: 'tests/ApiResult_test.brs',
  },
  {
    name: 'PlaybackStop',
    sources: ['source/util/Json.brs', 'source/api/ApiResult.brs', 'source/playback/PlaybackStop.brs'],
    test: 'tests/PlaybackStop_test.brs',
  },
  {
    name: 'WatchState',
    sources: ['source/util/WatchState.brs'],
    test: 'tests/WatchState_test.brs',
  },
  {
    name: 'HubRows',
    sources: ['source/util/HubRows.brs'],
    test: 'tests/HubRows_test.brs',
  },
  {
    name: 'Watchlist',
    sources: ['source/util/WatchState.brs', 'source/util/Watchlist.brs'],
    test: 'tests/Watchlist_test.brs',
  },
  {
    name: 'DetailMeta',
    sources: ['source/util/DetailMeta.brs'],
    test: 'tests/DetailMeta_test.brs',
  },
  {
    name: 'ReportProblem',
    sources: ['source/util/Json.brs', 'source/api/ApiResult.brs', 'source/util/ReportProblem.brs'],
    test: 'tests/ReportProblem_test.brs',
  },
];

let totalPass = 0;
let totalFail = 0;

for (const suite of suites) {
  const args = [brsCli, '--root', root, ...[...commonSources, ...suite.sources].map((s) => join(root, s)), join(root, suite.test)];
  if (suite.preload) args.unshift('-r', join(root, suite.preload));
  const r = spawnSync(process.execPath, args, { encoding: 'utf8' });
  const out = (r.stdout ?? '') + (r.stderr ?? '');

  const passes = (out.match(/^PASS: /gm) ?? []).length;
  const fails = (out.match(/^FAIL: /gm) ?? []).length;
  totalPass += passes;
  totalFail += fails;

  console.log(`\n── ${suite.name} ─────────────`);
  // Echo the brs output verbatim so failures are easy to inspect
  // without scrolling — small test files, low cost.
  process.stdout.write(out);

  if (r.status !== 0 && fails === 0) {
    // brs crashed (parse error, missing function, etc.) without
    // emitting our PASS/FAIL lines. Surface this as a failure.
    totalFail++;
    console.log(`FAIL: ${suite.name} — brs exited with status ${r.status}`);
  } else if (!/^DONE: /m.test(out)) {
    // An error inside a component can end Main() with status 0: the tests
    // after it never ran.
    totalFail++;
    console.log(`FAIL: ${suite.name} — ended before its last test`);
  }
}

console.log(`\n── Summary ──────────────`);
console.log(`pass: ${totalPass}, fail: ${totalFail}`);
process.exit(totalFail === 0 ? 0 : 1);
