package io.saul.bellion.ui

import android.app.Activity
import android.content.ClipboardManager
import android.content.Context
import android.content.Intent
import android.content.pm.PackageManager
import android.net.Uri
import android.os.SystemClock
import android.provider.Settings
import androidx.activity.compose.rememberLauncherForActivityResult
import androidx.activity.result.contract.ActivityResultContracts
import androidx.compose.foundation.Image
import androidx.compose.foundation.background
import androidx.compose.foundation.clickable
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.imePadding
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.safeDrawingPadding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.layout.widthIn
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.foundation.text.KeyboardActions
import androidx.compose.foundation.text.KeyboardOptions
import androidx.compose.foundation.verticalScroll
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.filled.Add
import androidx.compose.material.icons.filled.Close
import androidx.compose.material.icons.filled.ContentPaste
import androidx.compose.material.icons.filled.Edit
import androidx.compose.material.icons.filled.Lock
import androidx.compose.material.icons.filled.QrCodeScanner
import androidx.compose.material.icons.filled.Login
import androidx.compose.material.icons.filled.Settings
import androidx.compose.material3.AlertDialog
import androidx.compose.material3.CircularProgressIndicator
import androidx.compose.material3.HorizontalDivider
import androidx.compose.material3.Icon
import androidx.compose.material3.IconButton
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.OutlinedTextField
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.runtime.Composable
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateMapOf
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.clip
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.res.painterResource
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.text.input.ImeAction
import androidx.compose.ui.text.input.KeyboardType
import androidx.compose.ui.unit.dp
import io.saul.bellion.AppLog
import io.saul.bellion.Call
import io.saul.bellion.R
import io.saul.bellion.Store
import io.saul.bellion.Updates
import io.saul.blite.core.blitecore.Blitecore
import kotlin.concurrent.thread

