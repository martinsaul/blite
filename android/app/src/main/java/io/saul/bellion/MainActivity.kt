package io.saul.bellion

import android.app.PictureInPictureParams
import android.content.Intent
import android.content.pm.PackageManager
import android.content.res.Configuration
import android.os.Build
import android.os.Bundle
import android.util.Rational
import android.view.WindowManager
import androidx.activity.ComponentActivity
import androidx.activity.compose.BackHandler
import androidx.activity.compose.setContent
import androidx.activity.enableEdgeToEdge
import androidx.activity.result.contract.ActivityResultContracts
import androidx.compose.material3.AlertDialog
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.setValue
import io.saul.bellion.ui.Bc
import io.saul.bellion.ui.BellionTheme
import io.saul.bellion.ui.CallScreen
import io.saul.bellion.ui.HomeScreen
import io.saul.bellion.ui.SettingsScreen

class MainActivity : ComponentActivity() {
    private val app get() = application as BellionApp
    private val call get() = app.call
    private var pip by mutableStateOf(false)
    private val notifications = registerForActivityResult(ActivityResultContracts.RequestPermission()) { ok ->
        AppLog.i(TAG, "notification permission ${if (ok) "granted" else "denied"}")
    }

    override fun onCreate(savedInstanceState: Bundle?) {
        enableEdgeToEdge()
        super.onCreate(savedInstanceState)
        AppLog.i(TAG, "activity created (${if (savedInstanceState == null) "new" else "restored"})")
        setContent {
            BellionTheme {
                var settings by remember { mutableStateOf(false) }
                var confirmLeave by remember { mutableStateOf(false) }
                val inCall = call.phase == Call.Phase.InCall
                LaunchedEffect(inCall) {
                    if (inCall) {
                        window.addFlags(WindowManager.LayoutParams.FLAG_KEEP_SCREEN_ON)
                        settings = false
                        askNotifications()
                    } else {
                        window.clearFlags(WindowManager.LayoutParams.FLAG_KEEP_SCREEN_ON)
                    }
                    updatePip()
                }
                LaunchedEffect(call.focus, call.sizes[call.focus]) { updatePip() }
                when {
                    inCall -> {
                        BackHandler(enabled = !pip) { confirmLeave = true }
                        CallScreen(call, pip, onLeave = { call.leave("leave button") })
                    }
                    settings -> SettingsScreen(call) { settings = false }
                    else -> HomeScreen(call, app.updates, onSettings = { settings = true })
                }
                if (confirmLeave) {
                    AlertDialog(
                        onDismissRequest = { confirmLeave = false }, containerColor = Bc.Elevated,
                        title = { Text("Leave the room?") },
                        text = { Text("You can also keep listening: the call goes on in the background.", color = Bc.TextDim) },
                        confirmButton = { TextButton(onClick = { confirmLeave = false; call.leave("back") }) { Text("Leave", color = Bc.Danger) } },
                        dismissButton = {
                            TextButton(onClick = { confirmLeave = false; moveTaskToBack(true) }) { Text("Keep listening") }
                        },
                    )
                }
            }
        }
        handleIntent(intent)
    }

    override fun onNewIntent(intent: Intent) {
        super.onNewIntent(intent)
        handleIntent(intent)
    }

    /**
     * VIEW intents (https://bellion.app/j/..., bshare://join/..., blite://)
     * join. For tests over adb: extras server, name, link, create, showStats,
     * softwareDecoder.
     */
    private fun handleIntent(i: Intent?) {
        if (i == null) return
        val x = i.extras
        x?.getString("server")?.let { call.store.server = it; AppLog.i(TAG, "server from intent: $it") }
        x?.getString("name")?.let { call.core.setName(it) }
        if (x?.containsKey("showStats") == true) call.store.showStats = x.getBoolean("showStats")
        if (x?.containsKey("softwareDecoder") == true) call.store.softwareDecoder = x.getBoolean("softwareDecoder")
        val link = i.dataString ?: x?.getString("link")
        when {
            link != null && (i.action == Intent.ACTION_VIEW || x?.containsKey("link") == true) -> {
                AppLog.i(TAG, "link opened (${i.action})")
                i.data = null
                i.removeExtra("link")
                call.join(link)?.let { call.message = it }
            }
            x?.getBoolean("create") == true -> {
                i.removeExtra("create")
                call.create()
            }
        }
    }

    private fun askNotifications() {
        if (Build.VERSION.SDK_INT >= 33 && checkSelfPermission("android.permission.POST_NOTIFICATIONS") != PackageManager.PERMISSION_GRANTED) {
            notifications.launch("android.permission.POST_NOTIFICATIONS")
        }
    }

    // Picture-in-picture: the focused stream, when leaving the app mid-call.

    private fun pipParams(): PictureInPictureParams? {
        val f = call.focus ?: return null
        if (call.phase != Call.Phase.InCall) return null
        val (w, h) = call.sizes[f] ?: (16 to 9)
        val r = (w.toFloat() / maxOf(1, h)).coerceIn(1 / 2.3f, 2.3f)
        val b = PictureInPictureParams.Builder().setAspectRatio(Rational((r * 1000).toInt(), 1000))
        if (Build.VERSION.SDK_INT >= 31) b.setAutoEnterEnabled(true).setSeamlessResizeEnabled(true)
        return b.build()
    }

    private fun updatePip() {
        if (!packageManager.hasSystemFeature(PackageManager.FEATURE_PICTURE_IN_PICTURE)) return
        val p = pipParams()
        try {
            setPictureInPictureParams(p ?: PictureInPictureParams.Builder().apply {
                if (Build.VERSION.SDK_INT >= 31) setAutoEnterEnabled(false)
            }.build())
        } catch (e: Exception) {
            AppLog.w(TAG, "pip params", e)
        }
    }

    override fun onUserLeaveHint() {
        super.onUserLeaveHint()
        if (Build.VERSION.SDK_INT < 31) pipParams()?.let {
            try {
                enterPictureInPictureMode(it)
            } catch (e: Exception) {
                AppLog.w(TAG, "pip", e)
            }
        }
    }

    override fun onPictureInPictureModeChanged(inPip: Boolean, newConfig: Configuration) {
        super.onPictureInPictureModeChanged(inPip, newConfig)
        AppLog.i(TAG, "picture-in-picture ${if (inPip) "on" else "off"}")
        pip = inPip
        if (lifecycle.currentState.isAtLeast(androidx.lifecycle.Lifecycle.State.STARTED)) {
            call.changeAppState(if (inPip) Call.AppState.PiP else Call.AppState.Foreground)
        }
    }

    override fun onConfigurationChanged(newConfig: Configuration) {
        super.onConfigurationChanged(newConfig)
        AppLog.i(TAG, "configuration: ${if (newConfig.orientation == Configuration.ORIENTATION_LANDSCAPE) "landscape" else "portrait"} " +
            "${newConfig.screenWidthDp}x${newConfig.screenHeightDp} dp")
    }

    override fun onDestroy() {
        AppLog.i(TAG, "activity destroyed (finishing $isFinishing)")
        super.onDestroy()
    }

    companion object {
        private const val TAG = "BellionUI"
    }
}
