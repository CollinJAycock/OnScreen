package tv.onscreen.android.ui.detail

import tv.onscreen.android.R
import tv.onscreen.android.data.model.ExternalRatings
import tv.onscreen.android.data.model.ItemDetail
import tv.onscreen.android.i18n.UiText
import java.util.Locale

/** What the detail screen shows under the title. */
object DetailMeta {

    /** Types whose clear logo (logo_path, v2.6) stands in for the title. */
    private val LOGO_TYPES = setOf("movie", "show")

    /**
     * The metadata line's parts, joined with " · ": year, content rating,
     * runtime, rating, the scores other sites give it, up to three genres,
     * and (v2.6) up to two studios — a movie's production companies, a show's
     * networks.
     */
    fun lineParts(item: ItemDetail): List<UiText> {
        val parts = mutableListOf<UiText>()
        item.year?.let { parts.add(UiText.Raw(it.toString())) }
        item.content_rating?.let { parts.add(UiText.Raw(it)) }
        item.duration_ms?.let { parts.add(runtime(it)) }
        item.rating?.let { parts.add(UiText.Raw("★ %.1f".format(it))) }
        item.external_ratings?.let { parts.addAll(scores(it)) }
        if (item.genres.isNotEmpty()) parts.add(UiText.Raw(item.genres.take(3).joinToString(", ")))
        val studios = item.studios.map { it.name.trim() }.filter { it.isNotEmpty() }.distinct()
        if (studios.isNotEmpty()) parts.add(UiText.Raw(studios.take(2).joinToString(", ")))
        return parts
    }

    /** The other sites' scores [ratings] has, as the web app writes them:
     *  "IMDb 9.3", "RT 91%", "Metacritic 82". Site names and digits are the
     *  same in every language. */
    fun scores(ratings: ExternalRatings): List<UiText> = listOfNotNull(
        ratings.imdb_rating?.let { UiText.Raw("IMDb %.1f".format(Locale.ROOT, it)) },
        ratings.rotten_tomatoes?.let { UiText.Raw("RT $it%") },
        ratings.metacritic?.let { UiText.Raw("Metacritic $it") },
    )

    /** A running time: "1h 30m", "45m". */
    fun runtime(ms: Long): UiText {
        val min = ms / 60_000
        return if (min >= 60) {
            UiText.Res(R.string.runtime_hours, min / 60, min % 60)
        } else {
            UiText.Res(R.string.runtime_minutes, min)
        }
    }

    /** The clear logo to show in place of the title, when [item] (a movie or
     *  show) has one. */
    fun logoPath(item: ItemDetail): String? =
        item.logo_path?.takeIf { it.isNotBlank() && item.type in LOGO_TYPES }
}
