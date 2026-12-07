package io.saul.bellion

import android.content.Context
import android.content.Intent
import android.media.AudioAttributes
import android.media.AudioFocusRequest
import android.media.AudioManager
import android.os.Build
import android.os.Handler
import android.os.HandlerThread
import android.os.Looper
import android.os.SystemClock
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateListOf
import androidx.compose.runtime.mutableStateMapOf
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.setValue
import io.saul.blite.core.blitecore.Blitecore
import io.saul.blite.core.blitecore.Client
import io.saul.blite.core.blitecore.Listener
import org.json.JSONArray
import org.json.JSONObject
import java.util.concurrent.ConcurrentHashMap
import kotlin.concurrent.thread

/** A person in the room, as the UI shows them (main thread). */
class Person(val id: String) {
    var name by mutableStateOf("")
    var display by mutableStateOf("")
    var state by mutableStateOf("connecting")
    var keyChanged by mutableStateOf(false)
    var version by mutableStateOf("")
    var sendingHeight by mutableStateOf(0) // what their video reaches us at
    var top by mutableStateOf(0)           // their share's size, 0 = not sharing
    var congested by mutableStateOf(false)
    var volume by mutableStateOf(1f)
    var muted by mutableStateOf(false)
    var rttMs by mutableStateOf(0)
    var pair by mutableStateOf("")
    var lossPct by mutableStateOf(0.0)
    var rxKbps by mutableStateOf(0)
    var hasAudio by mutableStateOf(false)
    var lastVideoAt = 0L
}

/** One stream's numbers for the stats overlay. */
data class StreamStats(val text: String)

/**
 * The call: the Go core's client, the decoders and players, the layer
 * policy, the per-second telemetry. One per process, kept by BellionApp,
 * so a call outlives the activity (rotation, background, PiP); the
 * foreground service (CallService) keeps the process alive meanwhile.
 */
class Call(private val ctx: Context, val store: Store) : Listener {
    enum class Phase { Idle, Joining, InCall }
    enum class AppState { Foreground, Background, PiP }

    private val main = Handler(Looper.getMainLooper())
    lateinit var core: Client
        private set

    // UI state (main thread).
    var phase by mutableStateOf(Phase.Idle)
    var joiningWhat by mutableStateOf("")
    var message by mutableStateOf("")       // why the last call ended or failed
    var room by mutableStateOf("")
    var displayCode by mutableStateOf("")
    var link by mutableStateOf("")
    var appLink by mutableStateOf("")
    var server by mutableStateOf("")
    var password = ""
    var e2ee by mutableStateOf(false)
    var self by mutableStateOf("")
    var owner by mutableStateOf("")
    var safetyCode by mutableStateOf("")
    var created by mutableStateOf(false)
    var reconnecting by mutableStateOf(false)
    var focus by mutableStateOf<String?>(null)
    var mutedAll by mutableStateOf(false)
    var network by mutableStateOf(Device.NONE)
    var appState by mutableStateOf(AppState.Foreground)
    var showInvite by mutableStateOf(false)
    val people = mutableStateMapOf<String, Person>()
    val sizes = mutableStateMapOf<String, Pair<Int, Int>>() // decoded video size per origin
    val overlay = mutableStateMapOf<String, String>()      // stats text per origin
    var overlayCall by mutableStateOf("")
    val events = mutableStateListOf<String>()               // recent call events for the stats overlay

    // Media (any thread).
    private val decoders = ConcurrentHashMap<String, VideoDecoder>()
    private val players = ConcurrentHashMap<String, AudioPlayer>()
    private val layers = ConcurrentHashMap<String, Int>()
    @Volatile private var inCall = false
    @Volatile private var focusId: String? = null
    private val device = Device(ctx)
    private lateinit var net: NetworkWatch
    private val tickThread = HandlerThread("tick").apply { start() }
    private val tick = Handler(tickThread.looper)
    private var viewMax = 1080
    private var audioFocus: AudioFocusRequest? = null
    private var unsupported = ConcurrentHashMap<String, Int>() // origin -> height no decoder takes

