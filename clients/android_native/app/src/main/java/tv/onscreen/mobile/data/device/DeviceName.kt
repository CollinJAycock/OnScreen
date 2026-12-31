package tv.onscreen.mobile.data.device

import android.os.Build
import java.util.Locale
import javax.inject.Inject
import javax.inject.Singleton

/**
 * What this phone calls itself where somebody has to recognise it: in the
 * signed-in devices of the box at home, and on that box's page when it can't
 * be reached. "Samsung SM-S721B"; not the name its owner gave it, which is
 * often their own.
 */
@Singleton
class DeviceName @Inject constructor() {
    val value: String = of(Build.MANUFACTURER, Build.MODEL)

    companion object {
        internal fun of(manufacturer: String?, model: String?): String {
            val make = manufacturer?.trim().orEmpty().replaceFirstChar { it.uppercase(Locale.ROOT) }
            val name = model?.trim().orEmpty()
            return when {
                name.isEmpty() -> make.ifEmpty { "Android" }
                // Some put their own name in the model already.
                name.startsWith(make, ignoreCase = true) -> name
                else -> "$make $name"
            }.take(80)
        }
    }
}
