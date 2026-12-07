package io.saul.bellion

import android.content.Context
import android.content.Intent
import android.content.pm.PackageManager
import android.net.Uri
import android.os.Build
import android.os.Handler
import android.os.Looper
import android.os.SystemClock
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.setValue
import org.json.JSONObject
import java.net.HttpURLConnection
import java.net.URL
import java.security.MessageDigest
import kotlin.concurrent.thread

/**
 * What the update check decides, pure (no Android) for the unit tests.
 * Android has no in-app updater: bellion.app publishes the newest build's manifest
 * and Home offers a download; Play installs get their updates from Play.
 */
object UpdatePolicy {
    const val URL = "https://bellion.app/download/android.json"
    const val PLAY = "com.android.vending"
    const val INTERVAL_MS = 6 * 3600 * 1000L

    data class Release(
        val versionName: String, val versionCode: Int, val build: Int, val size: Long,
        val sha256: String, val certSha256: String, val url: String, val released: String, val minAndroid: Int,
    )

    /** A check is due: none yet, 6 h since the last, or the clock went back. */
    fun due(lastCheckAt: Long, now: Long): Boolean = lastCheckAt <= 0 || now - lastCheckAt >= INTERVAL_MS || now < lastCheckAt

    /**
     * Why the release isn't offered, or null to offer it: newer than ours,
     * not a Play install, this Android new enough, an https download, and
     * not dismissed already.
     */
    fun whyNot(r: Release, ourCode: Int, installer: String?, sdk: Int, dismissedCode: Int): String? = when {
        r.versionCode <= ourCode -> "not newer (vc${r.versionCode}, ours vc$ourCode)"
        installer == PLAY -> "installed by Google Play: updates come from Play"
        r.minAndroid > 0 && sdk < r.minAndroid -> "needs API ${r.minAndroid}, this is $sdk"
        !r.url.startsWith("https://", ignoreCase = true) -> "the download isn't https"
        r.versionCode <= dismissedCode -> "dismissed (vc$dismissedCode)"
        else -> null
    }

    /** Hex digests compared without case or colons ("AB:CD" = "abcd"). */
    fun sameDigest(a: String, b: String): Boolean {
        fun n(s: String) = s.replace(":", "").trim().lowercase()
        return n(a).isNotEmpty() && n(a) == n(b)
    }
}

/**
 * The update check: at start and back in the foreground, at most every
 * 6 h. A newer release becomes `available` (Home's banner). Network
 * errors are logged, never shown.
 */
class Updates(private val ctx: Context, private val store: Store) {
    private val main = Handler(Looper.getMainLooper())
    @Volatile private var running = false
    private var shownCode = 0

    /** The release Home offers (main thread), null none. */
    var available by mutableStateOf<UpdatePolicy.Release?>(null)
        private set

    val installer: String? by lazy {
        try {
            if (Build.VERSION.SDK_INT >= 30) ctx.packageManager.getInstallSourceInfo(ctx.packageName).installingPackageName
            else @Suppress("DEPRECATION") ctx.packageManager.getInstallerPackageName(ctx.packageName)
        } catch (e: Exception) {
            AppLog.w(TAG, "installer: ${e.message}")
            null
        }
    }

    /** At start and in the foreground: checks when one is due, else offers what the last check found. */
    fun maybeCheck(why: String) {
        val now = System.currentTimeMillis()
        if (running) return
        if (!UpdatePolicy.due(store.updateCheckAt, now)) {
            if (available == null && store.updateRelease.isNotEmpty()) {
                try {
                    val r = parse(store.updateRelease)
                    if (UpdatePolicy.whyNot(r, BuildConfig.VERSION_CODE, installer, Build.VERSION.SDK_INT, store.updateDismissedCode) == null) {
                        AppLog.i(TAG, "update ($why): offering ${r.versionName} (vc${r.versionCode}) from the last check")
                        available = r
                    }
                } catch (_: Exception) {
                }
            }
            return
        }
        running = true
        store.updateCheckAt = now
        thread(name = "update-check") {
            try {
                check(why)
            } catch (e: Exception) {
                AppLog.i(TAG, "update check ($why) failed: ${e.javaClass.simpleName}: ${e.message}")
            } finally {
                running = false
            }
        }
    }