    fun start() {
        val vn = BuildConfig.VERSION_NAME
        val os = "Android ${Build.VERSION.RELEASE} (API ${Build.VERSION.SDK_INT}, patch ${Build.VERSION.SECURITY_PATCH}), ${Build.MANUFACTURER} ${Build.MODEL}"
        core = Blitecore.newClient(ctx.filesDir.absolutePath, "$vn vc${BuildConfig.VERSION_CODE}", os, this)
        // Phones take no more than their screen, and at most 1080p.
        val side = SystemInfo.screenShortSide(ctx)
        viewMax = minOf(1080, side)
        // The core picks the rendition: the next one up when the view is at least 90% of it.
        AppLog.i(TAG, "view max height (screen short side $side px): ${core.setViewMaxHeight(viewMax.toLong())}")
        net = NetworkWatch(ctx) { n, changed ->
            main.post { network = n }
            if (changed && inCall) {
                core.networkChanged(n.desc)
                main.post { addEvent("network: ${net.describe(n)}") }
            }
        }
        net.start()
    }

    fun serverOrDefault(): String = store.server.ifBlank { Blitecore.DefaultServer }

    // Joining and leaving.

    /** Joins what the user typed or a link opened. Returns an error message or null. */
    fun join(input: String): String? {
        val parsed = try {
            JSONObject(Blitecore.parseJoin(input.trim(), serverOrDefault()))
        } catch (e: Exception) {
            AppLog.i(TAG, "not a link or code: ${e.message}")
            return "That isn't a share link or room code."
        }
        enter(parsed.getString("server"), parsed.getString("room"), parsed.getString("password"), create = false,
            e2ee = parsed.optBoolean("e2ee"))
        return null
    }

    /** What join's parser makes of a scanned QR code: null = not a link or code. */
    fun parseScan(text: String): ScanLink.Parsed? = try {
        val o = JSONObject(Blitecore.parseJoin(text.trim(), serverOrDefault()))
        ScanLink.Parsed(o.getString("server"), o.getString("room"), o.optString("password").isNotEmpty(), o.optBoolean("isLink"))
    } catch (_: Exception) {
        null
    }

    fun rejoin(r: Store.Recent) = enter(r.server, r.code, r.password, create = false, e2ee = r.e2ee)

    fun create() = enter(serverOrDefault(), "", "", create = true, e2ee = true)

    /** e2ee: create an encrypted room, or (joining) the link said it is one, so the core refuses a plain one. */
    private fun enter(srv: String, code: String, pw: String, create: Boolean, e2ee: Boolean) {
        if (phase != Phase.Idle) { // the core leaves the old room itself before joining
            AppLog.i(TAG, "leave (switching rooms)")
            inCall = false
            endMedia()
        }
        phase = Phase.Joining
        message = ""
        joiningWhat = if (create) "Creating a room on ${Blitecore.serverHost(srv)}..." else "Joining ${Blitecore.displayCode(code)}..."
        val name = core.name().ifBlank { Build.MODEL }
        AppLog.i(TAG, if (create) "create on $srv" else "join $code on $srv")
        thread(name = "join") {
            try {
                if (create) core.create(srv, "", name, e2ee) else core.join(srv, code, pw, name, e2ee)
            } catch (e: Exception) {
                AppLog.w(TAG, "join failed: ${e.message}")
                main.post {
                    if (phase == Phase.Joining && e.message?.contains("left while joining") != true) {
                        phase = Phase.Idle
                        message = friendly(e.message ?: "")
                    }
                }
            }
        }
    }

    private fun friendly(m: String): String = when {
        "not found" in m || "no such room" in m || "gone" in m -> "That room doesn't exist anymore."
        "password" in m -> "The link's password doesn't match the room."
        "update" in m -> "The server needs a newer app: $m"
        "full" in m -> "That room is full."
        "end-to-end encrypted" in m -> "The server didn't keep the room end-to-end encrypted, so the app didn't join."
        "deadline" in m || "timeout" in m || "dial" in m || "connect" in m -> "Couldn't reach the server. Check your connection and try again."
        else -> "Couldn't join: $m"
    }

