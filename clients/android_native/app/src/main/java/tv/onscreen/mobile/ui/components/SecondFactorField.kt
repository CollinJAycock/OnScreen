package tv.onscreen.mobile.ui.components

import androidx.compose.foundation.text.KeyboardActions
import androidx.compose.foundation.text.KeyboardOptions
import androidx.compose.material3.OutlinedTextField
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.runtime.Composable
import androidx.compose.ui.Modifier
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.text.input.ImeAction
import androidx.compose.ui.text.input.KeyboardType
import tv.onscreen.mobile.R

/** The keyboard for a second factor. A recovery code has letters, which the
 *  keypad for an authenticator's six digits can't type: there it could only be
 *  pasted. Password rather than Text, because keyboards neither correct nor
 *  learn what goes into such a field. */
internal fun secondFactorKeyboard(recovery: Boolean): KeyboardType =
    if (recovery) KeyboardType.Password else KeyboardType.NumberPassword

/** The field for a second factor: an authenticator's code ([label] names it)
 *  or, with [recovery], a recovery code. [SecondFactorSwitch] changes between
 *  the two. */
@Composable
internal fun SecondFactorField(
    label: String,
    code: String,
    onCodeChange: (String) -> Unit,
    recovery: Boolean,
    onDone: () -> Unit,
    modifier: Modifier = Modifier,
) {
    OutlinedTextField(
        value = code,
        onValueChange = onCodeChange,
        singleLine = true,
        label = { Text(if (recovery) stringResource(R.string.totp_recovery_code) else label) },
        keyboardOptions = KeyboardOptions(
            keyboardType = secondFactorKeyboard(recovery),
            imeAction = ImeAction.Done,
        ),
        keyboardActions = KeyboardActions(onDone = { if (code.isNotBlank()) onDone() }),
        modifier = modifier,
    )
}

/** "Use a recovery code instead", and back. */
@Composable
internal fun SecondFactorSwitch(recovery: Boolean, onChange: (Boolean) -> Unit) {
    TextButton(onClick = { onChange(!recovery) }) {
        Text(stringResource(if (recovery) R.string.totp_use_authenticator else R.string.totp_use_recovery))
    }
}
