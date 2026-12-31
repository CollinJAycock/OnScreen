package tv.onscreen.mobile.di

import android.content.Context
import com.squareup.moshi.Moshi
import dagger.Lazy
import dagger.Module
import dagger.Provides
import dagger.hilt.InstallIn
import dagger.hilt.android.qualifiers.ApplicationContext
import dagger.hilt.components.SingletonComponent
import okhttp3.ConnectionPool
import okhttp3.OkHttpClient
import okhttp3.logging.HttpLoggingInterceptor
import retrofit2.Retrofit
import retrofit2.converter.moshi.MoshiConverterFactory
import tv.onscreen.mobile.data.api.AcceptLanguageInterceptor
import tv.onscreen.mobile.data.api.AuthInterceptor
import tv.onscreen.mobile.data.api.BaseUrlInterceptor
import tv.onscreen.mobile.data.api.OnScreenApi
import tv.onscreen.mobile.data.api.TokenAuthenticator
import tv.onscreen.mobile.data.prefs.ServerPrefs
import tv.onscreen.mobile.i18n.AppLocales
import java.util.concurrent.TimeUnit
import javax.inject.Qualifier
import javax.inject.Singleton
import tv.onscreen.mobile.data.api.TokenRefresher
import tv.onscreen.mobile.data.downloads.DownloadOwner
import tv.onscreen.mobile.data.downloads.OnScreenDownloadManager
import tv.onscreen.mobile.data.home.BoxApi
import tv.onscreen.mobile.data.home.HomeNetwork
import tv.onscreen.mobile.data.home.HomeSockets
import tv.onscreen.mobile.data.home.ItemServers
import tv.onscreen.mobile.data.home.ServerSwitch

@Qualifier
@Retention(AnnotationRetention.BINARY)
annotation class AuthClient

/** The main client without its whole-call ceiling, for whole-file bodies;
 *  see [withoutCallTimeout]. */
@Qualifier
@Retention(AnnotationRetention.BINARY)
annotation class TransferClient

@Module
@InstallIn(SingletonComponent::class)
object NetworkModule {

    @Provides
    @Singleton
    fun provideMoshi(): Moshi = Moshi.Builder().build()

    @Provides
    @Singleton
    fun provideBaseUrlInterceptor(
        prefs: ServerPrefs,
        items: ItemServers,
        gate: Lazy<ServerSwitch>,
    ): BaseUrlInterceptor {
        return BaseUrlInterceptor(prefs, items) { gate.get() }
    }

    /** Logcat interceptor so we can see request paths, status codes,
     *  and rough timing of every API call. Headers + body are
     *  intentionally skipped to keep bearer tokens out of logs — but
     *  BASIC still logs the full request line, and stream/asset URLs
     *  (download + stopTranscode) carry ?token=, so release builds log
     *  NONE. (BuildConfig generation is enabled via
     *  `buildFeatures { buildConfig = true }` in app/build.gradle.kts.) */
    private fun loggingInterceptor(): HttpLoggingInterceptor =
        HttpLoggingInterceptor().apply {
            level = if (tv.onscreen.mobile.BuildConfig.DEBUG) {
                HttpLoggingInterceptor.Level.BASIC
            } else {
                HttpLoggingInterceptor.Level.NONE
            }
        }

    /** The app's language on every request (both clients), so the server's
     *  error messages come back in the language on screen. */
    @Provides
    @Singleton
    fun provideAcceptLanguageInterceptor(@ApplicationContext context: Context): AcceptLanguageInterceptor =
        AcceptLanguageInterceptor { AppLocales.currentTag(context) }

    /** Plain client for auth refresh calls — no authenticator, avoids circular dep. */
    @Provides
    @Singleton
    @AuthClient
    fun provideAuthOkHttpClient(
        baseUrlInterceptor: BaseUrlInterceptor,
        acceptLanguage: AcceptLanguageInterceptor,
        network: HomeNetwork,
    ): OkHttpClient {
        return OkHttpClient.Builder()
            .socketFactory(HomeSockets { network.route })
            .connectTimeout(10, TimeUnit.SECONDS)
            .readTimeout(15, TimeUnit.SECONDS)
            .addInterceptor(baseUrlInterceptor)
            .addInterceptor(acceptLanguage)
            .addInterceptor(loggingInterceptor())
            .build()
    }

    @Provides
    @Singleton
    @AuthClient
    fun provideAuthRetrofit(@AuthClient client: OkHttpClient, moshi: Moshi): Retrofit {
        return Retrofit.Builder()
            .baseUrl("http://localhost/")
            .client(client)
            .addConverterFactory(MoshiConverterFactory.create(moshi))
            .build()
    }

    @Provides
    @Singleton
    @AuthClient
    fun provideAuthApi(@AuthClient retrofit: Retrofit): OnScreenApi {
        return retrofit.create(OnScreenApi::class.java)
    }

    /** The bearer-attaching interceptor, shared so identity transitions can
     *  drop its token cache (see AuthInterceptor.invalidateCache). */
    @Provides
    @Singleton
    fun provideAuthInterceptor(prefs: ServerPrefs, gate: Lazy<ServerSwitch>): AuthInterceptor =
        AuthInterceptor(prefs) { gate.get() }

