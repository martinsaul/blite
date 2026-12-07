package io.saul.bellion

import android.media.AudioAttributes
import android.media.AudioFormat
import android.media.AudioTrack
import android.media.MediaCodec
import android.media.MediaFormat
import android.os.Handler
import android.os.HandlerThread
import java.nio.ByteBuffer
import java.nio.ByteOrder

/**
 * Plays one origin's Opus frames (48 kHz stereo, 20 ms, as Bellion sends them):
 * MediaCodec "audio/opus" in async mode into its own AudioTrack. Lost frames
 * are simply missing (no PLC/FEC yet: M2 can add libopus if this sounds bad).
 */
class AudioPlayer(private val origin: String, private val label: String) {
    private val thread = HandlerThread("opus-$label").apply { start() }
    private val handler = Handler(thread.looper)
    private var codec: MediaCodec? = null
    private var track: AudioTrack? = null
    private val freeInputs = ArrayDeque<Int>()
    private val pending = ArrayDeque<ByteArray>()
    private var started = false

    @Volatile var frames = 0L      // Opus frames decoded and played
    @Volatile var overruns = 0L    // PCM dropped: AudioTrack buffer full
    @Volatile var dropped = 0L     // frames dropped: too far behind
    @Volatile var decoderName = ""
    private var underrunsSeen = 0

    /** Muted plays silence (the track keeps its timing, no underruns). */
    @Volatile var muted = false
        set(v) {
            field = v
            handler.post { applyVolume() }
        }

    /** 0..1, applied to this person's track. */
    @Volatile var volume = 1f
        set(v) {
            field = v
            handler.post { applyVolume() }
        }

    private fun applyVolume() {
        track?.setVolume(if (muted) 0f else volume)
    }

    data class Stats(val played: Long, val underruns: Int, val dropped: Long)

    private var lastFrames = 0L
    private var lastDropped = 0L

    /** Counts since the last call (called from one thread). */
    fun stats(): Stats {
        val f = frames
        val d = dropped + overruns
        var u = 0
        val done = java.util.concurrent.CountDownLatch(1)
        handler.post {
            val n = try { track?.underrunCount ?: underrunsSeen } catch (_: Exception) { underrunsSeen }
            u = maxOf(0, n - underrunsSeen)
            underrunsSeen = n
            done.countDown()
        }
        done.await(500, java.util.concurrent.TimeUnit.MILLISECONDS)
        val s = Stats(f - lastFrames, u, d - lastDropped)
        lastFrames = f
        lastDropped = d
        return s
    }

    init {
        handler.post { open() }
    }

    fun push(frame: ByteArray) = handler.post {
        if (codec == null) return@post
        pending.addLast(frame)
        while (pending.size > 25) { // 500 ms behind: drop the oldest
            pending.removeFirst()
            dropped++
        }
        feed()
    }

    fun close() = handler.post {
        release()
        thread.quitSafely()
    }