@Composable
fun HomeScreen(call: Call, updates: Updates, onSettings: () -> Unit) {
    val ctx = LocalContext.current
    var input by remember { mutableStateOf("") }
    var error by remember { mutableStateOf("") }
    var recent by remember { mutableStateOf(call.store.recent()) }
    val status = remember { mutableStateMapOf<String, String>() }
    var name by remember { mutableStateOf(call.core.name()) }
    var editName by remember { mutableStateOf(false) }
    var scanning by remember { mutableStateOf(false) }
    var askedAt by remember { mutableStateOf(0L) }

    LaunchedEffect(call.phase) {
        recent = call.store.recent()
        for (r in recent) {
            val k = r.server + "|" + r.code
            status[k] = "Checking..."
            thread(name = "probe") {
                val s = Blitecore.probeRoom(r.server, r.code, r.password)
                android.os.Handler(android.os.Looper.getMainLooper()).post {
                    status[k] = when (s) { "ready" -> "Open"; "gone" -> "Ended"; else -> "" }
                }
            }
        }
    }

    fun join() {
        error = ""
        if (input.isBlank()) {
            error = "Paste a share link or enter a room code."
            return
        }
        call.join(input)?.let { error = it }
    }

    // The QR scanner: the camera permission first. A denial without the
    // rationale is "don't ask again" (or a policy): if it came back with no
    // dialog shown, the app's settings are the only way to allow it.
    val askCamera = rememberLauncherForActivityResult(ActivityResultContracts.RequestPermission()) { ok ->
        val ms = SystemClock.elapsedRealtime() - askedAt
        if (ok) {
            AppLog.i(SCAN_TAG, "scan: camera permission granted (asked, $ms ms)")
            scanning = true
            return@rememberLauncherForActivityResult
        }
        val rationale = (ctx as? Activity)?.shouldShowRequestPermissionRationale("android.permission.CAMERA") ?: true
        if (rationale) {
            AppLog.i(SCAN_TAG, "scan: camera permission denied (asked, $ms ms)")
            error = ctx.getString(R.string.scan_permission_denied)
            return@rememberLauncherForActivityResult
        }
        val noDialog = ms < 500
        AppLog.i(SCAN_TAG, "scan: camera permission permanently denied (asked, $ms ms${if (noDialog) ", no dialog: opening the app's settings" else ""})")
        error = ctx.getString(R.string.scan_permission_blocked)
        if (noDialog) {
            try {
                ctx.startActivity(Intent(Settings.ACTION_APPLICATION_DETAILS_SETTINGS, Uri.fromParts("package", ctx.packageName, null)))
            } catch (e: Exception) {
                AppLog.w(SCAN_TAG, "scan: app settings", e)
            }
        }
    }

    fun scan() {
        error = ""
        val granted = ctx.checkSelfPermission("android.permission.CAMERA") == PackageManager.PERMISSION_GRANTED
        AppLog.i(SCAN_TAG, "scan: button tapped (camera permission ${if (granted) "already granted" else "not granted"})")
        if (!ctx.packageManager.hasSystemFeature(PackageManager.FEATURE_CAMERA_ANY)) {
            AppLog.i(SCAN_TAG, "scan: result error: no camera on this device")
            error = ctx.getString(R.string.scan_no_camera)
            return
        }
        if (granted) {
            scanning = true
            return
        }
        askedAt = SystemClock.elapsedRealtime()
        askCamera.launch("android.permission.CAMERA")
    }

    Box(Modifier.fillMaxSize().background(Bc.Bg)) {
        Column(
            Modifier.fillMaxSize().safeDrawingPadding().imePadding().verticalScroll(rememberScrollState())
                .padding(horizontal = 16.dp, vertical = 12.dp),
            verticalArrangement = Arrangement.spacedBy(14.dp),
            horizontalAlignment = Alignment.CenterHorizontally,
        ) {
            Column(Modifier.widthIn(max = 560.dp).fillMaxWidth(), verticalArrangement = Arrangement.spacedBy(14.dp)) {
                Row(verticalAlignment = Alignment.CenterVertically, modifier = Modifier.fillMaxWidth().padding(top = 4.dp)) {
                    Image(painterResource(R.drawable.bellion_logo), null, Modifier.size(40.dp))
                    Spacer(Modifier.size(12.dp))
                    Column(Modifier.weight(1f)) {
                        Text("Bellion Share", style = MaterialTheme.typography.headlineSmall, color = Bc.Text)
                        Text("Watch screens shared with you", style = MaterialTheme.typography.bodySmall, color = Bc.TextDim)
                    }
                    IconButton(onClick = onSettings) { Icon(Icons.Filled.Settings, "Settings", tint = Bc.TextDim) }
                }

                if (call.message.isNotEmpty()) Banner(call.message, Bc.Warning, Bc.WarningBg) { call.message = "" }

                updates.available?.let { r -> UpdateBanner(r, updates) }

                if (name.isBlank()) {
                    BCard {
                        CardTitle("What's your name?", "People in the room see it, with a tag that is yours alone.")
                        NameField(call) { name = it }
                    }
                }

                BCard {
                    CardTitle("Watch someone", "Paste a share link or enter a room code.")
                    OutlinedTextField(
                        input, { input = it; error = "" }, Modifier.fillMaxWidth(),
                        placeholder = { Text("Link or code, e.g. K7PQ-2M4X") },
                        singleLine = true, shape = RoundedCornerShape(8.dp), colors = fieldColors(),
                        keyboardOptions = KeyboardOptions(keyboardType = KeyboardType.Uri, imeAction = ImeAction.Go),
                        keyboardActions = KeyboardActions(onGo = { join() }),
                        trailingIcon = {
                            Row {
                                IconButton(onClick = ::scan) {
                                    Icon(Icons.Filled.QrCodeScanner, stringResource(R.string.scan_qr), tint = Bc.TextDim)
                                }
                                IconButton(onClick = {
                                    val cm = ctx.getSystemService(Context.CLIPBOARD_SERVICE) as ClipboardManager
                                    cm.primaryClip?.getItemAt(0)?.coerceToText(ctx)?.toString()?.let { input = it.trim() }
                                }) { Icon(Icons.Filled.ContentPaste, "Paste", tint = Bc.TextDim) }
                            }
                        },
                    )
                    if (error.isNotEmpty()) Text(error, color = Bc.Danger, style = MaterialTheme.typography.bodySmall)
                    PrimaryButton("Watch", ::join, Modifier.fillMaxWidth(), icon = { Icon(Icons.Filled.Login, null) })
                }

                BCard {
                    CardTitle("Create a room", "Start an end-to-end encrypted room and invite people with a link. They share their screens into it from their computers.")
                    SecondaryButton("Create a room", { call.create() }, Modifier.fillMaxWidth(), icon = { Icon(Icons.Filled.Add, null) })
                }

                if (recent.isNotEmpty()) {
                    BCard(padding = androidx.compose.foundation.layout.PaddingValues(top = 16.dp, bottom = 6.dp)) {
                        Box(Modifier.padding(horizontal = 16.dp)) { CardTitle("Recent rooms") }
                        Column {
                            recent.forEachIndexed { i, r ->
                                if (i > 0) HorizontalDivider(color = Bc.Separator, modifier = Modifier.padding(horizontal = 16.dp))
                                RecentRow(r, status[r.server + "|" + r.code] ?: "", onJoin = { call.rejoin(r) }, onRemove = {
                                    call.store.removeRecent(r.server, r.code)
                                    recent = call.store.recent()
                                })
                            }
                        }
                    }
                }

                Row(
                    Modifier.fillMaxWidth().clip(RoundedCornerShape(12.dp)).clickable { editName = true }.padding(vertical = 8.dp, horizontal = 4.dp),
                    verticalAlignment = Alignment.CenterVertically,
                ) {
                    Avatar(name.ifBlank { "?" }, 32)
                    Spacer(Modifier.size(10.dp))
                    Column(Modifier.weight(1f)) {
                        Text(if (name.isBlank()) "No name yet" else "You're ${call.core.displayName()}", color = Bc.Text, style = MaterialTheme.typography.bodyMedium)
                        Text("on ${Blitecore.serverHost(call.serverOrDefault())}", color = Bc.TextDim, style = MaterialTheme.typography.bodySmall)
                    }
                    Icon(Icons.Filled.Edit, "Change name", tint = Bc.TextDim, modifier = Modifier.size(18.dp))
                }
            }
        }

        if (call.phase == Call.Phase.Joining) {
            Box(Modifier.fillMaxSize().background(Bc.Bg.copy(alpha = 0.85f)), contentAlignment = Alignment.Center) {
                BCard(Modifier.padding(32.dp)) {
                    Row(verticalAlignment = Alignment.CenterVertically) {
                        CircularProgressIndicator(Modifier.size(22.dp), color = Bc.Accent, strokeWidth = 2.5.dp)
                        Spacer(Modifier.size(14.dp))
                        Text(call.joiningWhat, color = Bc.Text, style = MaterialTheme.typography.bodyLarge)
                    }
                    TextButton(onClick = { call.leave("cancelled") }, modifier = Modifier.align(Alignment.End)) { Text("Cancel", color = Bc.TextDim) }
                }
            }
        }

        if (scanning) {
            ScanScreen(
                call,
                onLink = { link ->
                    scanning = false
                    input = link.trim()
                    join()
                },
                onCancel = { scanning = false },
            )
        }
    }

    if (editName) {
        AlertDialog(
            onDismissRequest = { editName = false },
            containerColor = Bc.Elevated,
            title = { Text("Your name") },
            text = {
                Column(verticalArrangement = Arrangement.spacedBy(8.dp)) {
                    Text("People in the room see it as name#${call.core.tag()}: the tag is this phone's own.", color = Bc.TextDim, style = MaterialTheme.typography.bodyMedium)
                    NameField(call) { name = it; editName = false }
                }
            },
            confirmButton = {},
            dismissButton = { TextButton(onClick = { editName = false }) { Text("Close") } },
        )
    }
}

private const val SCAN_TAG = "BellionScan"

/** A newer build on bellion.app (not for Play installs): download or dismiss. */
@Composable
private fun UpdateBanner(r: io.saul.bellion.UpdatePolicy.Release, updates: Updates) {
    LaunchedEffect(r.versionCode) { updates.shown(r) }
    Row(
        Modifier.fillMaxWidth().clip(RoundedCornerShape(10.dp)).background(Bc.AccentFill).padding(start = 14.dp, end = 4.dp, top = 4.dp, bottom = 4.dp),
        verticalAlignment = Alignment.CenterVertically,
    ) {
        Text(
            stringResource(R.string.update_available, r.versionName, r.versionCode), color = Bc.Text,
            style = MaterialTheme.typography.bodyMedium, modifier = Modifier.weight(1f).padding(vertical = 6.dp),
        )
        TextButton(onClick = { updates.download(r) }) { Text(stringResource(R.string.update_download), color = Bc.Accent) }
        IconButton(onClick = { updates.dismiss(r) }) {
            Icon(Icons.Filled.Close, stringResource(R.string.update_dismiss), tint = Bc.TextDim, modifier = Modifier.size(18.dp))
        }
    }
}

@Composable
fun NameField(call: Call, onSaved: (String) -> Unit) {
    var v by remember { mutableStateOf(call.core.name()) }
    var err by remember { mutableStateOf("") }
    fun save() {
        try {
            val kept = call.core.setName(v)
            if (kept.isBlank()) err = "Enter a name." else onSaved(kept)
        } catch (e: Exception) {
            err = e.message ?: "Couldn't save it."
        }
    }
    Row(verticalAlignment = Alignment.CenterVertically, horizontalArrangement = Arrangement.spacedBy(8.dp)) {
        OutlinedTextField(v, { v = it; err = "" }, Modifier.weight(1f), singleLine = true, placeholder = { Text("Your name") },
            shape = RoundedCornerShape(8.dp), colors = fieldColors(),
            keyboardOptions = KeyboardOptions(imeAction = ImeAction.Done), keyboardActions = KeyboardActions(onDone = { save() }))
        PrimaryButton("Save", ::save)
    }
    if (err.isNotEmpty()) Text(err, color = Bc.Danger, style = MaterialTheme.typography.bodySmall)
}

@Composable
private fun RecentRow(r: Store.Recent, status: String, onJoin: () -> Unit, onRemove: () -> Unit) {
    Row(
        Modifier.fillMaxWidth().clickable(enabled = status != "Ended", onClick = onJoin).padding(start = 16.dp, end = 4.dp, top = 6.dp, bottom = 6.dp),
        verticalAlignment = Alignment.CenterVertically,
    ) {
        Icon(Icons.Filled.Lock, null, tint = Bc.TextDim, modifier = Modifier.size(16.dp))
        Spacer(Modifier.size(12.dp))
        Column(Modifier.weight(1f)) {
            Text(Blitecore.displayCode(r.code), color = if (status == "Ended") Bc.TextDisabled else Bc.Text, style = MaterialTheme.typography.bodyLarge)
            Text(
                listOfNotNull(Blitecore.serverHost(r.server), if (r.created) "created here" else null, status.ifBlank { null }).joinToString("  ·  "),
                color = when (status) { "Open" -> Bc.Success; "Ended" -> Bc.TextDisabled; else -> Bc.TextDim },
                style = MaterialTheme.typography.bodySmall,
            )
        }
        IconButton(onClick = onRemove) { Icon(Icons.Filled.Close, "Remove", tint = Bc.TextDim, modifier = Modifier.size(18.dp)) }
    }
}

@Composable
fun Banner(text: String, fg: androidx.compose.ui.graphics.Color, bg: androidx.compose.ui.graphics.Color, onClose: (() -> Unit)? = null) {
    Row(
        Modifier.fillMaxWidth().clip(RoundedCornerShape(10.dp)).background(bg).padding(start = 14.dp, end = 4.dp, top = 6.dp, bottom = 6.dp),
        verticalAlignment = Alignment.CenterVertically,
    ) {
        Text(text, color = fg, style = MaterialTheme.typography.bodyMedium, modifier = Modifier.weight(1f).padding(vertical = 6.dp))
        if (onClose != null) IconButton(onClick = onClose) { Icon(Icons.Filled.Close, "Dismiss", tint = fg, modifier = Modifier.size(18.dp)) }
    }
}