    fun leave(why: String = "left") {
        AppLog.i(TAG, "leave ($why)")
        val wasIn = phase != Phase.Idle
        inCall = false
        thread(name = "leave") { core.leave() }
        endMedia()
        phase = Phase.Idle
        if (wasIn) CallService.stop(ctx)
    }

    private fun endMedia() {
        focusId = null
        focus = null
        for (d in decoders.values) d.close()
        decoders.clear()
        for (p in players.values) p.close()
        players.clear()
        layers.clear()
        unsupported.clear()
        people.clear()
        sizes.clear()
        overlay.clear()
        reconnecting = false
        showInvite = false
        tick.removeCallbacksAndMessages(null)
        abandonAudioFocus()
    }

    // Focus and layers.

    fun focusOn(id: String) {
        if (focusId == id) return
        AppLog.i(TAG, "focus ${label(id)}")
        focusId = id
        focus = id
        applyLayers()
    }

    fun changeAppState(s: AppState) {
        if (appState == s) return
        AppLog.i(TAG, "app ${s.name.lowercase()}")
        appState = s
        applyLayers()
        if (s == AppState.Background) Blitecore.flushLogs()
    }

    /**
     * What we take of each sharer: the focused one HIGH (LOW in PiP), up
     * to three others LOW for their thumbnails, the rest off; in the
     * background (no PiP) no video at all, sound only.
     */
    fun applyLayers() {
        if (!inCall) return
        val sharers = people.values.filter { it.top > 0 || SystemClock.elapsedRealtime() - it.lastVideoAt < 3000 }.sortedBy { it.display }.map { it.id }
        var thumbs = 0
        for (id in sharers) {
            val want = when {
                appState == AppState.Background -> Blitecore.LayerOff
                id == focusId -> if (appState == AppState.PiP || (unsupported[id] ?: 0) > 0) Blitecore.LayerLow else Blitecore.LayerHigh
                appState == AppState.PiP -> Blitecore.LayerOff
                thumbs++ < MAX_THUMBS -> Blitecore.LayerLow
                else -> Blitecore.LayerOff
            }.toInt()
            if (layers[id] == want) continue
            layers[id] = want
            AppLog.i(TAG, "layer ${label(id)} -> ${layerName(want)}")
            thread(name = "layer") {
                try {
                    core.setMaxLayer(id, want.toLong())
                } catch (e: Exception) {
                    AppLog.w(TAG, "set layer: ${e.message}")
                }
            }
        }
    }

    fun setMuteAll(m: Boolean) {
        mutedAll = m
        AppLog.i(TAG, if (m) "mute all" else "unmute all")
        for ((id, p) in players) p.muted = m || (people[id]?.muted ?: false)
    }

    fun setVolume(id: String, v: Float) {
        people[id]?.volume = v
        players[id]?.volume = v
    }

    fun setMuted(id: String, m: Boolean) {
        people[id]?.muted = m
        AppLog.i(TAG, "${if (m) "mute" else "unmute"} ${label(id)}")
        players[id]?.muted = m || mutedAll
    }

    fun decoder(id: String): VideoDecoder = decoders.getOrPut(id) {
        VideoDecoder(id, label(id), decoderEvents, store.softwareDecoder)
    }

    private val decoderEvents = object : VideoDecoder.Events {
        override fun onSize(origin: String, w: Int, h: Int) {
            main.post { sizes[origin] = w to h }
        }

        override fun onNeedKeyframe(origin: String, why: String) {
            val sent = try { core.requestKeyframe(origin) } catch (_: Exception) { false }
            AppLog.d(TAG, "keyframe for ${label(origin)} ($why): ${if (sent) "asked" else "not now"}")
        }

        override fun onUnsupported(origin: String, w: Int, h: Int) {
            if (unsupported.put(origin, h) == null) {
                AppLog.w(TAG, "no decoder takes ${w}x$h from ${label(origin)}: asking for LOW")
                main.post {
                    addEvent("${label(origin)}: ${h}p can't be decoded here, using low quality")
                    layers.remove(origin)
                    applyLayers()
                }
            }
        }
    }

