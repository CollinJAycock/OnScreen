package tv.onscreen.android.di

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
import tv.onscreen.android.BuildConfig
import tv.onscreen.android.data.api.AuthInterceptor
import tv.onscreen.android.data.api.BaseUrlInterceptor
import tv.onscreen.android.data.api.OnScreenApi
import tv.onscreen.android.data.api.TokenAuthenticator
import tv.onscreen.android.data.api.TokenRefresher
import tv.onscreen.android.data.home.BoxApi
import tv.onscreen.android.data.home.HomeNetwork
import tv.onscreen.android.data.home.HomeSockets
import tv.onscreen.android.data.home.ItemServers
import tv.onscreen.android.data.home.ServerSwitch
import tv.onscreen.android.data.prefs.ServerPrefs
import tv.onscreen.android.i18n.AcceptLanguageInterceptor
import tv.onscreen.android.i18n.AppLocale
import java.util.concurrent.TimeUnit
import javax.inject.Qualifier
import javax.inject.Singleton

@Qualifier
@Retention(AnnotationRetention.BINARY)
annotation class AuthClient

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
     *  carry ?token=, so release builds log NONE. (BuildConfig
     *  generation is opted in via `buildFeatures { buildConfig = true }`
     *  in app/build.gradle.kts.) */
    private fun loggingInterceptor(): HttpLoggingInterceptor =
        HttpLoggingInterceptor().apply {
            level = if (BuildConfig.DEBUG) {
                HttpLoggingInterceptor.Level.BASIC
            } else {
                HttpLoggingInterceptor.Level.NONE
            }
        }

    /** The app's language on every request (both clients), so the server's
     *  messages come in the language on screen. */
    @Provides
    @Singleton
    fun provideAcceptLanguageInterceptor(@ApplicationContext context: Context): AcceptLanguageInterceptor =
        AcceptLanguageInterceptor { AppLocale.current(context) }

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
            // Whole-call ceiling. read/connect timeouts only bound a single
            // socket operation, so a peer that dribbles a byte inside every
            // window keeps the call alive indefinitely — on a TV that is a
            // spinner with no way out but the remote's BACK button.
            .callTimeout(30, TimeUnit.SECONDS)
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
            .baseUrl(BaseUrlInterceptor.PLACEHOLDER_BASE_URL)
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
     *  drop its token cache (see AuthInterceptor.invalidateCache). It used to
     *  be constructed inline below, which left no handle to invalidate. */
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
    ): TokenRefresher = TokenRefresher(prefs, { authApi }, authInterceptor, { gate.get() })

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
                .baseUrl(BaseUrlInterceptor.PLACEHOLDER_BASE_URL)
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
            // See the note on the other client. Generous here because this one
            // carries library listings and artwork on a cold server, but still
            // bounded — the SSE stream derives its own client (no call
            // timeout, a read timeout above the server's keepalive) and is
            // unaffected.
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
    fun provideRetrofit(client: OkHttpClient, moshi: Moshi): Retrofit {
        return Retrofit.Builder()
            .baseUrl(BaseUrlInterceptor.PLACEHOLDER_BASE_URL)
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
