package io.saul.bellion

import android.app.Activity
import android.app.Application
import android.os.Build
import android.os.Bundle
import android.os.Process
import java.io.File
import kotlin.concurrent.thread

/**
 * Starts the log (the core's, so Kotlin and Go lines are one log), the
 * crash handlers, the call and, in the background, the startup system
 * record and the reports of earlier crashes.
 */
class BellionApp : Application() {
    lateinit var call: Call
        private set
    lateinit var store: Store
        private set
    lateinit var updates: Updates
        private set
    lateinit var logDir: File
        private set
    private var started = 0
    private var startChecked = false

    override fun onCreate() {
        super.onCreate()
        logDir = File(filesDir, "logs").apply { mkdirs() }
        AppLog.start(logDir.absolutePath)
        Crashes.install(logDir)
        AppLog.i(TAG, "start ${BuildConfig.VERSION_NAME} (${BuildConfig.VERSION_CODE}) pid ${Process.myPid()} on " +
            "${Build.MANUFACTURER} ${Build.MODEL}, Android ${Build.VERSION.RELEASE} (API ${Build.VERSION.SDK_INT})")
        store = Store(this)
        call = Call(this, store)
        call.start()
        updates = Updates(this, store)
        AppLog.i(TAG, "installed by ${updates.installer ?: "none (adb or a file)"}")
        registerActivityLifecycleCallbacks(lifecycle)
        thread(name = "startup") {
            try {
                if (Build.VERSION.SDK_INT >= 30) Crashes.collectExitReasons(this, logDir)
                call.core.setSystemInfo(SystemInfo.text(this))
                val n = call.core.sendCrashReports(call.serverOrDefault())
                if (n > 0) AppLog.i(TAG, "sent $n crash reports")
            } catch (e: Exception) {
                AppLog.w(TAG, "startup reports: ${e.message}")
            }
        }
    }

    /** Foreground or background, for the layer policy and the metrics. */
    private val lifecycle = object : ActivityLifecycleCallbacks {
        override fun onActivityStarted(a: Activity) {
            if (started++ == 0) {
                call.changeAppState(if (a.isInPictureInPictureMode) Call.AppState.PiP else Call.AppState.Foreground)
                updates.maybeCheck(if (startChecked) "foreground" else "start")
                startChecked = true
            }
        }

        override fun onActivityStopped(a: Activity) {
            if (--started == 0) call.changeAppState(Call.AppState.Background)
        }

        override fun onActivityCreated(a: Activity, b: Bundle?) {}
        override fun onActivityResumed(a: Activity) {}
        override fun onActivityPaused(a: Activity) {}
        override fun onActivitySaveInstanceState(a: Activity, b: Bundle) {}
        override fun onActivityDestroyed(a: Activity) {}
    }

    companion object {
        private const val TAG = "Bellion"
    }
}
