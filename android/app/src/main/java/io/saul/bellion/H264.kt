package io.saul.bellion

/** Annex-B H.264 helpers: NAL splitting and the SPS fields MediaCodec needs. */
object H264 {
    const val NAL_IDR = 5
    const val NAL_SPS = 7
    const val NAL_PPS = 8

    /** One NAL unit: [start, end) of its payload (after the start code) in the AU. */
    data class Nal(val type: Int, val start: Int, val end: Int)

    fun nals(au: ByteArray): List<Nal> {
        val out = ArrayList<Nal>()
        var i = 0
        var cur = -1
        while (i + 3 <= au.size) {
            if (au[i].toInt() == 0 && au[i + 1].toInt() == 0 && au[i + 2].toInt() == 1) {
                // A 4-byte start code's leading zero belongs to it, not the previous NAL.
                val end = if (i > 0 && au[i - 1].toInt() == 0) i - 1 else i
                if (cur >= 0) out.add(Nal(au[cur].toInt() and 0x1f, cur, end))
                cur = i + 3
                i += 3
                continue
            }
            i++
        }
        if (cur in 0 until au.size) out.add(Nal(au[cur].toInt() and 0x1f, cur, au.size))
        return out
    }

    /** The NAL with its 4-byte start code, as MediaCodec wants csd-0/csd-1. */
    fun withStartCode(au: ByteArray, n: Nal): ByteArray {
        val b = ByteArray(4 + n.end - n.start)
        b[3] = 1
        System.arraycopy(au, n.start, b, 4, n.end - n.start)
        return b
    }

    data class Sps(val width: Int, val height: Int, val profile: Int, val level: Int)

    /** Parses width/height from an SPS payload (NAL header included). Null if malformed. */
    fun parseSps(nal: ByteArray): Sps? = try {
        val r = BitReader(unescape(nal, 1))
        val profile = r.bits(8)
        r.bits(8) // constraint flags
        val level = r.bits(8)
        r.ue() // seq_parameter_set_id
        var chromaFormat = 1
        if (profile in intArrayOf(100, 110, 122, 244, 44, 83, 86, 118, 128, 138, 139, 134, 135)) {
            chromaFormat = r.ue()
            if (chromaFormat == 3) r.bits(1)
            r.ue(); r.ue() // bit depths
            r.bits(1)
            if (r.bits(1) == 1) {
                for (i in 0 until if (chromaFormat != 3) 8 else 12) {
                    if (r.bits(1) == 1) skipScalingList(r, if (i < 6) 16 else 64)
                }
            }
        }
        r.ue() // log2_max_frame_num_minus4
        when (r.ue()) { // pic_order_cnt_type
            0 -> r.ue()
            1 -> {
                r.bits(1); r.se(); r.se()
                repeat(r.ue()) { r.se() }
            }
        }
        r.ue() // max_num_ref_frames
        r.bits(1)
        val wMbs = r.ue() + 1
        val hMapUnits = r.ue() + 1
        val frameMbsOnly = r.bits(1)
        if (frameMbsOnly == 0) r.bits(1)
        r.bits(1) // direct_8x8_inference
        var w = wMbs * 16
        var h = hMapUnits * 16 * (2 - frameMbsOnly)
        if (r.bits(1) == 1) { // frame_cropping
            val l = r.ue(); val rt = r.ue(); val t = r.ue(); val b = r.ue()
            val cx = if (chromaFormat == 0 || chromaFormat == 3) 1 else 2
            val cy = (if (chromaFormat == 1) 2 else 1) * (2 - frameMbsOnly)
            w -= (l + rt) * cx
            h -= (t + b) * cy
        }
        Sps(w, h, profile, level)
    } catch (e: Exception) {
        null
    }

    private fun skipScalingList(r: BitReader, size: Int) {
        var last = 8
        var next = 8
        for (j in 0 until size) {
            if (next != 0) next = (last + r.se() + 256) % 256
            last = if (next == 0) last else next
        }
    }

    private fun unescape(b: ByteArray, from: Int): ByteArray {
        val out = java.io.ByteArrayOutputStream(b.size)
        var zeros = 0
        for (i in from until b.size) {
            val v = b[i].toInt() and 0xff
            if (zeros >= 2 && v == 3) {
                zeros = 0
                continue
            }
            out.write(v)
            zeros = if (v == 0) zeros + 1 else 0
        }
        return out.toByteArray()
    }

    private class BitReader(val b: ByteArray) {
        var pos = 0
        fun bits(n: Int): Int {
            var v = 0
            repeat(n) {
                val byte = b[pos ushr 3].toInt()
                v = (v shl 1) or ((byte ushr (7 - (pos and 7))) and 1)
                pos++
            }
            return v
        }
        fun ue(): Int {
            var zeros = 0
            while (bits(1) == 0) zeros++
            return (1 shl zeros) - 1 + bits(zeros)
        }
        fun se(): Int {
            val k = ue()
            return if (k and 1 == 1) (k + 1) / 2 else -(k / 2)
        }
    }
}
