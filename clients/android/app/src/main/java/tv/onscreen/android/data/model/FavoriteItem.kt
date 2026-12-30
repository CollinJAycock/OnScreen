package tv.onscreen.android.data.model

import com.squareup.moshi.JsonClass

@JsonClass(generateAdapter = true)
data class FavoriteItem(
    val id: String,
    val library_id: String,
    val type: String,
    val title: String,
    val year: Int? = null,
    val summary: String? = null,
    val poster_path: String? = null,
    val thumb_path: String? = null,
    val duration_ms: Long? = null,
    val favorited_at: Long = 0,
    /** The version of the pictures (see artworkUrl); 0 from an older server. */
    val updated_at: Long = 0,
)