    private fun check(why: String) {
        val t0 = SystemClock.elapsedRealtime()
        val c = URL(UpdatePolicy.URL).openConnection() as HttpURLConnection
        val body = try {
            c.connectTimeout = 10_000
            c.readTimeout = 10_000
            c.instanceFollowRedirects = true
            c.setRequestProperty("User-Agent", "BellionShare-Android/${BuildConfig.VERSION_NAME} (vc${BuildConfig.VERSION_CODE})")
            c.setRequestProperty("Accept", "application/json")
            val code = c.responseCode
            if (code != 200) {
                AppLog.i(TAG, "update check ($why): HTTP $code after ${SystemClock.elapsedRealtime() - t0} ms")
                return
            }
            c.inputStream.use { it.readNBytes(64 * 1024) }.toString(Charsets.UTF_8)
        } finally {
            c.disconnect()
        }
        val r = parse(body)
        store.updateRelease = body
        val no = decide(r, "$why, ${SystemClock.elapsedRealtime() - t0} ms")
        main.post { available = if (no == null) r else null }
    }

    private fun parse(body: String): UpdatePolicy.Release {
        val o = JSONObject(body)
        return UpdatePolicy.Release(
            o.optString("versionName"), o.optInt("versionCode"), o.optInt("build"), o.optLong("size"),
            o.optString("sha256"), o.optString("certSha256"), o.optString("url"), o.optString("released"), o.optInt("minAndroid"),
        )
    }

    /** whyNot, logged with the installer and whether the release is signed as we are. */
    private fun decide(r: UpdatePolicy.Release, what: String): String? {
        val certs = signingCerts()
        val certNote = when {
            r.certSha256.isBlank() -> "no certSha256"
            certs.any { UpdatePolicy.sameDigest(it, r.certSha256) } -> "same signing certificate"
            else -> "another signing certificate than ours (${certs.joinToString { it.take(16) }}...): it won't install over this one"
        }
        val no = UpdatePolicy.whyNot(r, BuildConfig.VERSION_CODE, installer, Build.VERSION.SDK_INT, store.updateDismissedCode)
        AppLog.i(TAG, "update check ($what): ${r.versionName} (vc${r.versionCode}, build ${r.build}, " +
            "${r.size} bytes, released ${r.released}, min API ${r.minAndroid}), ours ${BuildConfig.VERSION_NAME} (vc${BuildConfig.VERSION_CODE}), " +
            "installer ${installer ?: "none"}, $certNote: ${no ?: "offered"}")
        return no
    }

    /** Home shows the banner (logged once a version). */
    fun shown(r: UpdatePolicy.Release) {
        if (shownCode == r.versionCode) return
        shownCode = r.versionCode
        AppLog.i(TAG, "update banner shown: ${r.versionName} (vc${r.versionCode})")
    }

    fun dismiss(r: UpdatePolicy.Release) {
        AppLog.i(TAG, "update banner dismissed: ${r.versionName} (vc${r.versionCode})")
        store.updateDismissedCode = r.versionCode
        available = null
    }

    /** Opens the download in the browser. */
    fun download(r: UpdatePolicy.Release) {
        AppLog.i(TAG, "update banner tapped: opening the download of ${r.versionName} (vc${r.versionCode})")
        try {
            ctx.startActivity(Intent(Intent.ACTION_VIEW, Uri.parse(r.url)).addFlags(Intent.FLAG_ACTIVITY_NEW_TASK))
        } catch (e: Exception) {
            AppLog.w(TAG, "update download: no browser", e)
        }
    }

    /** SHA-256 of this install's signing certificates, hex. */
    private fun signingCerts(): List<String> = try {
        val info = ctx.packageManager.getPackageInfo(ctx.packageName, PackageManager.GET_SIGNING_CERTIFICATES).signingInfo
        val sigs = when {
            info == null -> emptyArray()
            info.hasMultipleSigners() -> info.apkContentsSigners
            else -> info.signingCertificateHistory
        }
        sigs.map { s -> MessageDigest.getInstance("SHA-256").digest(s.toByteArray()).joinToString("") { "%02x".format(it) } }
    } catch (e: Exception) {
        AppLog.w(TAG, "signing certificates: ${e.message}")
        emptyList()
    }

    companion object {
        private const val TAG = "BellionUpdate"
    }
}
