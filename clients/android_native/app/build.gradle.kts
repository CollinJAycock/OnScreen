import java.util.Properties
import org.jetbrains.kotlin.gradle.dsl.JvmTarget

plugins {
    // Kotlin comes from AGP 9's built-in Kotlin support — no separate
    // org.jetbrains.kotlin.android plugin (its version is pinned in the
    // root build.gradle.kts).
    id("com.android.application")
    id("org.jetbrains.kotlin.plugin.compose")
    id("com.google.devtools.ksp")
    id("com.google.dagger.hilt.android")
}

// Upload-key signing — driven by keystore.properties at the gradle root
// (which IS clients/android_native/ since this module has its own gradlew).
// File is gitignored; CI sets the values via env vars instead. Both paths
// produce a deterministic AAB suitable for Play App Signing (Google holds
// the distribution key; this just authenticates the upload).
val keystorePropsFile = rootProject.file("keystore.properties")
val keystoreProps = Properties().apply {
    if (keystorePropsFile.exists()) {
        keystorePropsFile.inputStream().use { load(it) }
    }
}

android {
    namespace = "tv.onscreen.mobile"
    // compileSdk is one ahead of targetSdk: androidx.core 1.19+,
    // navigation-compose 2.10+, lifecycle 2.11+ and hilt-navigation-compose
    // 1.4+ refuse to build against anything below API 37 (checkAarMetadata).
    // Compiling against 37 only exposes newer API stubs; runtime behaviour
    // is still governed by targetSdk below. Compose 1.13 (BOM 2026.11.01)
    // needs the 37.1 minor release.
    compileSdk {
        version = release(37) {
            minorApiLevel = 1
        }
    }

    defaultConfig {
        // applicationId is what Play / the OS sees as the package name.
        // The internal Kotlin namespace stays `tv.onscreen.mobile` (R
        // class + BuildConfig location) — Play doesn't care, and renaming
        // every source file's package would churn the entire client for
        // no functional benefit.
        applicationId = "tv.onscreen.android"
        // Phone client targets Android 7+ — narrows the install base
        // vs the TV client (API 21) but in exchange the Compose +
        // Material3 baseline doesn't need backward compat shims for
        // window-insets, predictive-back, and dynamic colors.
        minSdk = 24
        // Android 16 (API 36) — Play Console requires targetSdk 36 for new
        // submissions from 2026-08-30. This is a hard upload gate, not a
        // warning: the TV client learned that the expensive way when a
        // 35-targeted upload was rejected and burned versionCode 13 (codes are
        // consumed at upload, not at release). The phone client was still on
        // 35, so the next upload would have been refused the same way.
        targetSdk = 36
        // Native (phone/tablet) pipeline uses a separate 1000+ versionCode
        // band so it never collides with the TV client (clients/android),
        // which shares the tv.onscreen.android Play listing but ships from a
        // different pipeline using low/sequential codes.
        // 1004: 1003 was consumed by an upload that predates the client
        // security fixes and the API-36 retarget, so it cannot be reused —
        // codes burn on upload, not on release. 1002 went the same way on the
        // Jun 10 upload, which never reached an active track either.
        // 1005: Play flagged the API-35 bundles (1001-1003) against the
        // targetSdk 36 requirement; this is the first API-36 phone build to
        // ship, with the Android 16 edge-to-edge / landscape fixes. 1004 may
        // or may not have been uploaded, so skip it rather than risk a
        // rejection — skipping a code is free, reusing a spent one is not.
        //
        // 1006 / 0.2.0: the v2.5 watch-state catch-up, report a problem,
        // admin-stop handling, ReplayGain + gapless album queues, and removal
        // of the Search › Discover request tab. 1005 was built for the API-36
        // re-upload and may or may not have been uploaded.
        //
        // 1007 / 0.3.0: the Media3 1.3.1 → 1.11.1 upgrade, the detail page
        // refreshing in place on return with per-disc album headings, the
        // player reopening at once over background audio, the audio player's
        // cover and controls over playing audio, media keys during a video,
        // and the watch-limit check on that fast reopen. 1006 exists as more
        // than one build, so 1007 is the next clean code.
        //
        // 1008 / 0.4.0: v2.6 parity (stream limit, converted downloads,
        // optimized versions and stacked parts, multi-episode ranges, playback
        // quality, comic position sync, instant mix), the server's play
        // decision treated as final with OCR / burned-in image subtitles,
        // Chromecast over HLS to the Default Media Receiver, the Watchlist
        // screen, and bounded non-blocking background heartbeats. 1007 is on
        // the Play testing track.
        //
        // 1009 / 0.4.1: the Meta Horizon Store's scan of 1008 flagged the
        // custom TLS trust manager (removed; OkHttp's default does the same
        // checks); also search within a library and the A-Z rail. 1008 was
        // uploaded to the Horizon Store.
        //
        // 1010 / 0.4.2: the quest build without POST_NOTIFICATIONS (Meta's
        // review asked for it to go), plus Android Auto on the phone. A 1009
        // was already uploaded to the Horizon Store, so it can't be reused.
        //
        // 1011 / 0.4.3: video profile/level claims from the hardware
        // decoders, artist pages without albums, Dolby Vision profile 5
        // follows the server's verdict; Compose BOM 2026.09 (Compose 1.12),
        // Cast 23, AGP 9.5, OkHttp 5.5 / Retrofit 3.
        //
        // 1012 / 0.5.0: Spanish and Simplified Chinese; the 2026-11-15
        // client review's fixes (downloads no longer stop every two minutes,
        // an involuntary sign-out locks downloads, car hosts by key, sign-out
        // ends a cast, pairing); a watch limit or admin stop shown at once.
        //
        // 1013 / 0.5.0: the same release after Play's recommendations on
        // the first production release: edge to edge without the Window
        // calls Android 15 deprecated, and resource shrinking. 1012 was
        // uploaded to Play, so the release goes out as 1013; the name stays
        // 0.5.0, since no 1012 reached users.
        //
        // 1014 / 0.6.0: tablets and Chromebooks (PR #297): keyboard and mouse
        // (player / viewer / reader shortcuts, Esc as Back, right-click),
        // a navigation rail, list-detail for Settings and libraries, a
        // two-pane title page and readable widths on wide windows. Phones
        // keep their layout. The quest flavor moves to 1014 with it.
        //
        // 1015 / 0.7.0: promoted collections on Home, English audio and
        // subtitles by default, subtitles when the audio is not in your
        // language, a remux / transcode starts on the preferred audio
        // language; 2FA setup asks for the current password and the daily
        // 2FA cap is named; compileSdk 37.1. Carries 0.6.0 (1014) too.
        versionCode = 1015
        versionName = "0.7.0"
    }

    signingConfigs {
        create("release") {
            // Skip wiring when the props file is absent so debug builds
            // and CI checkouts that haven't been provisioned with a key
            // still pass `./gradlew assembleDebug`.
            if (keystoreProps.isNotEmpty()) {
                storeFile = rootProject.file(
                    keystoreProps.getProperty("storeFile") ?: "keystore/upload.jks",
                )
                storePassword = keystoreProps.getProperty("storePassword")
                keyAlias = keystoreProps.getProperty("keyAlias") ?: "upload"
                keyPassword = keystoreProps.getProperty("keyPassword")
            }
        }
    }

    // Two builds of the same app. mobile: phones and tablets through Google
    // Play (tv.onscreen.android), with Chromecast. quest: Meta Quest 3 / 3S
    // (and Quest 2 / Pro) as a 2D panel app through the Meta Horizon Store.
    // Horizon OS has no Google Mobile Services, so the quest build never
    // starts the Cast SDK (CAST_ENABLED false: no Cast button or setting,
    // and src/quest/AndroidManifest.xml removes Cast's options provider).
    // Meta wants minSdk 29-34 for Quest apps.
    flavorDimensions += "platform"
    productFlavors {
        create("mobile") {
            dimension = "platform"
            buildConfigField("boolean", "CAST_ENABLED", "true")
            buildConfigField("boolean", "IS_QUEST", "false")
        }
        create("quest") {
            dimension = "platform"
            applicationId = "tv.onscreen.quest"
            minSdk = 29
            // Meta requires 64-bit binaries (VRC.Quest.Packaging.6), and
            // every Quest is arm64; x86_64 keeps the build running on an
            // emulator (the store screenshots).
            ndk { abiFilters += listOf("arm64-v8a", "x86_64") }
            buildConfigField("boolean", "CAST_ENABLED", "false")
            buildConfigField("boolean", "IS_QUEST", "true")
        }
    }

    buildTypes {
        release {
            isMinifyEnabled = true
            // Drops resources nothing references once R8 has run (Play's R8
            // recommendation, 2026-11-23). Nothing looks resources up by
            // name (no getIdentifier / android.resource:// URIs), so the
            // shrinker's reachability from code and the manifest is complete.
            isShrinkResources = true
            proguardFiles(
                getDefaultProguardFile("proguard-android-optimize.txt"),
                "proguard-rules.pro"
            )
            // Only attach the signing config when the props file is
            // present — otherwise the AGP fails the configure step with
            // "Keystore file not set for signing config release" even
            // when only debug is being built.
            if (keystoreProps.isNotEmpty()) {
                signingConfig = signingConfigs.getByName("release")
            }
        }
    }

    // The interface language can be chosen in the app (Settings › Language),
    // so every install needs every language's resources: with Play's
    // per-language splits a phone set to English would get only English and
    // could not switch to Spanish or Chinese.
    bundle {
        language {
            enableSplit = false
        }
    }

    buildFeatures {
        compose = true
        // Generates tv.onscreen.mobile.BuildConfig (BuildConfig.DEBUG,
        // BuildConfig.VERSION_NAME, …) so release-build gating (e.g.
        // WebView remote-debugging in the EPUB reader, future logging
        // verbosity) can live in code rather than gradle conditionals.
        buildConfig = true
    }

    testOptions {
        // JVM unit tests run against the stubbed android.jar where every
        // android.* method throws "not mocked" by default. Returning
        // defaults (0/null/false) instead lets ViewModel tests exercise
        // code that calls android.util.Log (e.g. PlayerViewModel.prepare()'s
        // playback-decision log line) without each test mockkStatic'ing Log.
        unitTests {
            isReturnDefaultValues = true
        }
    }

    compileOptions {
        sourceCompatibility = JavaVersion.VERSION_17
        targetCompatibility = JavaVersion.VERSION_17
    }

    lint {
        // UnsafeOptInUsageError on media3 stays noisy even with
        // -opt-in above because the lint detector reads the Java
        // annotations, not Kotlin's. The compile-time opt-in is
        // genuine; ignore the lint signal so a real future error
        // doesn't get buried under 22 spurious media3 ones.
        disable += "UnsafeOptInUsageError"
    }
}

