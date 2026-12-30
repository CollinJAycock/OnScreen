package tv.onscreen.mobile.ui.pair

import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.verticalScroll
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.height
import androidx.compose.foundation.layout.imePadding
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.systemBarsPadding
import androidx.compose.foundation.layout.widthIn
import androidx.compose.foundation.text.KeyboardActions
import androidx.compose.foundation.text.KeyboardOptions
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.filled.Visibility
import androidx.compose.material.icons.filled.VisibilityOff
import androidx.compose.material3.Button
import androidx.compose.material3.CircularProgressIndicator
import androidx.compose.material3.Icon
import androidx.compose.material3.IconButton
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.OutlinedTextField
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.runtime.Composable
import androidx.compose.runtime.LaunchedEffect
import androidx.lifecycle.compose.LifecycleStartEffect
import androidx.lifecycle.compose.collectAsStateWithLifecycle
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.saveable.rememberSaveable
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.text.font.FontFamily
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.res.stringResource
import tv.onscreen.mobile.R
import tv.onscreen.mobile.i18n.UiText
import tv.onscreen.mobile.i18n.asString
import tv.onscreen.mobile.ui.components.SecondFactorField
import tv.onscreen.mobile.ui.components.SecondFactorSwitch
import androidx.compose.ui.text.input.ImeAction
import androidx.compose.ui.text.input.KeyboardType
import androidx.compose.ui.text.input.PasswordVisualTransformation
import androidx.compose.ui.text.input.VisualTransformation
import androidx.compose.ui.unit.dp
import androidx.hilt.navigation.compose.hiltViewModel

@Composable
fun PairScreen(
    onPaired: () -> Unit,
    vm: PairViewModel = hiltViewModel(),
) {
    val state by vm.state.collectAsStateWithLifecycle()
    val context = LocalContext.current

    // Credential field state is hoisted here (rather than inside
    // ServerReadyChoice) so it survives the brief LoggingIn detour: a
    // failed login flips ServerReady -> LoggingIn -> ServerReady, which
    // tears down and rebuilds the choice screen. Holding the fields in
    // the always-present root keeps the user's typed username/password
    // intact so they only fix the wrong field, never retype everything.
    // The password is remember, not rememberSaveable: saved state is a Bundle
    // the system writes out (and hands back after process death), which is no
    // place for a password. The activity handles its own configuration
    // changes, so rotation keeps it anyway.
    var useLdap by rememberSaveable { mutableStateOf(false) }
    var username by rememberSaveable { mutableStateOf("") }
    var password by remember { mutableStateOf("") }
    var passwordVisible by rememberSaveable { mutableStateOf(false) }
    // Up here for the same reason: a refused code rebuilds the code step, which
    // would go back to asking for the six digits.
    var useRecoveryCode by rememberSaveable { mutableStateOf(false) }

    LaunchedEffect(state) {
        if (state is PairState.Done) onPaired()
        if ((state as? PairState.TotpRequired)?.recoveryOnly == true) useRecoveryCode = true
    }
    // The pairing poll runs only while this screen is started.
    LifecycleStartEffect(vm) {
        vm.setScreenVisible(true)
        onStopOrDispose { vm.setScreenVisible(false) }
    }
    // SSO bridge: when the VM has a Custom-Tabs URL queued, launch it
    // and immediately ack so a configuration change doesn't re-open
    // the browser. The polling started by startSsoBridge runs in
    // parallel and resolves the auth via the existing PairState.Done
    // path above.
    val ssoUrl by vm.ssoLaunchUrl.collectAsStateWithLifecycle()
    LaunchedEffect(ssoUrl) {
        ssoUrl?.let { url ->
            SsoLauncher.launch(context, url)
            vm.consumeSsoLaunchUrl()
        }
    }

    Column(
        modifier = Modifier
            .fillMaxSize()
            // No Scaffold here, so apply the insets ourselves: keep content
            // clear of the status/nav bars and lift it above the IME so the
            // text fields stay visible while typing (the app is edge-to-edge).
            .systemBarsPadding()
            .imePadding()
            // Scrollable because the sign-in form is taller than a landscape
            // phone (and Android 16 ignores orientation locks on tablets and
            // foldables anyway). Without it the centred column overflowed:
            // "Sign in with password" was clipped off-screen, and with the IME
            // up the focused field itself was hidden. The fillMaxSize min
            // height still reaches the Column, so short states stay centred.
            .verticalScroll(rememberScrollState())
            .padding(24.dp),
        horizontalAlignment = Alignment.CenterHorizontally,
        verticalArrangement = Arrangement.Center,
    ) {
        Text("OnScreen", style = MaterialTheme.typography.headlineLarge)
        Spacer(Modifier.height(32.dp))

        val knownServerUrl by vm.knownServerUrl.collectAsStateWithLifecycle()
        when (val s = state) {
            PairState.NeedsServer, PairState.ServerUnreachable, is PairState.Error ->
                ServerEntry(
                    error = (s as? PairState.Error)?.message
                        ?: (UiText.res(R.string.pair_server_unreachable).takeIf { s is PairState.ServerUnreachable }),
                    // Prefill with the kept URL (sign-out keeps it; so does a
                    // failed auto-resume) so the user edits, never retypes.
                    initialUrl = knownServerUrl.orEmpty(),
                    onSubmit = vm::submitServerUrl,
                )

            PairState.CheckingServer -> Loading(stringResource(R.string.pair_checking_server))

            is PairState.ServerReady -> {
                val providers by vm.providers.collectAsStateWithLifecycle()
                ServerReadyChoice(
                    providers = providers,
                    serverUrl = knownServerUrl,
                    onChangeServer = vm::editServer,
                    loginError = s.loginError,
                    useLdap = useLdap,
                    onUseLdapChange = { useLdap = it },
                    username = username,
                    onUsernameChange = { username = it },
                    password = password,
                    onPasswordChange = { password = it },
                    passwordVisible = passwordVisible,
                    onPasswordVisibleChange = { passwordVisible = it },
                    onPair = vm::startPairing,
                    onPasswordLogin = vm::loginWithPassword,
                    onLdapLogin = vm::loginWithLdap,
                    onSsoBridge = { vm.startSsoBridge() },
                )
            }

            PairState.RequestingCode -> Loading(stringResource(R.string.pair_requesting_code))

            is PairState.WaitingForClaim -> WaitingForClaim(code = s.code, retrying = s.retrying, onCancel = vm::reset)

            is PairState.TotpRequired -> TotpEntry(
                error = s.error,
                recovery = useRecoveryCode,
                onRecoveryChange = { useRecoveryCode = it },
                onSubmit = { code -> vm.verifyTotp(s.challengeToken, code) },
                onCancel = {
                    useRecoveryCode = false
                    vm.reset()
                },
            )

            PairState.LoggingIn -> Loading(stringResource(R.string.pair_signing_in))

            PairState.Done -> Loading(stringResource(R.string.pair_done))
        }
    }
}

