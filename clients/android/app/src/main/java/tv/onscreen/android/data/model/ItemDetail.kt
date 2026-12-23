package tv.onscreen.android.data.model

import com.squareup.moshi.JsonClass

@JsonClass(generateAdapter = true)
data class ItemDetail(
    val id: String,
    val library_id: String,
    val title: String,
    val type: String,
    /** A track's or book's artist / author as tagged (the scanner keeps it
     *  here). Names the background media session when the item's parents
     *  can't be looked up. */
    val original_title: String? = null,
    val year: Int? = null,
    val summary: String? = null,
    val rating: Double? = null,
    /** v2.6. Scores from other sites, for a movie or show whose server has
     *  them. Null otherwise, and from older servers. */
    val external_ratings: ExternalRatings? = null,
    val duration_ms: Long? = null,
    val poster_path: String? = null,
    val fanart_path: String? = null,
    /** v2.6. A transparent clear logo (PNG), served through /artwork/ like
     *  the poster but fetched WITHOUT ?w= (a resize re-encodes it as JPEG and
     *  loses the transparency): see artworkOriginalUrl. Null when the item
     *  has none, and from older servers. */
    val logo_path: String? = null,
    /** v2.6. A wide banner and disc / CD art, like [logo_path]. Not shown
     *  by this app yet; decoded so they're at hand. */
    val banner_path: String? = null,
    val disc_art_path: String? = null,
    val content_rating: String? = null,
    val genres: List<String> = emptyList(),
    /** v2.6. A movie's production companies or a show's networks, in the
     *  provider's order. Empty when none, and from older servers. */
    val studios: List<StudioRef> = emptyList(),
    val parent_id: String? = null,
    val index: Int? = null,
    /** v2.6. The last episode a multi-episode file covers (see
     *  ChildItem.index_end). Null for a single episode and older servers. */
    val index_end: Int? = null,
    val view_offset_ms: Long = 0,
    val updated_at: Long = 0,
    val is_favorite: Boolean = false,
    val files: List<ItemFile> = emptyList(),
    /** v2.5. Caller's state for a playable video — "watched" | "in_progress"
     *  | "unwatched" (manual marks included). Omitted for other types and by
     *  older servers; shows and seasons use GET /items/{id}/up-next instead. */
    val watch_state: String? = null,
)

/** Scores from other sites ([ItemDetail.external_ratings]); each is null when
 *  the title has none there. IMDb is 0-10, the other two 0-100. */
@JsonClass(generateAdapter = true)
data class ExternalRatings(
    val imdb_rating: Double? = null,
    val rotten_tomatoes: Int? = null,
    val metacritic: Int? = null,
)

/** A studio or network on an item ([ItemDetail.studios]). [kind] is
 *  "studio" or "network". */
@JsonClass(generateAdapter = true)
data class StudioRef(
    val id: String = "",
    val name: String = "",
    val kind: String? = null,
)
