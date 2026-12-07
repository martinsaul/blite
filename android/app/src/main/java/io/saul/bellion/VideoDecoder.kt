package io.saul.bellion

import android.graphics.SurfaceTexture
import android.media.MediaCodec
import android.media.MediaCodecInfo
import android.media.MediaCodecList
import android.media.MediaFormat
import android.os.Handler
import android.os.HandlerThread
import android.os.SystemClock
import android.view.Surface
import java.nio.ByteBuffer
import java.util.concurrent.CountDownLatch
import java.util.concurrent.TimeUnit

/**
 * Decodes one origin's Annex-B H.264 access units onto a Surface with
 * MediaCodec in async mode. All state lives on one HandlerThread, which is
 * also the codec's callback thread.
 *
 * - The codec is configured from a keyframe's SPS/PPS (csd-0/csd-1); a
 *   keyframe with another SPS or PPS (a layer switch HIGH <-> LOW, a new
 *   resolution or rendition) reconfigures it.
 * - Until a keyframe arrives after (re)configuring, AUs are dropped, and
 *   the provider is asked for one (onNeedKeyframe, a PLI).
 * - A codec error releases the codec and asks for a keyframe; a hardware
 *   decoder that fails twice within a minute (or can't be configured) is
 *   replaced by the software one (c2.android.avc.decoder) for this stream.
 * - (Re)starting, the backlog that queued up meanwhile is not "falling
 *   behind": AUs before the newest keyframe are skipped (counted and
 *   logged apart from drops), decoding starts at that keyframe.
 * - When its surface goes (rotation, a new layout) the codec is parked on
 *   a placeholder surface and moved to the next one with setOutputSurface,
 *   no new codec; only if that throws (or no surface comes for PARK_MS) is
 *   it released, and a new surface then makes a new one from a keyframe.
 * Every decoder event is logged.
 */
class VideoDecoder(private val origin: String, private val label: String, private val events: Events, software: Boolean = false) {
    interface Events {
        fun onSize(origin: String, w: Int, h: Int)
        fun onNeedKeyframe(origin: String, why: String)
        /** No decoder here takes this size: ask for a smaller layer. */
        fun onUnsupported(origin: String, w: Int, h: Int)
    }

    private val thread = HandlerThread("h264-$label").apply { start() }
    private val handler = Handler(thread.looper)

    private var surface: Surface? = null
    private var codec: MediaCodec? = null
    private var sps: ByteArray? = null
    private var pps: ByteArray? = null
    private var lastKey: ByteArray? = null // the last keyframe: decodable again on a new codec
    private var needKey = true
    private var keyAskAt = 0L
    private var preferSoftware = software
    private var errorTimes = ArrayDeque<Long>()
    private val freeInputs = ArrayDeque<Int>()
    private val pending = ArrayDeque<ByteArray>()
    private var lastPts = 0L
    private var closed = false
    private var progressAt = 0L // configured, or the last output: a stall is measured from here
    private var placeholder: Surface? = null
    private var placeholderTexture: SurfaceTexture? = null
    private var surfaceGoneAt = 0L
    private var surfaceSetAt = 0L // a new surface waits for its first frame (0 = none waits)
    private var surfacePath = ""

    // Starting (configured, no output yet) and what was skipped meanwhile.
    private var starting = false
    private var startedAt = 0L
    private var skippedNoCodec = 0
    private var skippedBeforeKey = 0
    private var skippedOlder = 0

    // Counters for the second (stats() takes them).
    private var decoded = 0
    private var rendered = 0
    private var dropped = 0
    private var late = 0
    private var queueMax = 0
    private var decodeMsMax = 0
    private var lastRenderAt = 0L
    private var maxGapMs = 0L

    @Volatile var width = 0
        private set
    @Volatile var height = 0
        private set
    @Volatile var decoderName = ""
        private set
    @Volatile var hardware = false
        private set
    @Volatile var configs = 0
        private set
    @Volatile var errors = 0
        private set

    data class Stats(
        val decFps: Int, val renFps: Int, val dropped: Int, val late: Int, val queue: Int,
        val freezeMs: Int, val decodeMs: Int, val height: Int,
    )

