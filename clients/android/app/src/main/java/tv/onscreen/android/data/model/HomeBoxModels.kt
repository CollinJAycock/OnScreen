package tv.onscreen.android.data.model

import com.squareup.moshi.JsonClass

/** GET /api/v1/outposts/home on the main server: the boxes of the caller's
 *  household, and where each is in the home. */
@JsonClass(generateAdapter = true)
data class HomeAnswers(val data: List<HomeAnswer>? = null)

@JsonClass(generateAdapter = true)
data class HomeAnswer(
    val id: String,
    val name: String = "",
    val addresses: List<String>? = null,
    /** What the box proves with that it is this one, to this person. */
    val key: String,
    /** In the same home as this device; null when that can't be told. */
    val near: Boolean? = null,
)

/** GET /api/v1/outpost/hello on the box (see HomeProof). */
@JsonClass(generateAdapter = true)
data class HelloAnswer(val proof: String? = null)

/** POST /api/v1/outposts/{id}/tried on the main server: whether this device
 *  could reach the box in the home. */
@JsonClass(generateAdapter = true)
data class TriedRequest(
    /** Made up by the app, and kept. */
    val device_id: String,
    /** What the page of the box calls it. */
    val device: String,
    val address: String,
    val reached: Boolean,
    /** It never leaves the home: a TV. */
    val stays: Boolean,
)

/** POST /api/v1/auth/pair/claim on the main server: approve the code [pin]. */
@JsonClass(generateAdapter = true)
data class PairClaimRequest(
    val pin: String,
    val device_name: String,
    /** The box that the code is one of. Never without it: a fake box could
     *  pass on a code of the main server itself, and be signed in there. */
    val outpost: String,
)
