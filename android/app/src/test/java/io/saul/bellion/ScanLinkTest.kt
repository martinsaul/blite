package io.saul.bellion

import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertTrue
import org.junit.Test

/**
 * The scanner's "is this a Bellion link" decision. The parser itself is the
 * Go core's (mobile/blitecore TestParseJoin); here its results are what
 * ParseJoin returns for these inputs.
 */
class ScanLinkTest {
    private fun link(room: String = "K7PQ2M4X", pw: Boolean = true, server: String = "wss://bellion.app/ws") =
        ScanLink.Parsed(server, room, pw, isLink = true)

    private val code = ScanLink.Parsed("wss://bellion.app/ws", "HELLO", false, isLink = false)

    @Test fun shareLinks() {
        assertTrue(ScanLink.isBellionLink("https://bellion.app/j/K7PQ2M4X#s3cret", link()))
        assertTrue(ScanLink.isBellionLink("  https://bellion.app/j/K7PQ2M4X  ", link(pw = false)))
        assertTrue(ScanLink.isBellionLink("HTTPS://bellion.app/j/K7PQ2M4X/#pw", link()))
        assertTrue(ScanLink.isBellionLink("http://192.0.2.10:8099/j/K7PQ2M4X#pw", link(server = "ws://192.0.2.10:8099/ws")))
        assertTrue(ScanLink.isBellionLink("https://share.example.org/j/MAMACO", link(room = "MAMACO", pw = false)))
        assertTrue(ScanLink.isBellionLink("bshare://join/K7PQ2M4X#pw", link()))
        assertTrue(ScanLink.isBellionLink("bshare://join/K7PQ2M4X?server=ws%3A%2F%2F192.0.2.10%3A8099#pw", link()))
        assertTrue(ScanLink.isBellionLink("blite://join/K7PQ2M4X#pw", link()))
        assertTrue(ScanLink.isBellionLink("bellion.app/j/K7PQ2M4X#pw", link()))
    }

    @Test fun notShareLinks() {
        // What the parser rejects.
        assertFalse(ScanLink.isBellionLink("ftp://x/j/AB", null))
        assertFalse(ScanLink.isBellionLink("WIFI:T:WPA;S:home;P:hunter2;;", null))
        // Bare words parse as room codes: fine typed, not from a camera.
        assertFalse(ScanLink.isBellionLink("HELLO", code))
        assertFalse(ScanLink.isBellionLink("K7PQ-2M4X#pw", code))
        // Any https URL with a path parses (the path as the code).
        assertFalse(ScanLink.isBellionLink("https://menu.example.com/lunch", link(room = "lunch")))
        assertFalse(ScanLink.isBellionLink("https://example.com/j/a/b", link(room = "a/b")))
        assertFalse(ScanLink.isBellionLink("bshare://other/K7PQ2M4X", link(room = "other/K7PQ2M4X")))
        assertFalse(ScanLink.isBellionLink("Join my room: https://bellion.app/j/K7PQ2M4X#pw", link()))
        assertFalse(ScanLink.isBellionLink("https://bellion.app/j/", link(room = "")))
    }

    @Test fun describeNeverLogsSecrets() {
        val d = ScanLink.describe("https://bellion.app/j/K7PQ2M4X#s3cret", link())
        assertFalse(d, d.contains("s3cret"))
        assertTrue(d, d.startsWith("bellion link (scheme https, server wss://bellion.app/ws, room K7PQ2M4X, password yes"))
        val w = ScanLink.describe("WIFI:T:WPA;S:home;P:hunter2;;", null)
        assertFalse(w, w.contains("hunter2") || w.contains("home"))
        assertEquals("not a bellion link (29 chars, scheme wifi, doesn't parse as a link or code)", w)
        assertEquals("not a bellion link (5 chars, scheme none, would be a bare room code)", ScanLink.describe("HELLO", code))
    }

    @Test fun redactLinks() {
        assertEquals("https://bellion.app/j/K7PQ2M4X#…", Redact.links("https://bellion.app/j/K7PQ2M4X#s3cret"))
        assertEquals("{\"password\":\"…\"}", Redact.links("{\"password\":\"pw\"}"))
    }
}
