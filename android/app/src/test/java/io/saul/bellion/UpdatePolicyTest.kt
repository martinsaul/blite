package io.saul.bellion

import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test

class UpdatePolicyTest {
    private fun rel(vc: Int = 5, url: String = "https://bellion.app/download/bellion-share-0.2.0.apk", minAndroid: Int = 29) =
        UpdatePolicy.Release("0.2.0", vc, 230, 15_000_000, "ab", "cd", url, "2026-12-01", minAndroid)

    @Test fun offered() {
        assertNull(UpdatePolicy.whyNot(rel(), 4, null, 35, 0))
        assertNull(UpdatePolicy.whyNot(rel(), 4, "com.google.android.packageinstaller", 35, 0))
        assertNull(UpdatePolicy.whyNot(rel(), 4, "org.fdroid.fdroid", 29, 4))
    }

    @Test fun notOffered() {
        assertEquals("not newer (vc4, ours vc4)", UpdatePolicy.whyNot(rel(vc = 4), 4, null, 35, 0))
        assertTrue(UpdatePolicy.whyNot(rel(vc = 3), 4, null, 35, 0)!!.startsWith("not newer"))
        assertTrue(UpdatePolicy.whyNot(rel(), 4, "com.android.vending", 35, 0)!!.contains("Google Play"))
        assertTrue(UpdatePolicy.whyNot(rel(minAndroid = 31), 4, null, 30, 0)!!.startsWith("needs API 31"))
        assertTrue(UpdatePolicy.whyNot(rel(url = "http://bellion.app/x.apk"), 4, null, 35, 0)!!.contains("https"))
        assertTrue(UpdatePolicy.whyNot(rel(url = ""), 4, null, 35, 0)!!.contains("https"))
        assertTrue(UpdatePolicy.whyNot(rel(), 4, null, 35, 5)!!.startsWith("dismissed"))
        // A newer one than the dismissed is offered again.
        assertNull(UpdatePolicy.whyNot(rel(vc = 6), 4, null, 35, 5))
    }

    @Test fun due() {
        val h = 3600 * 1000L
        assertTrue(UpdatePolicy.due(0, 100 * h))
        assertFalse(UpdatePolicy.due(100 * h, 100 * h + 5 * h))
        assertTrue(UpdatePolicy.due(100 * h, 106 * h))
        assertTrue(UpdatePolicy.due(100 * h, 99 * h)) // the clock went back
    }

    @Test fun digests() {
        assertTrue(UpdatePolicy.sameDigest("AB:CD:EF", "abcdef"))
        assertFalse(UpdatePolicy.sameDigest("abcdef", "abcdee"))
        assertFalse(UpdatePolicy.sameDigest("", ""))
    }
}