    /** This second's counters (and resets them). Blocks briefly on the decoder thread. */
    fun stats(): Stats {
        var s = Stats(0, 0, 0, 0, 0, 0, 0, height)
        runOnThread {
            val now = SystemClock.elapsedRealtime()
            val gap = if (lastRenderAt > 0 && codec != null) maxOf(maxGapMs, now - lastRenderAt) else maxGapMs
            s = Stats(decoded, rendered, dropped, late, maxOf(queueMax, pending.size), gap.toInt(), decodeMsMax, height)
            decoded = 0; rendered = 0; dropped = 0; late = 0; queueMax = 0; decodeMsMax = 0; maxGapMs = 0
        }
        return s
    }

    /**
     * Sets the output surface. Blocks (up to 1 s) until the codec has let go
     * of the old one: after surfaceDestroyed returns, rendering to it throws.
     */
    fun setSurface(s: Surface?) {
        runOnThread {
            if (s === surface) return@runOnThread
            val now = SystemClock.elapsedRealtime()
            val c = codec
            if (s == null) {
                surfaceGoneAt = now
                surfaceSetAt = 0
                surface = null
                if (c != null) {
                    try {
                        c.setOutputSurface(placeholderSurface())
                        AppLog.i(TAG, "$label: surface gone: $decoderName parked on a placeholder")
                        handler.removeCallbacks(parkTimeout)
                        handler.postDelayed(parkTimeout, PARK_MS)
                        return@runOnThread
                    } catch (e: Exception) {
                        AppLog.w(TAG, "$label: surface gone: parking $decoderName failed, releasing it", e)
                    }
                } else {
                    AppLog.i(TAG, "$label: surface gone")
                }
                release("surface gone")
                return@runOnThread
            }
            handler.removeCallbacks(parkTimeout)
            val gap = if (surfaceGoneAt > 0) now - surfaceGoneAt else -1
            surfaceGoneAt = 0
            if (c != null) {
                try {
                    c.setOutputSurface(s)
                    surface = s
                    surfaceSetAt = now
                    surfacePath = "setOutputSurface"
                    AppLog.i(TAG, "$label: surface set: kept $decoderName (setOutputSurface), ${gap} ms without a surface")
                    askKey("new surface")
                    return@runOnThread
                } catch (e: Exception) {
                    AppLog.w(TAG, "$label: surface set: setOutputSurface failed on $decoderName, recreating it", e)
                }
            }
            release("surface changed")
            surface = s
            surfaceSetAt = now
            surfacePath = "new decoder"
            AppLog.i(TAG, "$label: surface set: new decoder${if (c != null) " (recreate)" else ""}, ${gap} ms without a surface")
            // Decode the last keyframe again for a picture now, and ask for a fresh one.
            lastKey?.let { onAu(it, true, replay = true) }
            askKey("new surface")
        }
    }

    /** No surface came back: let the codec go (a hardware decoder is a scarce resource). */
    private val parkTimeout = Runnable {
        if (surface == null && codec != null) release("no surface for $PARK_MS ms")
    }

    /** A surface nobody shows, to keep a codec on between two real ones (nothing is rendered to it). */
    private fun placeholderSurface(): Surface {
        placeholder?.let { return it }
        val t = SurfaceTexture(false) // detached: no GL context needed
        placeholderTexture = t
        return Surface(t).also { placeholder = it }
    }

    fun push(au: ByteArray, keyframe: Boolean) {
        handler.post { onAu(au, keyframe, replay = false) }
    }

    fun close() {
        handler.post {
            closed = true
            handler.removeCallbacks(parkTimeout)
            release("closed")
            placeholder?.release()
            placeholderTexture?.release()
            placeholder = null
            placeholderTexture = null
            thread.quitSafely()
        }
    }

    private fun runOnThread(f: () -> Unit) {
        if (Thread.currentThread() === thread) return f()
        val done = CountDownLatch(1)
        if (!handler.post { try { f() } finally { done.countDown() } }) return
        done.await(1, TimeUnit.SECONDS)
    }

