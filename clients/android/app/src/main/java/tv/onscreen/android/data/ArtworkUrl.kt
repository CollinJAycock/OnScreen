package tv.onscreen.android.data

import android.net.Uri

/**
 * Builds a full artwork URL for Coil image loading. Default width targets
 * TV poster cards (~240dp @ 320dpi + 1.2× focus scale ≈ 576px).
 *
 * The scheme is lowercased because Coil's fetcher matcher is
 * case-sensitive on the URL scheme (`http://` / `https://`) while
 * OkHttp's HttpUrl parser is not. A server URL saved as
 * `Https://example.com` works fine for Retrofit / direct-play but
 * makes Coil throw "Unable to create a fetcher that supports"
 * — symptom is every poster on the home screen rendering as a flat
 * colour tile while video playback still works. Normalising here
 * fixes both existing installs (capital-H stored) and any future
 * inputs the setup flow forgot to canonicalise.
 *
 * [version] is the updated_at that the API gives with [path] (a number, or
 * the text a library listing has it as). A picture that is replaced keeps its
 * path, and Coil's memory cache goes by the address alone: the version makes
 * it another one. Without it the server is asked, but only once the picture
 * has left the memory.
 */
fun artworkUrl(serverUrl: String, path: String, width: Int = 500, version: Any? = null): String {
    // Uri.encode preserves path separators ('/') and encodes spaces and special chars.
    val encoded = path.split("/").joinToString("/") { Uri.encode(it) }
    val url = "${normaliseScheme(serverUrl)}/artwork/${encoded}?w=$width"
    val v = version?.toString().orEmpty()
    return if (v.isEmpty() || v == "0") url else "$url&v=${Uri.encode(v)}"
}

/**
 * [artworkUrl] without the resize: the image as stored. For transparent
 * art (a clear logo, v2.6) — the server re-encodes a resized image as JPEG,
 * which fills the transparency in.
 */
fun artworkOriginalUrl(serverUrl: String, path: String): String {
    val encoded = path.split("/").joinToString("/") { Uri.encode(it) }
    return "${normaliseScheme(serverUrl)}/artwork/${encoded}"
}

/** Lowercase the scheme prefix of an http(s) URL. Pass-through for
 *  values that don't start with http:// / https:// in any casing. */
internal fun normaliseScheme(url: String): String {
    val sep = "://"
    val idx = url.indexOf(sep)
    if (idx <= 0) return url
    val scheme = url.substring(0, idx).lowercase()
    return scheme + url.substring(idx)
}
