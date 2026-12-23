package tv.onscreen.mobile.data.model

import com.google.common.truth.Truth.assertThat
import com.squareup.moshi.Moshi
import com.squareup.moshi.Types
import org.junit.Test
import tv.onscreen.mobile.data.api.ApiResponse

/** The review scores on an item (GET /items/{id}) decode, each one optional. */
class ExternalRatingsTest {

    private fun detail(extra: String): ItemDetail {
        val type = Types.newParameterizedType(ApiResponse::class.java, ItemDetail::class.java)
        return Moshi.Builder().build().adapter<ApiResponse<ItemDetail>>(type)
            .fromJson("""{"data":{"id":"m","library_id":"l","title":"T","type":"movie"$extra}}""")!!.data
    }

    @Test
    fun `external ratings decode`() {
        val r = detail(
            ""","external_ratings":{"imdb_id":"tt0111161","imdb_rating":9.3,"imdb_votes":2900000,""" +
                """"rotten_tomatoes":91,"metacritic":82}""",
        ).external_ratings
        assertThat(r).isEqualTo(ExternalRatings("tt0111161", 9.3, 2_900_000, 91, 82))
    }

    @Test
    fun `external ratings and each score are optional`() {
        assertThat(detail("").external_ratings).isNull()
        assertThat(detail(""","external_ratings":{"imdb_rating":8}""").external_ratings)
            .isEqualTo(ExternalRatings(imdb_rating = 8.0))
    }
}
