package io.saul.bellion

import android.app.ActivityManager
import android.app.ApplicationExitInfo
import android.content.Context
import android.os.Build
import android.os.Process
import android.util.Log
import java.io.File
import java.text.SimpleDateFormat
import java.util.Date
import java.util.Locale

/**
 * Crashes become crash files (crash-<kind>-<time>-<pid>.txt in the log
 * dir), which the core sends as kind "crash" on the next start, as the
 * desktop does with its crash logs:
 * - Kotlin: an uncaught exception, written as the app dies.
 * - The system's record of how earlier runs ended (ApplicationExitInfo):
 *   ANRs with their thread dump, native crashes, and other abnormal exits.
 *   Go's own crashes are in the core's log (fd 2) and reported from there.
 */
object Crashes {
    private const val TAG = "BellionCrash"
    private val stamp = SimpleDateFormat("yyyyMMdd-HHmmss.SSS", Locale.US)

    fun install(logDir: File) {
        val previous = Thread.getDefaultUncaughtExceptionHandler()
        Thread.setDefaultUncaughtExceptionHandler { thread, e ->
            try {
                val text = "Uncaught ${e.javaClass.name} in thread \"${thread.name}\": ${e.message}\n\n" +
                    Log.getStackTraceString(e) + "\n" + describeApp()
                write(logDir, "java", text)
                AppLog.e(TAG, "uncaught exception in ${thread.name}", e)
                io.saul.blite.core.blitecore.Blitecore.flushLogs()
            } catch (_: Throwable) {
            }
            previous?.uncaughtException(thread, e)
        }
    }

    /** Writes a crash file directly (no JNI: this may run as the app dies). */
    fun write(logDir: File, kind: String, text: String) {
        File(logDir, "crash-$kind-${stamp.format(Date())}-${Process.myPid()}.txt").writeText(text)
    }

    /**
     * Logs how earlier runs ended and saves the abnormal ends not seen
     * before as crash files. Java crashes are left out (the handler above
     * wrote them), as are Go's (exit status 2: the core's log has them).
     */
    fun collectExitReasons(ctx: Context, logDir: File) {
        val am = ctx.getSystemService(ActivityManager::class.java) ?: return
        val prefs = ctx.getSharedPreferences("crashes", Context.MODE_PRIVATE)
        val seen = prefs.getLong("exitSeen", 0L)
        val infos = try {
            am.getHistoricalProcessExitReasons(ctx.packageName, 0, 16)
        } catch (e: Exception) {
            AppLog.w(TAG, "exit reasons", e)
            return
        }
        var newest = seen
        for (x in infos.sortedBy { it.timestamp }) {
            if (x.timestamp <= seen) continue
            newest = maxOf(newest, x.timestamp)
            val what = "${reasonName(x.reason)} at ${Date(x.timestamp)}, status ${x.status}, " +
                "importance ${x.importance}, pss ${x.pss / 1024} MB, rss ${x.rss / 1024} MB: ${x.description ?: ""}"
            AppLog.i(TAG, "an earlier run ended: $what")
            val report = when (x.reason) {
                ApplicationExitInfo.REASON_ANR, ApplicationExitInfo.REASON_CRASH_NATIVE,
                ApplicationExitInfo.REASON_INITIALIZATION_FAILURE, ApplicationExitInfo.REASON_EXCESSIVE_RESOURCE_USAGE,
                ApplicationExitInfo.REASON_DEPENDENCY_DIED -> true
                ApplicationExitInfo.REASON_EXIT_SELF -> x.status != 0 && x.status != 2
                else -> false
            }
            if (!report) continue
            val sb = StringBuilder("${reasonName(x.reason)}: ${x.description ?: ""}\n\n$what\n")
            try {
                x.traceInputStream?.use { s ->
                    if (x.reason == ApplicationExitInfo.REASON_ANR) {
                        val b = s.readNBytes(384 * 1024)
                        sb.append("\nTrace:\n").append(String(b))
                    } else {
                        // A native crash's trace is a tombstone protobuf: its readable strings.
                        val b = s.readNBytes(512 * 1024)
                        sb.append("\nTombstone (${b.size} bytes), strings:\n").append(strings(b))
                    }
                }
            } catch (e: Exception) {
                sb.append("\n(no trace: $e)\n")
            }
            sb.append("\n").append(describeApp())
            try {
                write(logDir, if (x.reason == ApplicationExitInfo.REASON_ANR) "anr" else "exit", sb.toString())
            } catch (e: Exception) {
                AppLog.w(TAG, "crash file", e)
            }
        }
        prefs.edit().putLong("exitSeen", newest).apply()
    }

    private fun strings(b: ByteArray): String {
        val out = StringBuilder()
        var cur = StringBuilder()
        for (x in b) {
            val c = x.toInt() and 0xff
            if (c in 0x20..0x7e || c == '\n'.code) {
                cur.append(c.toChar())
            } else {
                if (cur.length >= 6) out.append(cur).append('\n')
                cur = StringBuilder()
            }
            if (out.length > 200_000) break
        }
        if (cur.length >= 6) out.append(cur)
        return out.toString()
    }

    fun reasonName(r: Int): String = when (r) {
        ApplicationExitInfo.REASON_ANR -> "ANR"
        ApplicationExitInfo.REASON_CRASH -> "crash (Java)"
        ApplicationExitInfo.REASON_CRASH_NATIVE -> "native crash"
        ApplicationExitInfo.REASON_DEPENDENCY_DIED -> "dependency died"
        ApplicationExitInfo.REASON_EXCESSIVE_RESOURCE_USAGE -> "excessive resource use"
        ApplicationExitInfo.REASON_EXIT_SELF -> "exited by itself"
        ApplicationExitInfo.REASON_INITIALIZATION_FAILURE -> "initialization failure"
        ApplicationExitInfo.REASON_LOW_MEMORY -> "killed for low memory"
        ApplicationExitInfo.REASON_OTHER -> "other"
        ApplicationExitInfo.REASON_PERMISSION_CHANGE -> "permission change"
        ApplicationExitInfo.REASON_SIGNALED -> "signaled"
        ApplicationExitInfo.REASON_USER_REQUESTED -> "user requested (force stop or swipe)"
        ApplicationExitInfo.REASON_USER_STOPPED -> "user stopped"
        ApplicationExitInfo.REASON_FREEZER -> "freezer"
        ApplicationExitInfo.REASON_PACKAGE_STATE_CHANGE -> "package state change"
        ApplicationExitInfo.REASON_PACKAGE_UPDATED -> "package updated"
        else -> "reason $r"
    }

    private fun describeApp() =
        "App ${BuildConfig.VERSION_NAME} (${BuildConfig.VERSION_CODE}) ${BuildConfig.APPLICATION_ID}, " +
            "Android ${Build.VERSION.RELEASE} (API ${Build.VERSION.SDK_INT}), ${Build.MANUFACTURER} ${Build.MODEL}\n"
}