    private fun onAu(au: ByteArray, keyframe: Boolean, replay: Boolean) {
        if (closed) return
        if (keyframe) {
            if (!replay) lastKey = au
            val nals = H264.nals(au)
            val s = nals.firstOrNull { it.type == H264.NAL_SPS }
            val p = nals.firstOrNull { it.type == H264.NAL_PPS }
            if (s != null && p != null && surface != null) {
                val spsBytes = au.copyOfRange(s.start, s.end)
                val ppsBytes = au.copyOfRange(p.start, p.end)
                val why = when {
                    codec == null -> "start"
                    !spsBytes.contentEquals(sps) -> "new SPS"
                    !ppsBytes.contentEquals(pps) -> "new PPS"
                    else -> null
                }
                if (why != null) configure(au, s, p, spsBytes, ppsBytes, why)
            } else if (s != null && p != null && codec != null && surface == null &&
                (!au.copyOfRange(s.start, s.end).contentEquals(sps) || !au.copyOfRange(p.start, p.end).contentEquals(pps))) {
                release("new SPS/PPS while parked") // the next surface configures it afresh
            }
        }
        if (codec == null) {
            if (surface != null && !replay) {
                skippedNoCodec++ // before a (re)start: not a drop
                askKey("no decoder yet")
            }
            return
        }
        if (needKey) {
            if (!keyframe) {
                if (starting) skippedBeforeKey++ else dropped++
                askKey("waiting for a keyframe")
                return
            }
            needKey = false
        }
        if (starting && keyframe && pending.isNotEmpty()) {
            // Starting with a backlog: what waits is older than this keyframe. Start from it.
            skippedOlder += pending.size
            pending.clear()
        }
        pending.addLast(au)
        queueMax = maxOf(queueMax, pending.size)
        val stuck = SystemClock.elapsedRealtime() - progressAt
        if (pending.size >= 8 && stuck > STALL_MS && freeInputs.isEmpty()) { // input waits, nothing comes out: a stalled decoder
            AppLog.w(TAG, "$label: $decoderName stalled: no output for $stuck ms, ${pending.size} AUs waiting")
            dropped += pending.size
            failed("stall", null)
            return
        }
        if (pending.size > (if (starting) START_BACKLOG_MAX else 30)) { // the decoder fell behind: skip to the next keyframe
            AppLog.w(TAG, "$label: decoder fell behind, dropping ${pending.size} AUs (last output $stuck ms ago)")
            if (stuck > STALL_MS) {
                dropped += pending.size
                failed("stall", null)
                return
            }
            dropped += pending.size
            pending.clear()
            needKey = true
            askKey("decoder fell behind")
            return
        }
        feed()
    }

    private fun askKey(why: String) {
        val now = SystemClock.elapsedRealtime()
        if (now - keyAskAt < 1000) return
        keyAskAt = now
        events.onNeedKeyframe(origin, why)
    }

    /** Decoders for H.264 in the order to try: hardware first unless it failed here. */
    private fun candidates(w: Int, h: Int): List<MediaCodecInfo> {
        val all = MediaCodecList(MediaCodecList.REGULAR_CODECS).codecInfos.filter {
            !it.isEncoder && it.supportedTypes.any { t -> t.equals(MediaFormat.MIMETYPE_VIDEO_AVC, true) }
        }
        val fits = all.filter {
            try {
                it.getCapabilitiesForType(MediaFormat.MIMETYPE_VIDEO_AVC).videoCapabilities.isSizeSupported(w, h)
            } catch (_: Exception) {
                false
            }
        }
        val hw = fits.filter { it.isHardwareAccelerated && !preferSoftware }
        val sw = fits.filter { it.isSoftwareOnly }.sortedBy { if (it.name == SOFTWARE) 0 else 1 }
        return hw + sw
    }