@Composable
private fun Loading(label: String) {
    CircularProgressIndicator()
    Spacer(Modifier.height(16.dp))
    Text(label, style = MaterialTheme.typography.bodyLarge)
}

@Composable
private fun ServerEntry(error: UiText?, initialUrl: String, onSubmit: (String) -> Unit) {
    // Keyed on initialUrl: the kept URL loads async from DataStore, so the
    // field starts empty and re-seeds when the value arrives. User edits
    // survive recomposition via the saveable; a changed seed re-seeds only
    // because the key changes (first arrival), not on every keystroke.
    var url by rememberSaveable(initialUrl) { mutableStateOf(initialUrl) }
    Text(stringResource(R.string.pair_connect_title), style = MaterialTheme.typography.titleLarge)
    Spacer(Modifier.height(16.dp))
    OutlinedTextField(
        value = url,
        onValueChange = { url = it },
        singleLine = true,
        label = { Text(stringResource(R.string.pair_server_address)) },
        placeholder = { Text(stringResource(R.string.pair_server_address_example)) },

        supportingText = {
            // The viewmodel normalises bare hosts to http://<lan> or
            // https://<public> automatically, so users typing a raw
            // IP or hostname don't have to pick a scheme themselves.
            Text(stringResource(R.string.pair_server_address_hint))
        },
        keyboardOptions = KeyboardOptions(
            keyboardType = KeyboardType.Uri,
            imeAction = ImeAction.Done,
        ),
        keyboardActions = KeyboardActions(onDone = { onSubmit(url) }),
        modifier = Modifier.widthIn(max = 360.dp),
    )
    Spacer(Modifier.height(16.dp))
    Button(onClick = { onSubmit(url) }) { Text(stringResource(R.string.action_continue)) }
    if (error != null) {
        Spacer(Modifier.height(12.dp))
        Text(
            error.asString(),
            color = MaterialTheme.colorScheme.error,
            style = MaterialTheme.typography.bodyMedium,
        )
    }
}