// Kotlin compiles through AGP 9's built-in Kotlin support, configured with
// the compilerOptions DSL (the old android.kotlinOptions block is gone).
kotlin {
    compilerOptions {
        jvmTarget = JvmTarget.JVM_17
        // Module-wide opt-in for media3's UnstableApi — every player
        // surface we touch (ExoPlayer config, MediaSource, AudioSink)
        // is annotated with it, and per-callsite @OptIn doesn't
        // satisfy the lint UnsafeOptInUsageError check.
        optIn.add("androidx.media3.common.util.UnstableApi")
    }
}

// JUnit forks its own JVM per test task; the default heap (256m on
// Windows) trips OOM once the suite grows past ~150 classes with
// MockK + coroutines instrumentation loaded. 2g matches the daemon
// JVM ceiling and gives plenty of headroom for the suite.
tasks.withType<Test>().configureEach {
    maxHeapSize = "2g"
}

dependencies {
    // Compose BOM keeps the runtime/UI/material/foundation versions
    // aligned without manual pinning. Material 3 = Material You.
    val composeBom = platform("androidx.compose:compose-bom:2026.12.00")
    implementation(composeBom)
    implementation("androidx.compose.ui:ui")
    implementation("androidx.compose.ui:ui-tooling-preview")
    implementation("androidx.compose.material3:material3")
    implementation("androidx.compose.material:material-icons-extended")
    implementation("androidx.activity:activity-compose:1.9.2")
    implementation("androidx.navigation:navigation-compose:2.10.2")
    implementation("androidx.lifecycle:lifecycle-viewmodel-compose:2.8.4")
    implementation("androidx.hilt:hilt-navigation-compose:1.4.0")
    debugImplementation("androidx.compose.ui:ui-tooling")

    // WorkManager + hilt-work: long-running background downloads
    // survive process death, and Hilt injects the worker so it can
    // share the same OkHttp + repo singletons the rest of the app
    // uses (no second auth interceptor stack).
    implementation("androidx.work:work-runtime-ktx:2.12.0")
    implementation("androidx.hilt:hilt-work:1.4.0")
    ksp("androidx.hilt:hilt-compiler:1.4.0")

    // Media3 / ExoPlayer — same versions as the TV client so the
    // transcode + HLS path stays identical. Every media3 artifact moves
    // together: mixing versions fails at runtime, not at compile time.
    val media3 = "1.11.1"
    implementation("androidx.media3:media3-exoplayer:$media3")
    implementation("androidx.media3:media3-exoplayer-hls:$media3")
    implementation("androidx.media3:media3-ui:$media3")
    // media3-session powers the background-audio MediaSessionService:
    // it owns the audio player, publishes a MediaSession (lockscreen /
    // Bluetooth / Android Auto controls + the OS now-playing widget),
    // and lets the UI drive playback through a MediaController. Media3
    // manages the foreground-service promotion itself — the service goes
    // foreground while the UI is foreground (playback starts on a tap),
    // avoiding the start-FGS-on-teardown crash the old handoff hit.
    implementation("androidx.media3:media3-session:$media3")
    // The box at home over the Wi-Fi while everything else goes over mobile
    // data (HomeDataSource): the player's own HTTP stack can't be told which
    // network to take.
    implementation("androidx.media3:media3-datasource-okhttp:$media3")

    // Google Cast SDK — `MediaRouteButton` for the Cast picker, plus
    // `CastContext` / `CastSession` for sending LOAD requests to the
    // Default Media Receiver. We don't ship a custom receiver app
    // (that needs a Google Cast Developer Console registration); the
    // Default Receiver handles the MP4 / HLS direct-play set we serve
    // from /media/stream/{id}.
    //
    // androidx.mediarouter brings the route-discovery UI; cast-framework
    // is the sender glue. Both pin to versions known stable on Android
    // 7+ (our minSdk).
    implementation("androidx.mediarouter:mediarouter:1.9.1")
    implementation("com.google.android.gms:play-services-cast-framework:23.0.0")
    // mediarouter's theme helper reads `?attr/colorBackground` (the
    // AppCompat-namespaced attribute, not `?android:attr/colorBackground`)
    // at MediaRouteButton construction and throws
    // IllegalArgumentException when it's translucent. The attribute is
    // defined by appcompat; without it on the classpath the lookup
    // falls through to the framework value (#0 under our Compose-only
    // host theme). The AppCompat dep also lets us wrap with a
    // Theme.AppCompat.* theme where the attribute is set to an opaque
    // value, fixing the crash without changing the app shell.
    implementation("androidx.appcompat:appcompat:1.8.0")

    // Chrome Custom Tabs — used by the SSO bridge to open the
    // server's web /pair page in an in-app browser tab. The user
    // signs in via OIDC / SAML / LDAP / local through the full web
    // login UI, the tab auto-claims the pair PIN, and the app polls
    // the existing pair-poll endpoint to receive the token pair.
    // No deep-link callback or token-in-URL leakage — the server
    // handshake stays in HTTPS land.
    implementation("androidx.browser:browser:1.10.0")

    // androidx.webkit — pulls in WebViewAssetLoader so the EPUB
    // reader can serve a bundled epub.js + the pre-fetched .epub
    // bytes through one same-origin "https://appassets.androidplatform.net"
    // namespace. Avoids file:// (which Chromium sandboxes hard) and
    // skips the manual shouldInterceptRequest plumbing.
    implementation("androidx.webkit:webkit:1.12.1")

    // Networking
    implementation("com.squareup.retrofit2:retrofit:3.0.0")
    implementation("com.squareup.retrofit2:converter-moshi:3.0.0")
    implementation("com.squareup.moshi:moshi:1.15.2")
    ksp("com.squareup.moshi:moshi-kotlin-codegen:1.15.2")
    implementation("com.squareup.okhttp3:okhttp:5.5.1")
    implementation("com.squareup.okhttp3:logging-interceptor:5.5.1")
    implementation("com.squareup.okhttp3:okhttp-sse:5.5.1")

    // Image loading — Coil's compose integration.
    implementation("io.coil-kt:coil-compose:2.7.0")

    // OSMDroid — OpenStreetMap tile renderer for the photo-map view.
    // No API key, no Google Play Services dependency, no billing
    // setup — just pulls public OSM raster tiles. Embedded in a
    // Compose tree via AndroidView; the lifecycle integration lives
    // in OsmMap.kt. Picked over MapLibre + Google Maps because it
    // avoids an account/key handshake the user shouldn't have to
    // configure for a basic geotagged-photo map.
    implementation("org.osmdroid:osmdroid-android:6.1.20")

    // Dependency injection
    implementation("com.google.dagger:hilt-android:2.61")
    ksp("com.google.dagger:hilt-android-compiler:2.61")
    // Hilt 2.61 reads Kotlin metadata up to 2.4; Kotlin 2.5 class files need
    // the newer reader on the processor path. Drop once Dagger supports 2.5.
    ksp("org.jetbrains.kotlin:kotlin-metadata-jvm:2.5.0")

    // AndroidX
    implementation("androidx.core:core-ktx:1.20.0")
    implementation("androidx.lifecycle:lifecycle-viewmodel-ktx:2.8.4")
    implementation("androidx.lifecycle:lifecycle-runtime-ktx:2.8.4")
    // Supplies collectAsStateWithLifecycle so Compose screens stop collecting
    // ViewModel state while STOPPED (off-screen).
    implementation("androidx.lifecycle:lifecycle-runtime-compose:2.8.4")
    implementation("androidx.datastore:datastore-preferences:1.3.0")

    // Coroutines
    implementation("org.jetbrains.kotlinx:kotlinx-coroutines-android:1.11.0")
    // ListenableFuture bridge for the media library callbacks (Android Auto).
    implementation("org.jetbrains.kotlinx:kotlinx-coroutines-guava:1.11.0")

    // Unit testing
    testImplementation("junit:junit:4.13.2")
    testImplementation("org.jetbrains.kotlinx:kotlinx-coroutines-test:1.11.0")
    testImplementation("io.mockk:mockk:1.14.13")
    testImplementation("com.google.truth:truth:1.4.5")
    // The auth-scoping guards live in the COMPOSITION of interceptor +
    // authenticator + OkHttp's retry loop, so they need a real client against
    // a real socket — a mock-based test passes while the app leaks. Matches
    // the TV client's suite (clients/android/app/build.gradle.kts).
    testImplementation("com.squareup.okhttp3:mockwebserver:5.5.1")
}