    private fun configure(au: ByteArray, s: H264.Nal, p: H264.Nal, spsBytes: ByteArray, ppsBytes: ByteArray, why: String) {
        val surf = surface ?: return
        release(why)
        val info = H264.parseSps(spsBytes)
        val w = info?.width ?: 1280
        val h = info?.height ?: 720
        val cands = candidates(w, h)
        if (cands.isEmpty()) {
            AppLog.w(TAG, "$label: no decoder for ${w}x$h (profile ${info?.profile} level ${info?.level})")
            events.onUnsupported(origin, w, h)
            return
        }
        for (ci in cands) {
            val fmt = MediaFormat.createVideoFormat(MediaFormat.MIMETYPE_VIDEO_AVC, w, h).apply {
                setByteBuffer("csd-0", ByteBuffer.wrap(H264.withStartCode(au, s)))
                setByteBuffer("csd-1", ByteBuffer.wrap(H264.withStartCode(au, p)))
                setInteger(MediaFormat.KEY_LOW_LATENCY, 1)
                setInteger(MediaFormat.KEY_PRIORITY, 0) // real time
            }
            var c: MediaCodec? = null
            try {
                c = MediaCodec.createByCodecName(ci.name)
                c.setCallback(callback, handler)
                c.setOnFrameRenderedListener({ mc, _, _ -> if (mc === codec) onRendered() }, handler)
                c.configure(fmt, surf, null, 0)
                c.start()
            } catch (e: Exception) {
                AppLog.w(TAG, "$label: ${ci.name} won't take ${w}x$h", e)
                try { c?.release() } catch (_: Exception) {}
                if (ci.isHardwareAccelerated && !preferSoftware) {
                    preferSoftware = true
                    AppLog.w(TAG, "$label: hardware decoder failed to start, using the software decoder")
                }
                continue
            }
            codec = c
            progressAt = SystemClock.elapsedRealtime()
            starting = true
            startedAt = progressAt
            sps = spsBytes
            pps = ppsBytes
            needKey = true
            configs++
            decoderName = ci.name
            hardware = ci.isHardwareAccelerated
            width = w
            height = h
            AppLog.i(TAG, "$label: decoder ${ci.name} (${if (hardware) "hw" else "sw"}) for ${w}x$h " +
                "profile ${info?.let { SystemInfo.profileName(profileConst(it.profile)) }} (${info?.profile}) level ${info?.level}, because: $why")
            events.onSize(origin, w, h)
            return
        }
        AppLog.w(TAG, "$label: no decoder started for ${w}x$h")
        events.onUnsupported(origin, w, h)
    }

    private val callback = object : MediaCodec.Callback() {
        override fun onInputBufferAvailable(mc: MediaCodec, index: Int) {
            if (mc !== codec) return
            freeInputs.addLast(index)
            feed()
        }

        override fun onOutputBufferAvailable(mc: MediaCodec, index: Int, info: MediaCodec.BufferInfo) {
            if (mc !== codec) return
            progressAt = SystemClock.elapsedRealtime()
            if (starting) {
                starting = false
                AppLog.i(TAG, "$label: first output ${progressAt - startedAt} ms after starting $decoderName; skipped at start: " +
                    "$skippedNoCodec AUs with no decoder yet, $skippedBeforeKey before the keyframe, $skippedOlder older than a newer keyframe; " +
                    "${pending.size} queued")
                skippedNoCodec = 0
                skippedBeforeKey = 0
                skippedOlder = 0
            }
            val lagMs = (SystemClock.elapsedRealtimeNanos() / 1000 - info.presentationTimeUs) / 1000
            decodeMsMax = maxOf(decodeMsMax, lagMs.toInt())
            val show = info.size > 0 && surface != null && lagMs < LATE_MS
            if (info.size > 0) {
                decoded++
                if (!show) late++
            }
            try {
                mc.releaseOutputBuffer(index, show)
            } catch (e: IllegalStateException) { // CodecException included
                failed("render", e)
            }
        }

        override fun onError(mc: MediaCodec, e: MediaCodec.CodecException) {
            if (mc !== codec) return
            AppLog.w(TAG, "$label: codec error ${e.errorCode} (${e.diagnosticInfo}), recoverable ${e.isRecoverable}, transient ${e.isTransient}")
            failed("codec error", e)
        }

        override fun onOutputFormatChanged(mc: MediaCodec, f: MediaFormat) {
            if (mc !== codec) return
            var ow = f.getInteger(MediaFormat.KEY_WIDTH)
            var oh = f.getInteger(MediaFormat.KEY_HEIGHT)
            if (f.containsKey("crop-right") && f.containsKey("crop-left")) {
                ow = f.getInteger("crop-right") - f.getInteger("crop-left") + 1
                oh = f.getInteger("crop-bottom") - f.getInteger("crop-top") + 1
            }
            AppLog.i(TAG, "$label: output format ${ow}x$oh (color ${f.getIntOr(MediaFormat.KEY_COLOR_FORMAT)})")
            width = ow
            height = oh
            events.onSize(origin, ow, oh)
        }
    }