    private fun label(id: String) = people[id]?.display?.ifBlank { null } ?: id.take(6)

    private fun layerName(l: Int) = when (l) {
        0 -> "HIGH"
        1 -> "LOW"
        else -> "OFF"
    }

    fun addEvent(s: String) {
        val t = java.text.SimpleDateFormat("HH:mm:ss", java.util.Locale.US).format(java.util.Date())
        events.add(0, "$t $s")
        while (events.size > 8) events.removeAt(events.size - 1)
    }

    // The core's callbacks (Go threads).

    override fun onEvent(json: String) {
        AppLog.d(TAG, "event ${Redact.links(json)}")
        val ev = try { JSONObject(json) } catch (e: Exception) { return }
        main.post { handle(ev) }
    }

    private fun handle(ev: JSONObject) {
        when (ev.optString("type")) {
            "state" -> when (val s = ev.optString("state")) {
                "joined" -> joined(ev)
                "reconnecting" -> { reconnecting = true; addEvent("server: reconnecting") }
                "connected" -> { reconnecting = false; addEvent("server: back") }
                "ended" -> if (phase != Phase.Idle) {
                    val reason = ev.optString("reason")
                    AppLog.i(TAG, "call ended: $reason")
                    leave("ended: $reason")
                    message = if (reason.isBlank() || reason == "left") "The call ended." else "The call ended: $reason"
                }
                else -> AppLog.i(TAG, "state $s")
            }
            "peer" -> {
                val id = ev.optString("id")
                val st = ev.optString("state")
                if (st == "gone") {
                    people.remove(id)
                    players.remove(id)?.close()
                    decoders.remove(id)?.close()
                    layers.remove(id)
                    sizes.remove(id)
                    overlay.remove(id)
                    if (focusId == id) pickFocus()
                    addEvent("${ev.optString("display")} left")
                    return
                }
                val p = people.getOrPut(id) { Person(id) }
                p.name = ev.optString("name")
                p.display = ev.optString("display")
                p.version = ev.optString("version").ifBlank { p.version }
                if (ev.has("keyChanged")) p.keyChanged = ev.optBoolean("keyChanged")
                if (st != "renamed") p.state = if (st == "joined") "connecting" else st
                if (st == "reconnecting" || st == "unreachable" || st == "joined") addEvent("${p.display}: $st")
            }
            "sending" -> {
                val id = ev.optString("origin")
                val p = people.getOrPut(id) { Person(id) }
                val wasSharing = p.top > 0
                p.sendingHeight = ev.optInt("height")
                p.top = ev.optInt("top")
                p.congested = ev.optBoolean("congested")
                if (p.top > 0 && focusId == null) focusOn(id)
                if (wasSharing && p.top == 0) {
                    decoders.remove(id)?.close()
                    sizes.remove(id)
                    layers.remove(id)
                    if (focusId == id) pickFocus()
                }
                applyLayers()
            }
            "owner" -> owner = ev.optString("id")
            "safety" -> safetyCode = ev.optString("code")
            "encrypted" -> if (phase == Phase.InCall) {
                e2ee = true
                link = ev.optString("link")
                appLink = ev.optString("appLink")
                addEvent("end-to-end encryption is on")
                store.addRecent(Store.Recent(server, room, password, System.currentTimeMillis(), created, e2ee = true))
            }
            "error" -> {
                val m = ev.optString("message")
                AppLog.w(TAG, "error: $m")
                if (ev.optBoolean("kicked")) {
                    leave("kicked")
                    message = if (ev.optBoolean("ban")) "You were removed from the room and can't rejoin." else "You were removed from the room."
                } else if (phase == Phase.InCall) addEvent("error: $m")
            }
        }
    }

