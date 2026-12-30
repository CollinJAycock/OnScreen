package tv.onscreen.mobile.data

import android.net.Uri

/**
 * Builds a full artwork URL for Coil image loading. Default width targets
 * TV poster cards (~240dp @ 320dpi + 1.2× focus scale ≈ 576px).
 *
 * [width] null asks for the original: a clear logo (logo_path) is a
 * transparent PNG, and any ?w=/?h= makes the server re-encode it as a JPEG,
 * which has no transparency.
 *
 * [version] is the updated_at that the API gives with [path] (a number, or
 * the text a library listing has it as). A picture that is replaced keeps its
 * path, and Coil's memory cache goes by the address alone: the version makes
 * it another one. Without it the server is asked, but only once the picture
 * has left the memory.
 */
fun artworkUrl(serverUrl: String, path: String, width: Int? = 500, version: Any? = null): String {
    // Uri.encode preserves path separators ('/') and encodes spaces and special chars.
    val encoded = path.split("/").joinToString("/") { Uri.encode(it) }
    val v = version?.toString().orEmpty()
    val query = buildList {
        if (width != null) add("w=$width")
        if (v.isNotEmpty() && v != "0") add("v=${Uri.encode(v)}")
    }
    val url = "${serverUrl}/artwork/${encoded}"
    return if (query.isEmpty()) url else "$url?${query.joinToString("&")}"
}
