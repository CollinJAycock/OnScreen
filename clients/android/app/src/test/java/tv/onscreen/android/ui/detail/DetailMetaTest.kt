package tv.onscreen.android.ui.detail

import com.google.common.truth.Truth.assertThat
import com.squareup.moshi.Moshi
import org.junit.Test
import tv.onscreen.android.data.model.ExternalRatings
import tv.onscreen.android.data.model.ItemDetail
import tv.onscreen.android.data.model.StudioRef
import tv.onscreen.android.i18n.AppLanguage
import tv.onscreen.android.i18n.TestStrings
import java.util.Locale

/** The detail screen's metadata line and clear logo (server v2.6). */
class DetailMetaTest {

    private fun line(item: ItemDetail, tag: String = AppLanguage.ENGLISH) =
        DetailMeta.lineParts(item).map { TestStrings.resolve(it, tag) }

    @Test
    fun `the running time reads as before in English, in each language's words elsewhere`() {
        val movie = item().copy(duration_ms = 90 * 60_000L, content_rating = "PG-13")
        assertThat(line(movie)).containsExactly("1999", "PG-13", "1h 30m", "Drama").inOrder()
        assertThat(line(movie, AppLanguage.SPANISH)).contains("1 h 30 min")
        assertThat(line(movie, AppLanguage.CHINESE)).contains("1 小时 30 分钟")
        assertThat(TestStrings.resolve(DetailMeta.runtime(45 * 60_000L))).isEqualTo("45m")
        assertThat(TestStrings.resolve(DetailMeta.runtime(45 * 60_000L), AppLanguage.SPANISH)).isEqualTo("45 min")
    }

    private fun item(type: String = "movie", logo: String? = null, studios: List<StudioRef> = emptyList()) =
        ItemDetail(
            id = "i", library_id = "l", title = "T", type = type, year = 1999,
            genres = listOf("Drama"), logo_path = logo, studios = studios,
        )

    @Test
    fun `studios and networks join the metadata line after the genres`() {
        val parts = line(
            item(studios = listOf(StudioRef("1", "Warner Bros."), StudioRef("2", "Village Roadshow"), StudioRef("3", "Silver"))),
        )

        assertThat(parts).containsExactly("1999", "Drama", "Warner Bros., Village Roadshow").inOrder()
    }

    @Test
    fun `no studios leaves the line as it was`() {
        assertThat(line(item())).containsExactly("1999", "Drama").inOrder()
        assertThat(line(item(studios = listOf(StudioRef("1", " "))))).containsExactly("1999", "Drama")
    }

    @Test
    fun `other sites' scores follow the rating, in the web app's words`() {
        val rated = item().copy(
            rating = 8.7,
            external_ratings = ExternalRatings(imdb_rating = 9.0, rotten_tomatoes = 91, metacritic = 82),
        )

        assertThat(line(rated))
            .containsExactly("1999", "★ 8.7", "IMDb 9.0", "RT 91%", "Metacritic 82", "Drama").inOrder()
        // Site names aren't translated.
        assertThat(line(rated, AppLanguage.CHINESE)).containsAtLeast("IMDb 9.0", "RT 91%", "Metacritic 82").inOrder()
    }

    @Test
    fun `only the scores a title has are shown`() {
        fun scores(ratings: ExternalRatings?) = line(item().copy(external_ratings = ratings))

        assertThat(scores(ExternalRatings(rotten_tomatoes = 0))).containsExactly("1999", "RT 0%", "Drama").inOrder()
        assertThat(scores(ExternalRatings(imdb_rating = 7.25, metacritic = 60)))
            .containsExactly("1999", "IMDb 7.3", "Metacritic 60", "Drama").inOrder()
        assertThat(scores(ExternalRatings())).containsExactly("1999", "Drama").inOrder()
        assertThat(scores(null)).containsExactly("1999", "Drama").inOrder()
    }

    @Test
    fun `an IMDb score keeps its decimal point on a Spanish TV`() {
        val before = Locale.getDefault()
        try {
            Locale.setDefault(Locale.forLanguageTag("es-ES"))
            assertThat(line(item().copy(external_ratings = ExternalRatings(imdb_rating = 9.3)))).contains("IMDb 9.3")
        } finally {
            Locale.setDefault(before)
        }
    }

    @Test
    fun `detail decodes the scores the server has, and their absence`() {
        val adapter = Moshi.Builder().build().adapter(ItemDetail::class.java)
        fun decode(extra: String) =
            adapter.fromJson("""{"id":"i","library_id":"l","title":"T","type":"movie"$extra}""")!!.external_ratings

        assertThat(
            decode(
                ""","external_ratings":{"imdb_id":"tt0111161","imdb_rating":9.3,"imdb_votes":2900000,
                   "rotten_tomatoes":91,"metacritic":82}""",
            ),
        ).isEqualTo(ExternalRatings(imdb_rating = 9.3, rotten_tomatoes = 91, metacritic = 82))
        assertThat(decode(""","external_ratings":{"metacritic":82}""")).isEqualTo(ExternalRatings(metacritic = 82))
        assertThat(decode("")).isNull()
    }

    @Test
    fun `a movie's or show's logo stands in for the title, nothing else's`() {
        assertThat(DetailMeta.logoPath(item(logo = "a/logo.png"))).isEqualTo("a/logo.png")
        assertThat(DetailMeta.logoPath(item(type = "show", logo = "s/logo.png"))).isEqualTo("s/logo.png")
        assertThat(DetailMeta.logoPath(item(type = "episode", logo = "e/logo.png"))).isNull()
        assertThat(DetailMeta.logoPath(item(logo = ""))).isNull()
        assertThat(DetailMeta.logoPath(item())).isNull()
    }

    @Test
    fun `detail decodes logo, banner, disc art and studios, and older servers' lack of them`() {
        val adapter = Moshi.Builder().build().adapter(ItemDetail::class.java)
        val v26 = adapter.fromJson(
            """{"id":"i","library_id":"l","title":"T","type":"movie","logo_path":"x/logo.png",
               "banner_path":"x/banner.jpg","disc_art_path":"x/disc.png",
               "studios":[{"id":"s1","name":"A24","kind":"studio"}]}""",
        )!!
        val old = adapter.fromJson("""{"id":"i","library_id":"l","title":"T","type":"movie"}""")!!

        assertThat(v26.logo_path).isEqualTo("x/logo.png")
        assertThat(v26.banner_path).isEqualTo("x/banner.jpg")
        assertThat(v26.disc_art_path).isEqualTo("x/disc.png")
        assertThat(v26.studios.map { it.name }).containsExactly("A24")
        assertThat(old.logo_path).isNull()
        assertThat(old.studios).isEmpty()
    }
}
