package tv.onscreen.android.data.model

import com.squareup.moshi.JsonClass

@JsonClass(generateAdapter = true)
data class SearchResult(
    val id: String,
    val library_id: String,
    val title: String,
    val type: String,
    val year: Int? = null,
    val poster_path: String? = null,
    val thumb_path: String? = null,
    /** The version of the pictures (see artworkUrl); 0 from an older server. */
    val updated_at: Long = 0,
)