    private fun joined(ev: JSONObject) {
        if (phase != Phase.Joining) return
        room = ev.optString("room")
        displayCode = ev.optString("display")
        link = ev.optString("link")
        appLink = ev.optString("appLink")
        server = ev.optString("server")
        password = ev.optString("password")
        e2ee = ev.optBoolean("e2ee")
        self = ev.optString("self")
        owner = ev.optString("owner")
        safetyCode = ev.optString("safetyCode")
        created = ev.optBoolean("created")
        reconnecting = false
        events.clear()
        addEvent("joined ${displayCode}${if (e2ee) ", end-to-end encrypted" else ""}")
        phase = Phase.InCall
        inCall = true
        showInvite = created
        setMuteAll(mutedAll)
        store.addRecent(Store.Recent(server, room, password, System.currentTimeMillis(), created, e2ee))
        CallService.start(ctx)
        requestAudioFocus()
        tick.post(ticker)
    }

    private fun pickFocus() {
        val next = people.values.filter { it.top > 0 }.minByOrNull { it.display }?.id
        focusId = next
        focus = next
        applyLayers()
    }

    override fun onVideo(origin: String, au: ByteArray, keyframe: Boolean) {
        if (!inCall) return
        val d = decoders[origin]
        if (d == null) {
            main.post {
                val p = people.getOrPut(origin) { Person(origin) }
                p.lastVideoAt = SystemClock.elapsedRealtime()
                if (focusId == null) focusOn(origin)
                decoder(origin)
                applyLayers()
            }
            return
        }
        d.push(au, keyframe)
    }

    override fun onAudio(origin: String, frame: ByteArray) {
        if (!inCall) return
        val p = players.getOrPut(origin) {
            val person = people[origin]
            AudioPlayer(origin, label(origin)).also {
                it.muted = mutedAll || (person?.muted ?: false)
                it.volume = person?.volume ?: 1f
                main.post { people[origin]?.hasAudio = true }
            }
        }
        p.push(frame)
    }

    // Telemetry: once a second in a call.

    private val ticker = object : Runnable {
        override fun run() {
            if (!inCall) return
            try {
                tickOnce()
            } catch (e: Exception) {
                AppLog.w(TAG, "tick", e)
            }
            tick.postDelayed(this, 1000)
        }
    }