@Composable
private fun ServerReadyChoice(
    providers: tv.onscreen.mobile.data.model.AuthProviders?,
    serverUrl: String?,
    onChangeServer: () -> Unit,
    loginError: UiText?,
    useLdap: Boolean,
    onUseLdapChange: (Boolean) -> Unit,
    username: String,
    onUsernameChange: (String) -> Unit,
    password: String,
    onPasswordChange: (String) -> Unit,
    passwordVisible: Boolean,
    onPasswordVisibleChange: (Boolean) -> Unit,
    onPair: () -> Unit,
    onPasswordLogin: (String, String) -> Unit,
    onLdapLogin: (String, String) -> Unit,
    onSsoBridge: () -> Unit,
) {
    Text(stringResource(R.string.pair_sign_in), style = MaterialTheme.typography.titleLarge)
    // Which server we're signing in to, with an escape hatch. Auto-resume
    // (init in the VM) means sign-out lands here directly — without this
    // row there'd be no way to point the app at a different deployment
    // while signed out, since Settings ▸ Forget server needs a session.
    if (!serverUrl.isNullOrEmpty()) {
        Spacer(Modifier.height(4.dp))
        Row(verticalAlignment = Alignment.CenterVertically) {
            Text(
                serverUrl.removePrefix("https://").removePrefix("http://"),
                style = MaterialTheme.typography.bodySmall,
                color = MaterialTheme.colorScheme.onSurfaceVariant,
            )
            TextButton(onClick = onChangeServer) { Text(stringResource(R.string.pair_change_server)) }
        }
    }
    Spacer(Modifier.height(16.dp))
    // "phone" was wrong on a tablet or a Quest headset.
    Button(onClick = onPair) {
        Text(
            stringResource(
                if (tv.onscreen.mobile.BuildConfig.IS_QUEST) R.string.pair_this_headset else R.string.pair_this_device,
            ),
        )
    }
    // SSO bridge — when the server has OIDC or SAML enabled, offer
    // a one-tap Custom Tabs flow. Behind the scenes: request a pair
    // PIN, open the web /pair page in a Custom Tabs window with the
    // PIN pre-filled and auto=1, the user signs in via the IdP in
    // the same browser tab, the web page auto-claims, and the app's
    // poll-loop receives the token pair. No deep-link callback,
    // no token-in-URL leak.
    if (providers?.needsBrowserPairing == true) {
        Spacer(Modifier.height(8.dp))
        Button(onClick = onSsoBridge) {
            val ssoLabel = listOfNotNull(
                providers.oidc?.takeIf { it.enabled }?.display_name,
                providers.saml?.takeIf { it.enabled }?.display_name,
            ).joinToString(" / ").ifEmpty { "SSO" }
            Text(stringResource(R.string.pair_sign_in_with, ssoLabel))
        }
        Spacer(Modifier.height(4.dp))
        Text(
            stringResource(R.string.pair_sso_hint),
            style = MaterialTheme.typography.bodySmall,
            color = MaterialTheme.colorScheme.onSurfaceVariant,
            modifier = Modifier.widthIn(max = 360.dp),
        )
    }
    Spacer(Modifier.height(8.dp))
    Text(stringResource(R.string.pair_or), style = MaterialTheme.typography.bodySmall)
    Spacer(Modifier.height(8.dp))

    // useLdap toggle only renders when the server reports LDAP
    // enabled. Default: local login. Toggling routes the same
    // username/password fields to the LDAP endpoint instead.
    val submit = {
        if (useLdap) onLdapLogin(username, password) else onPasswordLogin(username, password)
    }

    if (providers?.ldapEnabled == true) {
        Row(verticalAlignment = Alignment.CenterVertically) {
            TextButton(onClick = { onUseLdapChange(false) }) {
                Text(
                    stringResource(R.string.pair_local),
                    color = if (!useLdap) MaterialTheme.colorScheme.primary
                        else MaterialTheme.colorScheme.onSurfaceVariant,
                )
            }
            TextButton(onClick = { onUseLdapChange(true) }) {
                Text(
                    providers.ldap?.display_name?.takeIf { it.isNotBlank() } ?: "LDAP",
                    color = if (useLdap) MaterialTheme.colorScheme.primary
                        else MaterialTheme.colorScheme.onSurfaceVariant,
                )
            }
        }
    }

    OutlinedTextField(
        value = username,
        onValueChange = onUsernameChange,
        singleLine = true,
        label = { Text(stringResource(R.string.pair_username)) },
        keyboardOptions = KeyboardOptions(imeAction = ImeAction.Next),
        modifier = Modifier.widthIn(max = 360.dp),
    )
    Spacer(Modifier.height(8.dp))
    OutlinedTextField(
        value = password,
        onValueChange = onPasswordChange,
        singleLine = true,
        label = { Text(stringResource(R.string.pair_password)) },
        visualTransformation = if (passwordVisible) VisualTransformation.None
            else PasswordVisualTransformation(),
        keyboardOptions = KeyboardOptions(
            keyboardType = KeyboardType.Password,
            imeAction = ImeAction.Done,
        ),
        keyboardActions = KeyboardActions(onDone = { submit() }),
        trailingIcon = {
            IconButton(onClick = { onPasswordVisibleChange(!passwordVisible) }) {
                Icon(
                    imageVector = if (passwordVisible) Icons.Filled.Visibility
                        else Icons.Filled.VisibilityOff,
                    contentDescription = stringResource(
                        if (passwordVisible) R.string.pair_hide_password else R.string.pair_show_password,
                    ),
                )
            }
        },
        modifier = Modifier.widthIn(max = 360.dp),
    )
    if (loginError != null) {
        Spacer(Modifier.height(8.dp))
        Text(
            loginError.asString(),
            color = MaterialTheme.colorScheme.error,
            style = MaterialTheme.typography.bodySmall,
            modifier = Modifier.widthIn(max = 360.dp),
        )
    }
    Spacer(Modifier.height(12.dp))
    TextButton(onClick = { submit() }) {
        Text(stringResource(if (useLdap) R.string.pair_sign_in_ldap else R.string.pair_sign_in_password))
    }
}