    private fun open() {
        try {
            val fmt = MediaFormat.createAudioFormat(MediaFormat.MIMETYPE_AUDIO_OPUS, RATE, CHANNELS).apply {
                setByteBuffer("csd-0", opusHead())
                setByteBuffer("csd-1", nsLong(0))          // codec delay (pre-skip)
                setByteBuffer("csd-2", nsLong(80_000_000)) // seek pre-roll
            }
            val c = MediaCodec.createDecoderByType(MediaFormat.MIMETYPE_AUDIO_OPUS)
            decoderName = c.name
            c.setCallback(object : MediaCodec.Callback() {
                override fun onInputBufferAvailable(mc: MediaCodec, index: Int) {
                    if (mc !== codec) return
                    freeInputs.addLast(index)
                    feed()
                }

                override fun onOutputBufferAvailable(mc: MediaCodec, index: Int, info: MediaCodec.BufferInfo) {
                    if (mc !== codec) return
                    try {
                        val buf = mc.getOutputBuffer(index)
                        if (buf != null && info.size > 0) play(buf, info)
                        mc.releaseOutputBuffer(index, false)
                    } catch (e: IllegalStateException) {
                        AppLog.w(TAG, "opus output failed ($label)", e)
                    }
                }

                override fun onError(mc: MediaCodec, e: MediaCodec.CodecException) {
                    AppLog.w(TAG, "opus decoder error ($label)", e)
                    if (mc === codec) handler.post { release(); open() }
                }

                override fun onOutputFormatChanged(mc: MediaCodec, f: MediaFormat) {
                    AppLog.i(TAG, "opus output $f")
                }
            }, handler)
            c.configure(fmt, null, null, 0)
            c.start()
            codec = c
            val min = AudioTrack.getMinBufferSize(RATE, AudioFormat.CHANNEL_OUT_STEREO, AudioFormat.ENCODING_PCM_16BIT)
            track = AudioTrack.Builder()
                .setAudioAttributes(AudioAttributes.Builder()
                    .setUsage(AudioAttributes.USAGE_MEDIA)
                    .setContentType(AudioAttributes.CONTENT_TYPE_MOVIE).build())
                .setAudioFormat(AudioFormat.Builder()
                    .setSampleRate(RATE).setEncoding(AudioFormat.ENCODING_PCM_16BIT)
                    .setChannelMask(AudioFormat.CHANNEL_OUT_STEREO).build())
                .setBufferSizeInBytes(maxOf(min, RATE * 4 / 5)) // >= 200 ms
                .setTransferMode(AudioTrack.MODE_STREAM)
                .build()
            applyVolume()
            underrunsSeen = 0
            AppLog.i(TAG, "audio for $label: decoder ${c.name} hw=${c.codecInfo.isHardwareAccelerated}, " +
                "track buffer ${track?.bufferSizeInFrames} frames (min ${min / 4}), session ${track?.audioSessionId}")
        } catch (e: Exception) {
            AppLog.w(TAG, "no Opus decoder for $label", e)
            release()
        }
    }

    private fun feed() {
        try {
            feedLocked()
        } catch (e: IllegalStateException) {
            AppLog.w(TAG, "opus queue failed ($label)", e)
            release()
            open()
        }
    }

    private fun feedLocked() {
        val c = codec ?: return
        while (freeInputs.isNotEmpty() && pending.isNotEmpty()) {
            val idx = freeInputs.removeFirst()
            val f = pending.removeFirst()
            val buf = c.getInputBuffer(idx) ?: continue
            buf.clear()
            buf.put(f)
            c.queueInputBuffer(idx, 0, f.size, System.nanoTime() / 1000, 0)
        }
    }

    private fun play(buf: ByteBuffer, info: MediaCodec.BufferInfo) {
        val t = track ?: return
        buf.position(info.offset)
        buf.limit(info.offset + info.size)
        val n = t.write(buf, info.size, AudioTrack.WRITE_NON_BLOCKING)
        if (n < info.size) overruns++
        frames++
        if (!started && frames >= 5) { // ~100 ms queued before we start: fewer underruns
            t.play()
            started = true
        }
    }

    private fun release() {
        try { codec?.stop() } catch (_: Exception) {}
        codec?.release()
        codec = null
        track?.let { try { it.stop() } catch (_: Exception) {}; it.release() }
        track = null
        started = false
        freeInputs.clear()
        pending.clear()
    }

    companion object {
        private const val TAG = "BellionAudio"
        const val RATE = 48000
        const val CHANNELS = 2

        /** RFC 7845 identification header: version 1, stereo, 48 kHz, mapping family 0. */
        private fun opusHead(): ByteBuffer {
            val b = ByteBuffer.allocate(19).order(ByteOrder.LITTLE_ENDIAN)
            b.put("OpusHead".toByteArray())
            b.put(1)
            b.put(CHANNELS.toByte())
            b.putShort(0)  // pre-skip
            b.putInt(RATE)
            b.putShort(0)  // output gain
            b.put(0)       // channel mapping family
            b.flip()
            return b
        }

        private fun nsLong(v: Long): ByteBuffer =
            ByteBuffer.allocate(8).order(ByteOrder.nativeOrder()).putLong(v).apply { flip() }
    }
}
