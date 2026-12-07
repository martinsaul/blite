package io.saul.bellion.ui

import android.content.ClipData
import android.content.ClipboardManager
import android.content.Context
import android.os.Build
import android.os.Handler
import android.os.Looper
import androidx.activity.compose.BackHandler
import androidx.compose.foundation.background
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
import androidx.compose.foundation.verticalScroll
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.filled.ArrowBack
import androidx.compose.material.icons.filled.BugReport
import androidx.compose.material.icons.filled.ContentCopy
import androidx.compose.material.icons.filled.Send
import androidx.compose.material3.AlertDialog
import androidx.compose.material3.CircularProgressIndicator
import androidx.compose.material3.Icon
import androidx.compose.material3.IconButton
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.OutlinedTextField
import androidx.compose.material3.Switch
import androidx.compose.material3.SwitchDefaults
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.runtime.Composable
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.text.font.FontFamily
import androidx.compose.ui.unit.dp
import io.saul.bellion.AppLog
import io.saul.bellion.BuildConfig
import io.saul.bellion.Call
import io.saul.blite.core.blitecore.Blitecore
import org.json.JSONObject
import kotlin.concurrent.thread

@Composable
fun SettingsScreen(call: Call, onBack: () -> Unit) {
    BackHandler(onBack = onBack)
    val ctx = LocalContext.current
    var server by remember { mutableStateOf(call.store.server) }
    var serverMsg by remember { mutableStateOf("") }
    var stats by remember { mutableStateOf(call.store.showStats) }
    var software by remember { mutableStateOf(call.store.softwareDecoder) }
    var note by remember { mutableStateOf("") }
    var sending by remember { mutableStateOf(false) }
    var result by remember { mutableStateOf<Pair<String, String>?>(null) }
    var crashAsk by remember { mutableStateOf(false) }

    fun sendLogs() {
        sending = true
        val n = note
        thread(name = "send-logs") {
            val res = try {
                val r = JSONObject(call.core.sendReport(call.serverOrDefault(), "user", n))
                // The core's clock is UTC on Android: the time from its timestamp, in ours.
                val sent = java.text.DateFormat.getTimeInstance(java.text.DateFormat.SHORT).format(java.util.Date(r.optLong("at")))
                call.store.lastReport = "sent $sent"
                "Logs sent" to "Thanks. Your logs were sent at $sent and will help us find the problem."
            } catch (e: Exception) {
                AppLog.w("BellionSettings", "send logs: ${e.message}")
                "Couldn't send your logs" to "${e.message}\n\nCheck your connection and try again."
            }
            Handler(Looper.getMainLooper()).post {
                sending = false
                result = res
                if (res.first == "Logs sent") note = ""
            }
        }
    }

    Box(Modifier.fillMaxSize().background(Bc.Bg)) {
        Column(Modifier.fillMaxSize().safeDrawingPadding().imePadding()) {
            Row(Modifier.fillMaxWidth().padding(4.dp), verticalAlignment = Alignment.CenterVertically) {
                IconButton(onClick = onBack) { Icon(Icons.Filled.ArrowBack, "Back", tint = Bc.Text) }
                Text("Settings", color = Bc.Text, style = MaterialTheme.typography.titleLarge)
            }
            Column(
                Modifier.fillMaxSize().verticalScroll(rememberScrollState()).padding(horizontal = 16.dp).padding(bottom = 24.dp),
                horizontalAlignment = Alignment.CenterHorizontally,
            ) {
                Column(Modifier.widthIn(max = 560.dp).fillMaxWidth(), verticalArrangement = Arrangement.spacedBy(12.dp)) {
                    Section("You")
                    BCard {
                        CardTitle("Name", "People see you as ${call.core.displayName()}.")
                        NameField(call) {}
                        Row(verticalAlignment = Alignment.CenterVertically) {
                            Column(Modifier.weight(1f)) {
                                Text("Your identity key", color = Bc.TextDim, style = MaterialTheme.typography.labelMedium)
                                Text(call.core.publicKey(), color = Bc.Text, style = MaterialTheme.typography.bodySmall.copy(fontFamily = FontFamily.Monospace), maxLines = 2)
                            }
                            IconButton(onClick = {
                                (ctx.getSystemService(Context.CLIPBOARD_SERVICE) as ClipboardManager)
                                    .setPrimaryClip(ClipData.newPlainText("Bellion identity key", call.core.publicKey()))
                            }) { Icon(Icons.Filled.ContentCopy, "Copy key", tint = Bc.TextDim) }
                        }
                        Text("A hosted room's operator can list this key to make you its owner while you're in it.", color = Bc.TextDim, style = MaterialTheme.typography.bodySmall)
                    }

                    Section("Server")
                    BCard {
                        CardTitle("Signaling server", "Rooms, room codes and links are on this server. Links name their own.")
                        OutlinedTextField(server, { server = it; serverMsg = "" }, Modifier.fillMaxWidth(), singleLine = true,
                            placeholder = { Text("bellion.app") }, shape = RoundedCornerShape(8.dp), colors = fieldColors())
                        Row(horizontalArrangement = Arrangement.spacedBy(8.dp), verticalAlignment = Alignment.CenterVertically) {
                            PrimaryButton("Save", {
                                if (server.isBlank()) {
                                    call.store.server = ""
                                    serverMsg = "Using ${Blitecore.serverHost(Blitecore.DefaultServer)}."
                                } else try {
                                    val n = Blitecore.normalizeServer(server.trim())
                                    call.store.server = n
                                    server = n
                                    serverMsg = "Saved."
                                    AppLog.i("BellionSettings", "server $n")
                                } catch (e: Exception) {
                                    serverMsg = "Not a server address: ${e.message}"
                                }
                            })
                            SecondaryButton("Default", { server = ""; call.store.server = ""; serverMsg = "Using ${Blitecore.serverHost(Blitecore.DefaultServer)}." })
                        }
                        if (serverMsg.isNotEmpty()) Text(serverMsg, color = Bc.TextDim, style = MaterialTheme.typography.bodySmall)
                    }

                    Section("Help us fix problems")
                    BCard {
                        CardTitle("Send logs to the developers", "Sends this phone's recent logs and call measurements to the server, for the developers to look into what went wrong.")
                        OutlinedTextField(note, { note = it }, Modifier.fillMaxWidth(), minLines = 2, maxLines = 5,
                            label = { Text("Also include a note (optional)") }, placeholder = { Text("What happened, and when?") },
                            shape = RoundedCornerShape(8.dp), colors = fieldColors())
                        Row(verticalAlignment = Alignment.CenterVertically) {
                            PrimaryButton(if (sending) "Sending..." else "Send logs", ::sendLogs, enabled = !sending, icon = {
                                if (sending) CircularProgressIndicator(Modifier.size(16.dp), color = Bc.Text, strokeWidth = 2.dp) else Icon(Icons.Filled.Send, null)
                            })
                            Spacer(Modifier.size(12.dp))
                            if (call.store.lastReport.isNotEmpty()) Text("Last: ${call.store.lastReport}", color = Bc.TextDim, style = MaterialTheme.typography.bodySmall)
                        }
                    }
                    BCard {
                        CardTitle("What the app records")
                        Text(
                            "To find problems, the app keeps on this phone, for a week:\n" +
                                "• a log of what it did: rooms joined, connections, decoders, errors (no passwords or keys)\n" +
                                "• each second of a call: frames received, decoded and shown, freezes, lost packets, round-trip time, " +
                                "bitrate, the network type and signal, battery, temperature, CPU and memory\n" +
                                "• a description of the phone: model, Android version, screen, video decoders\n" +
                                "• crash reports: what the app was doing when it crashed or froze\n\n" +
                                "Nothing leaves the phone unless you send logs, except crash reports, which go to the server on the next start. " +
                                "Outside Google Play, the app also asks bellion.app every few hours whether there is a newer version. " +
                                "Video and sound are never recorded.",
                            color = Bc.TextDim, style = MaterialTheme.typography.bodySmall,
                        )
                        Row(verticalAlignment = Alignment.CenterVertically) {
                            Column(Modifier.weight(1f)) {
                                Text("Use the software video decoder", color = Bc.Text, style = MaterialTheme.typography.bodyMedium)
                                Text("Try it if video freezes or shows garbage. Uses more battery. From the next stream on.", color = Bc.TextDim, style = MaterialTheme.typography.bodySmall)
                            }
                            Switch(software, { software = it; call.store.softwareDecoder = it; AppLog.i("BellionSettings", "software decoder $it") },
                                colors = SwitchDefaults.colors(checkedTrackColor = Bc.Accent, uncheckedTrackColor = Bc.Button, uncheckedBorderColor = Bc.CardBorder))
                        }
                        Row(verticalAlignment = Alignment.CenterVertically) {
                            Text("Show stream stats in calls", color = Bc.Text, style = MaterialTheme.typography.bodyMedium, modifier = Modifier.weight(1f))
                            Switch(stats, { stats = it; call.store.showStats = it },
                                colors = SwitchDefaults.colors(checkedTrackColor = Bc.Accent, uncheckedTrackColor = Bc.Button, uncheckedBorderColor = Bc.CardBorder))
                        }
                    }

                    Section("About")
                    BCard {
                        CardTitle("Bellion Share for Android")
                        val about = listOf(
                            "Version" to "${BuildConfig.VERSION_NAME} (${BuildConfig.VERSION_CODE})",
                            "Core" to Blitecore.coreVersion(),
                            "Protocol build" to Blitecore.build().toString(),
                            "App ID" to BuildConfig.APPLICATION_ID,
                            "Android" to "${Build.VERSION.RELEASE} (API ${Build.VERSION.SDK_INT}), patch ${Build.VERSION.SECURITY_PATCH}",
                            "Device" to "${Build.MANUFACTURER} ${Build.MODEL}",
                            "Identity tag" to "#${call.core.tag()}",
                        )
                        for ((k, v) in about) {
                            Row {
                                Text(k, color = Bc.TextDim, style = MaterialTheme.typography.bodySmall, modifier = Modifier.widthIn(min = 110.dp))
                                Text(v, color = Bc.Text, style = MaterialTheme.typography.bodySmall)
                            }
                        }
                        TextButton(onClick = { crashAsk = true }) {
                            Icon(Icons.Filled.BugReport, null, tint = Bc.TextDim, modifier = Modifier.size(16.dp))
                            Spacer(Modifier.size(6.dp))
                            Text("Test a crash report", color = Bc.TextDim)
                        }
                    }
                }
            }
        }
    }

    result?.let { (title, body) ->
        AlertDialog(
            onDismissRequest = { result = null }, containerColor = Bc.Elevated,
            title = { Text(title) }, text = { Text(body, color = Bc.TextDim) },
            confirmButton = { TextButton(onClick = { result = null }) { Text("OK") } },
        )
    }
    if (crashAsk) {
        AlertDialog(
            onDismissRequest = { crashAsk = false }, containerColor = Bc.Elevated,
            title = { Text("Crash the app?") },
            text = { Text("The app closes at once, as in a real crash. When you open it again, it sends the crash report to the server.", color = Bc.TextDim) },
            confirmButton = {
                TextButton(onClick = {
                    AppLog.w("BellionSettings", "crashing on purpose (test a crash report)")
                    throw IllegalStateException("Test crash from Settings (on purpose)")
                }) { Text("Crash it", color = Bc.Danger) }
            },
            dismissButton = { TextButton(onClick = { crashAsk = false }) { Text("Cancel") } },
        )
    }
}