@Composable
private fun TotpEntry(
    error: UiText?,
    recovery: Boolean,
    onRecoveryChange: (Boolean) -> Unit,
    onSubmit: (String) -> Unit,
    onCancel: () -> Unit,
) {
    // Not saved state: the field also takes a recovery code (see PairScreen).
    var code by remember { mutableStateOf("") }
    Text(stringResource(R.string.pair_totp_title), style = MaterialTheme.typography.titleLarge)
    Spacer(Modifier.height(8.dp))
    Text(
        stringResource(R.string.pair_totp_prompt),
        style = MaterialTheme.typography.bodyMedium,
    )
    Spacer(Modifier.height(16.dp))
    SecondFactorField(
        label = stringResource(R.string.pair_totp_code),
        code = code,
        onCodeChange = { code = it },
        recovery = recovery,
        onDone = { onSubmit(code.trim()) },
        modifier = Modifier.widthIn(max = 360.dp),
    )
    if (error != null) {
        Spacer(Modifier.height(8.dp))
        Text(error.asString(), color = MaterialTheme.colorScheme.error, style = MaterialTheme.typography.bodySmall)
    }
    Spacer(Modifier.height(12.dp))
    TextButton(onClick = { if (code.isNotBlank()) onSubmit(code.trim()) }) {
        Text(stringResource(R.string.pair_totp_verify))
    }
    SecondFactorSwitch(recovery) {
        code = ""
        onRecoveryChange(it)
    }
    TextButton(onClick = onCancel) { Text(stringResource(R.string.back)) }
}

@Composable
private fun WaitingForClaim(code: String, retrying: UiText?, onCancel: () -> Unit) {
    Text(stringResource(R.string.pair_claim_title), style = MaterialTheme.typography.titleLarge)
    Spacer(Modifier.height(16.dp))
    Text(
        code,
        style = MaterialTheme.typography.displayMedium.copy(fontFamily = FontFamily.Monospace),
    )
    Spacer(Modifier.height(8.dp))
    Text(
        stringResource(R.string.pair_claim_hint),
        style = MaterialTheme.typography.bodyMedium,
    )
    if (retrying != null) {
        Spacer(Modifier.height(8.dp))
        Text(retrying.asString(), color = MaterialTheme.colorScheme.error, style = MaterialTheme.typography.bodySmall)
    }
    Spacer(Modifier.height(24.dp))
    TextButton(onClick = onCancel) { Text(stringResource(R.string.cancel)) }
}