    private fun tickOnce() {
        val o = JSONObject()
        o.put("app", appState.ordinal) // metrics.App*: foreground, background, PiP
        device.fill(o, net.current)
        var played = 0L
        var under = 0
        var drop = 0L
        for (p in players.values) {
            val s = p.stats()
            played += s.played
            under += s.underruns
            drop += s.dropped
        }
        o.put("audioPlayed", played).put("underruns", under).put("audioDrop", drop)
        val f = focusId
        val order = decoders.keys.sortedBy { if (it == f) "" else it }
        val streams = JSONArray()
        val dec = HashMap<String, VideoDecoder.Stats>()
        for (id in order) {
            val d = decoders[id] ?: continue
            val s = d.stats()
            dec[id] = s
            streams.put(JSONObject().put("origin", id).put("decFps", s.decFps).put("renFps", s.renFps).put("queue", s.queue)
                .put("dropped", s.dropped).put("late", s.late).put("freezeMs", s.freezeMs).put("height", s.height).put("decodeMs", s.decodeMs))
        }
        o.put("streams", streams)
        val out = JSONObject(core.tick(o.toString()))
        val peers = out.optJSONObject("peers") ?: JSONObject()
        val st = out.optJSONObject("streams") ?: JSONObject()
        val callLine = "${o.optString("netDesc")}  ${out.optInt("rxKbps")} kbps in  CPU ${o.optInt("cpu")}%  " +
            "bat ${o.optInt("battery")}% ${o.optInt("battTemp") / 10.0}°C  thermal ${o.optInt("thermal")}\n" +
            "mem java ${o.optInt("javaMB")} native ${o.optInt("nativeMB")} go ${out.optInt("goMB")} rss ${o.optInt("rssMB")} MB  " +
            "audio $played fr/s, $under underruns"
        val texts = HashMap<String, String>()
        for (id in order) {
            val s = dec[id] ?: continue
            val d = decoders[id] ?: continue
            val so = st.optJSONObject(id) ?: JSONObject()
            val po = peers.optJSONObject(so.optString("via", id)) ?: peers.optJSONObject(id) ?: JSONObject()
            texts[id] = "${d.width}x${d.height} ${layerName(layers[id] ?: 0)} (sent ${so.optInt("height")}p of ${so.optInt("top")}p)\n" +
                "rx ${so.optInt("rxFps")} dec ${s.decFps} shown ${s.renFps} fps  ${so.optInt("kbps")} kbps\n" +
                "${d.decoderName} ${if (d.hardware) "hw" else "sw"}  q ${s.queue}  decode ${s.decodeMs} ms  freeze ${s.freezeMs} ms\n" +
                "drop ${s.dropped} late ${s.late} lost ${so.optInt("lost")} held ${so.optInt("held")} pli ${so.optInt("plis")}  " +
                "rtt ${po.optInt("rttMs")} ms ${po.optString("pair")}"
        }
        main.post {
            for (k in peers.keys()) {
                val p = people[k] ?: continue
                val po = peers.getJSONObject(k)
                p.rttMs = po.optInt("rttMs")
                p.pair = po.optString("pair")
                p.lossPct = po.optDouble("lossPct", 0.0)
                p.rxKbps = po.optInt("rxKbps")
            }
            for ((k, v) in texts) overlay[k] = v
            overlayCall = callLine
            applyLayers()
        }
    }

    // Audio focus: a phone call or another player takes the sound.

    private val focusListener = AudioManager.OnAudioFocusChangeListener { change ->
        AppLog.i(TAG, "audio focus $change")
        main.post {
            when (change) {
                AudioManager.AUDIOFOCUS_LOSS, AudioManager.AUDIOFOCUS_LOSS_TRANSIENT -> {
                    if (!mutedAll) addEvent("sound paused: another app plays")
                    for (p in players.values) p.muted = true
                }
                AudioManager.AUDIOFOCUS_GAIN -> setMuteAll(mutedAll)
            }
        }
    }

    private fun requestAudioFocus() {
        val am = ctx.getSystemService(AudioManager::class.java)
        val r = AudioFocusRequest.Builder(AudioManager.AUDIOFOCUS_GAIN)
            .setAudioAttributes(AudioAttributes.Builder().setUsage(AudioAttributes.USAGE_MEDIA).setContentType(AudioAttributes.CONTENT_TYPE_MOVIE).build())
            .setOnAudioFocusChangeListener(focusListener, main)
            .setWillPauseWhenDucked(false)
            .build()
        audioFocus = r
        AppLog.i(TAG, "audio focus request: ${am.requestAudioFocus(r)}")
    }

    private fun abandonAudioFocus() {
        audioFocus?.let { ctx.getSystemService(AudioManager::class.java).abandonAudioFocusRequest(it) }
        audioFocus = null
    }

    // Sharing the room.

    /** The text to share: the https link (a local test server's: the app link). */
    fun inviteText(): String {
        val l = if (server.startsWith("ws://")) appLink else link
        return "Join my Bellion Share room: $l"
    }

    fun shareIntent(): Intent = Intent.createChooser(Intent(Intent.ACTION_SEND).apply {
        type = "text/plain"
        putExtra(Intent.EXTRA_TEXT, inviteText())
        putExtra(Intent.EXTRA_SUBJECT, "Bellion Share room $displayCode")
    }, "Invite people")

    companion object {
        private const val TAG = "BellionCall"
        const val MAX_THUMBS = 3
    }
}