    /** The one place that renews a sign-in, for both servers. */
    @Provides
    @Singleton
    fun provideTokenRefresher(
        prefs: ServerPrefs,
        @AuthClient authApi: OnScreenApi,
        authInterceptor: AuthInterceptor,
        gate: Lazy<ServerSwitch>,
        // Lazy, not the instance: the download manager needs Moshi and the
        // API, and both need the client that this is part of. Deferring the
        // lookup to the moment of an involuntary sign-out breaks that cycle.
        downloads: Lazy<OnScreenDownloadManager>,
    ): TokenRefresher = TokenRefresher(prefs, { authApi }, authInterceptor, { gate.get() }) { was ->
        // The main server refused to renew: the path a remote revoke after a
        // phone is lost, sold, or handed on actually travels down, but also a
        // refresh whose answer was lost in a network handoff (the next refresh
        // presents the superseded token and is refused). So downloads are not
        // wiped here, but they cannot stay usable either: offline playback
        // falls back to the local file whenever the item fetch throws, and the
        // next person to pair (a second household member, a restricted child
        // profile) would play everything the previous account had. They are
        // locked to the identity that was signed in: queued and running work is
        // cancelled now, completed files are hidden until the same server +
        // user signs in again, and a different sign-in erases them
        // (OnScreenDownloadManager.lockForSignOut / claimFor).
        runCatching { downloads.get().lockForSignOut(DownloadOwner.of(was.url, was.userId)) }
    }

    /** For an address in the home before (and while) the app signs in on the
     *  box there: it says nothing about the app or the person, and goes nowhere
     *  else. See HomeRepository. */
    @Provides
    @Singleton
    fun provideBoxApi(moshi: Moshi): BoxApi {
        // Not to be sent on to somewhere else, and nobody waits long: the
        // caller asks several addresses at once, for a second or two.
        val client = OkHttpClient.Builder()
            .connectTimeout(5, TimeUnit.SECONDS)
            .readTimeout(10, TimeUnit.SECONDS)
            .callTimeout(15, TimeUnit.SECONDS)
            // A new connection for every question. One that is left from
            // before can be dead without anybody knowing, and "is the box
            // there" would be answered with no.
            .connectionPool(ConnectionPool(0, 1, TimeUnit.SECONDS))
            .followRedirects(false)
            .followSslRedirects(false)
            .addInterceptor(loggingInterceptor())
            .build()
        return BoxApi { sockets ->
            Retrofit.Builder()
                .baseUrl("http://localhost/")
                .client(if (sockets == null) client else client.newBuilder().socketFactory(sockets).build())
                .addConverterFactory(MoshiConverterFactory.create(moshi))
                .build()
                .create(OnScreenApi::class.java)
        }
    }

    /** Main client with auth interceptor and token refresh authenticator. */
    @Provides
    @Singleton
    fun provideOkHttpClient(
        prefs: ServerPrefs,
        baseUrlInterceptor: BaseUrlInterceptor,
        authInterceptor: AuthInterceptor,
        acceptLanguage: AcceptLanguageInterceptor,
        refresher: TokenRefresher,
        network: HomeNetwork,
    ): OkHttpClient {
        // OkHttp's default Dispatcher caps concurrent requests per
        // host at 5. The shared client is also Coil's HTTP backend,
        // so a fast-scrolling photo viewer or a library grid loading
        // 50 thumbnails saturates that limit and blocks new requests
        // until in-flight ones drain. Bump per-host to 16 — covers
        // a row of cards plus background pre-fetches without flooding
        // the server. Total max stays at the default 64.
        val dispatcher = okhttp3.Dispatcher().apply {
            maxRequestsPerHost = 16
        }
        val builder = OkHttpClient.Builder()
            // To the box at home over the Wi-Fi, also when everything else
            // goes over mobile data. The clients made from this one (the event
            // stream, the pictures) do the same.
            .socketFactory(HomeSockets { network.route })
            .connectTimeout(15, TimeUnit.SECONDS)
            .readTimeout(60, TimeUnit.SECONDS)
            .writeTimeout(30, TimeUnit.SECONDS)
            // Whole-call ceiling, matching the TV client. Without it the
            // per-stage timeouts above can be renewed indefinitely by a server
            // that keeps dribbling bytes, so a call never terminates and the
            // coroutine awaiting it never resumes. 120 s is far above any
            // legitimate API round-trip. It also bounds the body read, so the
            // callers that read a whole file (offline downloads, the EPUB
            // prefetch) take the @TransferClient copy instead.
            .callTimeout(120, TimeUnit.SECONDS)
            .dispatcher(dispatcher)
            .addInterceptor(baseUrlInterceptor)
            .addInterceptor(authInterceptor)
            .addInterceptor(acceptLanguage)
            .addInterceptor(loggingInterceptor())
            .authenticator(TokenAuthenticator(prefs, refresher))

        return builder.build()
    }

    @Provides
    @Singleton
    @TransferClient
    fun provideTransferOkHttpClient(client: OkHttpClient): OkHttpClient = client.withoutCallTimeout()

    @Provides
    @Singleton
    fun provideRetrofit(client: OkHttpClient, moshi: Moshi): Retrofit {
        return Retrofit.Builder()
            .baseUrl("http://localhost/")
            .client(client)
            .addConverterFactory(MoshiConverterFactory.create(moshi))
            .build()
    }

    @Provides
    @Singleton
    fun provideOnScreenApi(retrofit: Retrofit): OnScreenApi {
        return retrofit.create(OnScreenApi::class.java)
    }
}

/**
 * This client without its whole-call ceiling, for a response whose body is a
 * whole file: an offline download, an EPUB. The shared client's 120 s
 * callTimeout bounds the body read too, so a movie on a normal connection was
 * cut off every two minutes, retried from its partial file, and abandoned
 * after the worker's retry cap. The read timeout stays, so a stalled transfer
 * still fails. Shares the parent's connection pool, interceptors and
 * authenticator.
 */
fun OkHttpClient.withoutCallTimeout(): OkHttpClient =
    newBuilder().callTimeout(0, TimeUnit.MILLISECONDS).build()
