package io.saul.bellion

import android.content.Context
import org.json.JSONArray
import org.json.JSONObject

/** The app's settings and recent rooms (as desktop's recent.json: newest first, at most 5). */
class Store(ctx: Context) {
    private val p = ctx.getSharedPreferences("bellion", Context.MODE_PRIVATE)

    var server: String
        get() = p.getString("server", null) ?: ""
        set(v) = p.edit().putString("server", v).apply()

    var showStats: Boolean
        get() = p.getBoolean("showStats", false)
        set(v) = p.edit().putBoolean("showStats", v).apply()

    /** Decode video in software (c2.android.avc.decoder) even where a hardware decoder exists. */
    var softwareDecoder: Boolean
        get() = p.getBoolean("softwareDecoder", false)
        set(v) = p.edit().putBoolean("softwareDecoder", v).apply()

    var lastReport: String
        get() = p.getString("lastReport", null) ?: ""
        set(v) = p.edit().putString("lastReport", v).apply()

    /** The last update check (wall clock ms), the version the user dismissed, the last manifest. */
    var updateCheckAt: Long
        get() = p.getLong("updateCheckAt", 0L)
        set(v) = p.edit().putLong("updateCheckAt", v).apply()

    var updateDismissedCode: Int
        get() = p.getInt("updateDismissedCode", 0)
        set(v) = p.edit().putInt("updateDismissedCode", v).apply()

    var updateRelease: String
        get() = p.getString("updateRelease", null) ?: ""
        set(v) = p.edit().putString("updateRelease", v).apply()

    /** e2ee: the room was end-to-end encrypted, so a rejoin refuses a plain one. */
    data class Recent(val server: String, val code: String, val password: String, val at: Long, val created: Boolean, val e2ee: Boolean = false)

    fun recent(): List<Recent> {
        val a = try { JSONArray(p.getString("recent", "[]")) } catch (_: Exception) { JSONArray() }
        return (0 until a.length()).map { a.getJSONObject(it) }.map {
            Recent(it.optString("server"), it.optString("code"), it.optString("password"), it.optLong("at"), it.optBoolean("created"), it.optBoolean("e2ee"))
        }
    }

    fun addRecent(r: Recent) {
        val list = listOf(r) + recent().filter { !(it.server == r.server && it.code == r.code) }
        save(list.take(MAX_RECENT))
    }

    fun removeRecent(server: String, code: String) = save(recent().filter { !(it.server == server && it.code == code) })

    private fun save(list: List<Recent>) {
        val a = JSONArray()
        for (r in list) a.put(JSONObject().put("server", r.server).put("code", r.code).put("password", r.password).put("at", r.at).put("created", r.created).put("e2ee", r.e2ee))
        p.edit().putString("recent", a.toString()).apply()
    }

    companion object {
        const val MAX_RECENT = 5
    }
}
