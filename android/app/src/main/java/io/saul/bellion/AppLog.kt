package io.saul.bellion

import android.util.Log
import io.saul.blite.core.blitecore.Blitecore

/**
 * The app's log: every line goes to logcat and into the Go core's log (the
 * desktop's format, rotated files in files/logs), which Send logs uploads.
 * Lines from before the core's log started are kept and written once it
 * has.
 */
object AppLog {
    @Volatile private var started = false
    private val early = ArrayList<Triple<Int, String, String>>()

    fun start(dir: String) {
        try {
            Blitecore.startLogging(dir)
        } catch (e: Exception) {
            Log.e("Bellion", "core log", e)
            return
        }
        synchronized(early) {
            started = true
            for ((l, t, m) in early) Blitecore.log(l.toLong(), t, m)
            early.clear()
        }
    }

    fun d(tag: String, msg: String) = write(Log.DEBUG, tag, msg, null)
    fun i(tag: String, msg: String) = write(Log.INFO, tag, msg, null)
    fun w(tag: String, msg: String, t: Throwable? = null) = write(Log.WARN, tag, msg, t)
    fun e(tag: String, msg: String, t: Throwable? = null) = write(Log.ERROR, tag, msg, t)

    private fun write(level: Int, tag: String, msg: String, t: Throwable?) {
        val full = if (t == null) msg else "$msg: ${Log.getStackTraceString(t).trimEnd()}"
        Log.println(level, tag, full)
        if (!started) {
            synchronized(early) {
                if (!started) {
                    if (early.size < 500) early.add(Triple(level, tag, full))
                    return
                }
            }
        }
        try {
            Blitecore.log(level.toLong(), tag, full)
        } catch (_: Throwable) {
        }
    }
}