    private fun MediaFormat.getIntOr(k: String) = if (containsKey(k)) getInteger(k) else -1

    private fun onRendered() {
        val now = SystemClock.elapsedRealtime()
        if (surfaceSetAt > 0) {
            AppLog.i(TAG, "$label: first frame on the new surface ${now - surfaceSetAt} ms after it came ($surfacePath)")
            surfaceSetAt = 0
        }
        if (lastRenderAt > 0) maxGapMs = maxOf(maxGapMs, now - lastRenderAt)
        lastRenderAt = now
        rendered++
    }

    /** The codec failed: drop it, ask for a keyframe, and after repeated hardware failures use software. */
    private fun failed(what: String, e: Exception?) {
        errors++
        val now = SystemClock.elapsedRealtime()
        errorTimes.addLast(now)
        while (errorTimes.isNotEmpty() && now - errorTimes.first() > 60_000) errorTimes.removeFirst()
        AppLog.w(TAG, "$label: $what on ${decoderName} (${errors} errors)", e)
        if (hardware && !preferSoftware && errorTimes.size >= 2) {
            preferSoftware = true
            AppLog.w(TAG, "$label: hardware decoder $decoderName failed ${errorTimes.size} times in a minute, using the software decoder")
        }
        release(what)
        askKey(what)
    }

    private fun feed() {
        try {
            feedLocked()
        } catch (e: IllegalStateException) { // the codec died under us
            failed("queue", e)
        }
    }

    private fun feedLocked() {
        val c = codec ?: return
        while (freeInputs.isNotEmpty() && pending.isNotEmpty()) {
            val idx = freeInputs.removeFirst()
            val au = pending.removeFirst()
            val buf = c.getInputBuffer(idx) ?: continue
            buf.clear()
            // Timestamps: when we queued it (monotonic), so output - input is the decode time.
            val pts = maxOf(lastPts + 1, SystemClock.elapsedRealtimeNanos() / 1000)
            lastPts = pts
            if (au.size > buf.capacity()) {
                AppLog.w(TAG, "$label: AU of ${au.size} bytes > input buffer ${buf.capacity()}")
                c.queueInputBuffer(idx, 0, 0, pts, 0)
                needKey = true
                dropped++
                askKey("AU too large")
                continue
            }
            buf.put(au)
            c.queueInputBuffer(idx, 0, au.size, pts, 0)
        }
    }

    private fun release(why: String) {
        codec?.let {
            AppLog.i(TAG, "$label: releasing ${decoderName} ($why)")
            try {
                it.stop()
            } catch (_: Exception) {
            }
            try {
                it.release()
            } catch (_: Exception) {
            }
        }
        codec = null
        sps = null
        pps = null
        needKey = true
        starting = false
        freeInputs.clear()
        pending.clear()
        lastRenderAt = 0
    }

    private fun profileConst(p: Int) = when (p) {
        66 -> MediaCodecInfo.CodecProfileLevel.AVCProfileBaseline
        77 -> MediaCodecInfo.CodecProfileLevel.AVCProfileMain
        88 -> MediaCodecInfo.CodecProfileLevel.AVCProfileExtended
        100 -> MediaCodecInfo.CodecProfileLevel.AVCProfileHigh
        else -> -1
    }

    companion object {
        private const val TAG = "BellionVideo"
        const val SOFTWARE = "c2.android.avc.decoder"
        /** A frame out of the decoder later than this isn't shown: we're behind. */
        const val LATE_MS = 400L
        /** No output this long with input waiting: the decoder is stuck. */
        const val STALL_MS = 2500L
        /** Starting, a backlog this long (not 30) is falling behind. */
        const val START_BACKLOG_MAX = 120
        /** A codec parked without a surface this long is released. */
        const val PARK_MS = 10_000L
    }
}
