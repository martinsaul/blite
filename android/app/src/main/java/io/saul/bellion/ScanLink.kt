package io.saul.bellion

/**
 * Masks the secrets that share links and the core's events carry: a
 * link's #password fragment and "password" JSON values. The core redacts
 * its own log (internal/redact); this keeps them out of logcat too.
 */
object Redact {
    private val secretRe = Regex("(\"password\":\"|(?:/j/|join/)[^\"#]+#)[^\"]+")

    fun links(s: String): String = secretRe.replace(s, "$1…")
}

/**
 * What a scanned QR code says, decided on what Blitecore.parseJoin (the
 * paste button's and the deep links' parser, through Call.join) made of it.
 * Pure (no Android, no core) for the unit tests.
 */
object ScanLink {
    /** parseJoin's result: null when it didn't parse. */
    data class Parsed(val server: String, val room: String, val hasPassword: Boolean, val isLink: Boolean)

    // The share-link shapes the parser takes (link.ParseJoinInput). The
    // parser alone accepts any https URL with a path (it takes the path
    // as the room code) and any word as a room code, which is right for
    // what people type but not for any QR code a camera happens to see.
    private val httpsLink = Regex("^https?://[^/?#\\s]+/j/[^/?#\\s]+/?(?:[?#]\\S*)?$", RegexOption.IGNORE_CASE)
    private val appLink = Regex("^(?:bshare|blite)://join/[^/?#\\s]+/?(?:[?#]\\S*)?$", RegexOption.IGNORE_CASE)
    private val bareLink = Regex("^[^/?#:\\s]+(?::\\d+)?/j/[^/?#\\s]+/?(?:[?#]\\S*)?$")
    private val schemeRe = Regex("^([a-zA-Z][a-zA-Z0-9+.-]*):")

    /**
     * A Bellion share link: parseJoin took it as a link (not a bare room
     * code) and it has a share link's shape (HOST/j/CODE, bshare:// or
     * blite://join/CODE).
     */
    fun isBellionLink(text: String, parsed: Parsed?): Boolean {
        if (parsed == null || !parsed.isLink || parsed.room.isEmpty()) return false
        val s = text.trim()
        return httpsLink.matches(s) || appLink.matches(s) || bareLink.matches(s)
    }

    /** The scheme of what was scanned ("" none), lowercased: safe to log. */
    fun scheme(text: String): String = schemeRe.find(text.trim())?.groupValues?.get(1)?.lowercase() ?: ""

    /**
     * Scanned text for the log, never its content: a QR code can hold a
     * Wi-Fi password as easily as a room's. A Bellion link is its server
     * and room code (as Call logs a join), its password only yes or no.
     */
    fun describe(text: String, parsed: Parsed?): String {
        val sch = scheme(text).ifEmpty { "none" }
        if (isBellionLink(text, parsed)) {
            val p = parsed!!
            return Redact.links("bellion link (scheme $sch, server ${p.server}, room ${p.room}, password ${if (p.hasPassword) "yes" else "no"})")
        }
        val what = when {
            parsed == null -> "doesn't parse as a link or code"
            parsed.isLink -> "parses as a link but isn't a share link's shape"
            else -> "would be a bare room code"
        }
        return "not a bellion link (${text.length} chars, scheme $sch, $what)"
    }
}
