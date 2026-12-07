package io.saul.bellion.ui

import android.content.ClipData
import android.content.ClipboardManager
import android.content.Context
import android.content.res.Configuration
import android.view.SurfaceHolder
import android.view.SurfaceView
import androidx.compose.foundation.background
import androidx.compose.foundation.border
import androidx.compose.foundation.clickable
import androidx.compose.foundation.horizontalScroll
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.BoxWithConstraints
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.aspectRatio
import androidx.compose.foundation.layout.fillMaxHeight
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.height
import androidx.compose.foundation.layout.navigationBarsPadding
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.safeDrawingPadding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.layout.statusBarsPadding
import androidx.compose.foundation.layout.width
import androidx.compose.foundation.layout.widthIn
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.shape.CircleShape
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.foundation.verticalScroll
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.filled.CallEnd
import androidx.compose.material.icons.filled.ContentCopy
import androidx.compose.material.icons.filled.Group
import androidx.compose.material.icons.filled.Info
import androidx.compose.material.icons.filled.Lock
import androidx.compose.material.icons.filled.LockOpen
import androidx.compose.material.icons.filled.PersonAdd
import androidx.compose.material.icons.filled.Share
import androidx.compose.material.icons.filled.VolumeOff
import androidx.compose.material.icons.filled.VolumeUp
import androidx.compose.material.icons.filled.Warning
import androidx.compose.material3.AlertDialog
import androidx.compose.material3.ExperimentalMaterial3Api
import androidx.compose.material3.HorizontalDivider
import androidx.compose.material3.Icon
import androidx.compose.material3.IconButton
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.ModalBottomSheet
import androidx.compose.material3.Slider
import androidx.compose.material3.SliderDefaults
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.material3.rememberModalBottomSheetState
import androidx.compose.runtime.Composable
import androidx.compose.runtime.DisposableEffect
import androidx.compose.runtime.getValue
import androidx.compose.runtime.key
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.clip
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.graphics.vector.ImageVector
import androidx.compose.ui.platform.LocalConfiguration
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.text.font.FontFamily
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp
import androidx.compose.ui.unit.sp
import androidx.compose.ui.viewinterop.AndroidView
import io.saul.bellion.Call
import io.saul.bellion.Person
import io.saul.bellion.VideoDecoder

/** The call: the focused stream big, the other sharers as thumbnails, controls, People. */
@Composable
fun CallScreen(call: Call, pip: Boolean, onLeave: () -> Unit) {
    val sharers = call.people.values.filter { it.top > 0 || call.sizes.containsKey(it.id) }.sortedBy { it.display }
    val focus = call.focus?.let { call.people[it] }
    if (pip) {
        Box(Modifier.fillMaxSize().background(Color.Black)) {
            if (focus != null) Stage(call, focus, showLabel = false)
        }
        return
    }
    var people by remember { mutableStateOf(false) }
    var stats by remember { mutableStateOf(call.store.showStats) }
    val landscape = LocalConfiguration.current.orientation == Configuration.ORIENTATION_LANDSCAPE
    val others = sharers.filter { it.id != call.focus }

    Box(Modifier.fillMaxSize().background(Color.Black)) {
        if (landscape) {
            Row(Modifier.fillMaxSize().safeDrawingPadding()) {
                Box(Modifier.weight(1f).fillMaxHeight()) {
                    StageArea(call, focus, sharers.isEmpty(), stats, overlayTop = 64)
                    TopBar(call, Modifier.align(Alignment.TopStart), onStats = { stats = !stats }, onPeople = { people = true })
                }
                Column(Modifier.width(176.dp).fillMaxHeight().background(Bc.Bg).padding(8.dp), verticalArrangement = Arrangement.spacedBy(8.dp)) {
                    Column(Modifier.weight(1f).verticalScroll(rememberScrollState()), verticalArrangement = Arrangement.spacedBy(8.dp)) {
                        others.forEach { Thumb(call, it, Modifier.fillMaxWidth()) }
                    }
                    Controls(call, vertical = true, onPeople = { people = true }, onLeave = onLeave)
                }
            }
        } else {
            Column(Modifier.fillMaxSize()) {
                Box(Modifier.fillMaxWidth().background(Bc.Bg).statusBarsPadding()) {
                    TopBar(call, Modifier, onStats = { stats = !stats }, onPeople = { people = true })
                }
                Box(Modifier.weight(1f).fillMaxWidth()) { StageArea(call, focus, sharers.isEmpty(), stats) }
                Column(Modifier.fillMaxWidth().background(Bc.Bg).navigationBarsPadding().padding(top = 8.dp, bottom = 8.dp)) {
                    if (others.isNotEmpty()) {
                        Row(Modifier.fillMaxWidth().horizontalScroll(rememberScrollState()).padding(horizontal = 12.dp),
                            horizontalArrangement = Arrangement.spacedBy(8.dp)) {
                            others.forEach { Thumb(call, it, Modifier.width(150.dp)) }
                        }
                        Spacer(Modifier.height(8.dp))
                    }
                    Controls(call, vertical = false, onPeople = { people = true }, onLeave = onLeave)
                }
            }
        }
    }

    if (people) PeopleSheet(call) { people = false }
    if (call.showInvite) InviteDialog(call) { call.showInvite = false }
}

@Composable
private fun TopBar(call: Call, modifier: Modifier, onStats: () -> Unit, onPeople: () -> Unit) {
    Column(modifier.fillMaxWidth()) {
        Row(Modifier.fillMaxWidth().padding(start = 16.dp, end = 4.dp, top = 6.dp, bottom = 6.dp), verticalAlignment = Alignment.CenterVertically) {
            Column(Modifier.weight(1f)) {
                Text(call.displayCode, color = Bc.Text, style = MaterialTheme.typography.titleMedium)
                Row(verticalAlignment = Alignment.CenterVertically) {
                    Icon(if (call.e2ee) Icons.Filled.Lock else Icons.Filled.LockOpen, null, Modifier.size(12.dp), tint = if (call.e2ee) Bc.Success else Bc.Warning)
                    Spacer(Modifier.size(4.dp))
                    Text(if (call.e2ee) "End-to-end encrypted" else "Not end-to-end encrypted", color = if (call.e2ee) Bc.Success else Bc.Warning,
                        style = MaterialTheme.typography.bodySmall)
                }
            }
            IconButton(onClick = onStats) { Icon(Icons.Filled.Info, "Stream stats", tint = Bc.TextDim) }
            IconButton(onClick = onPeople) {
                Box {
                    Icon(Icons.Filled.Group, "People", tint = Bc.Text)
                    if (call.people.values.any { it.keyChanged }) {
                        Box(Modifier.align(Alignment.TopEnd).size(8.dp).clip(CircleShape).background(Bc.Warning))
                    }
                }
            }
        }
        when {
            call.network.kind == 0 -> Banner("No network. The call resumes when the phone is back online.", Bc.Danger, Color(0x22E04848))
            call.reconnecting -> Banner("Reconnecting to the server... the call continues meanwhile.", Bc.Warning, Bc.WarningBg)
            call.people.values.any { it.state == "reconnecting" && it.id == call.focus } ->
                Banner("Reconnecting to ${call.people[call.focus]?.display}...", Bc.Warning, Bc.WarningBg)
        }
    }
}

@Composable
private fun StageArea(call: Call, focus: Person?, nobody: Boolean, stats: Boolean, overlayTop: Int = 0) {
    Box(Modifier.fillMaxSize()) {
        if (focus != null) {
            Stage(call, focus, showLabel = true)
        } else {
            Column(Modifier.align(Alignment.Center).padding(32.dp).widthIn(max = 420.dp), horizontalAlignment = Alignment.CenterHorizontally,
                verticalArrangement = Arrangement.spacedBy(10.dp)) {
                Text(if (call.people.isEmpty()) "Nobody else yet" else "Nobody is sharing yet", color = Bc.Text, style = MaterialTheme.typography.titleLarge)
                Text(
                    if (call.people.isEmpty()) "Invite people with the room's link. When someone shares their screen, it shows here."
                    else "When someone shares their screen, it shows here.",
                    color = Bc.TextDim, style = MaterialTheme.typography.bodyMedium, textAlign = androidx.compose.ui.text.style.TextAlign.Center,
                )
                if (call.people.isEmpty()) {
                    Spacer(Modifier.height(4.dp))
                    PrimaryButton("Invite people", { call.showInvite = true }, icon = { Icon(Icons.Filled.PersonAdd, null) })
                }
            }
        }
        if (stats) StatsOverlay(call, Modifier.align(Alignment.TopStart).padding(start = 8.dp, end = 8.dp, bottom = 8.dp, top = (8 + overlayTop).dp))
    }
}

/** The focused stream, as large as fits, keeping its aspect. */
@Composable
private fun Stage(call: Call, p: Person, showLabel: Boolean) {
    BoxWithConstraints(Modifier.fillMaxSize(), contentAlignment = Alignment.Center) {
        val (w, h) = call.sizes[p.id] ?: (16 to 9)
        val ratio = if (w > 0 && h > 0) w.toFloat() / h else 16f / 9
        val boxRatio = if (maxHeight.value > 0) maxWidth.value / maxHeight.value else ratio
        key(p.id) {
            VideoSurface(call.decoder(p.id), Modifier.aspectRatio(ratio, matchHeightConstraintsFirst = boxRatio > ratio))
        }
        if (!call.sizes.containsKey(p.id)) Text("Waiting for ${p.display}'s picture...", color = Bc.TextDim, style = MaterialTheme.typography.bodyMedium)
        if (showLabel) {
            Row(Modifier.align(Alignment.BottomStart).padding(10.dp).clip(RoundedCornerShape(8.dp)).background(Color(0xAA0E1016))
                .padding(horizontal = 10.dp, vertical = 5.dp), verticalAlignment = Alignment.CenterVertically) {
                Text(p.display, color = Bc.Text, style = MaterialTheme.typography.labelLarge)
                val res = call.sizes[p.id]?.second
                if (res != null) {
                    Spacer(Modifier.size(8.dp))
                    Text("${res}p${if (p.congested) ", slow network" else ""}", color = Bc.TextDim, style = MaterialTheme.typography.labelMedium)
                }
            }
        }
    }
}

/** A SurfaceView bound to one decoder while it is on screen. */
@Composable
fun VideoSurface(d: VideoDecoder, modifier: Modifier) {
    AndroidView(
        factory = { ctx ->
            SurfaceView(ctx).apply {
                holder.addCallback(object : SurfaceHolder.Callback {
                    override fun surfaceCreated(h: SurfaceHolder) = d.setSurface(h.surface)
                    override fun surfaceChanged(h: SurfaceHolder, f: Int, w: Int, hh: Int) {}
                    override fun surfaceDestroyed(h: SurfaceHolder) = d.setSurface(null)
                })
            }
        },
        modifier = modifier,
    )
    DisposableEffect(d) { onDispose { d.setSurface(null) } }
}

@Composable
private fun Thumb(call: Call, p: Person, modifier: Modifier) {
    Column(modifier.clip(RoundedCornerShape(10.dp)).background(Bc.Card).border(1.dp, Bc.CardBorder, RoundedCornerShape(10.dp))
        .clickable { call.focusOn(p.id) }) {
        Box(Modifier.fillMaxWidth().aspectRatio(16f / 9).background(Color.Black), contentAlignment = Alignment.Center) {
            val i = call.people.values.filter { it.top > 0 && it.id != call.focus }.sortedBy { it.display }.indexOf(p)
            if (i in 0 until Call.MAX_THUMBS) {
                key(p.id) { VideoSurface(call.decoder(p.id), Modifier.fillMaxSize()) }
            } else {
                Avatar(p.display, 32)
            }
        }
        Text(p.display, Modifier.padding(horizontal = 8.dp, vertical = 5.dp), color = Bc.Text, style = MaterialTheme.typography.labelMedium,
            maxLines = 1, overflow = TextOverflow.Ellipsis)
    }
}

@Composable
private fun Controls(call: Call, vertical: Boolean, onPeople: () -> Unit, onLeave: () -> Unit) {
    val ctx = LocalContext.current
    val items: List<@Composable () -> Unit> = listOf(
        { RoundButton(if (call.mutedAll) Icons.Filled.VolumeOff else Icons.Filled.VolumeUp, if (call.mutedAll) "Unmute" else "Mute all",
            if (call.mutedAll) Bc.Warning else Bc.Button) { call.setMuteAll(!call.mutedAll) } },
        { RoundButton(Icons.Filled.PersonAdd, "Invite", Bc.Button) { ctx.startActivity(call.shareIntent()) } },
        { RoundButton(Icons.Filled.Group, "People", Bc.Button, onPeople) },
        { RoundButton(Icons.Filled.CallEnd, "Leave", Bc.Danger, onLeave) },
    )
    if (vertical) {
        Column(Modifier.fillMaxWidth(), verticalArrangement = Arrangement.spacedBy(6.dp)) {
            items.chunked(2).forEach { row ->
                Row(Modifier.fillMaxWidth(), horizontalArrangement = Arrangement.SpaceEvenly) { row.forEach { it() } }
            }
        }
    } else {
        Row(Modifier.fillMaxWidth(), horizontalArrangement = Arrangement.SpaceEvenly) { items.forEach { it() } }
    }
}

@Composable
private fun RoundButton(icon: ImageVector, label: String, bg: Color, onClick: () -> Unit) {
    Column(horizontalAlignment = Alignment.CenterHorizontally, modifier = Modifier.width(72.dp)) {
        Box(Modifier.size(52.dp).clip(CircleShape).background(bg).border(1.dp, if (bg == Bc.Button) Bc.CardBorder else bg, CircleShape)
            .clickable(onClick = onClick), contentAlignment = Alignment.Center) {
            Icon(icon, label, tint = Color.White)
        }
        Spacer(Modifier.height(4.dp))
        Text(label, color = Bc.TextDim, style = MaterialTheme.typography.labelMedium, maxLines = 1)
    }
}

@Composable
private fun StatsOverlay(call: Call, modifier: Modifier) {
    val f = call.focus
    Column(modifier.clip(RoundedCornerShape(8.dp)).background(Color(0xB30E1016)).padding(8.dp).widthIn(max = 380.dp)) {
        val mono = MaterialTheme.typography.bodySmall.copy(fontFamily = FontFamily.Monospace, fontSize = 10.sp, lineHeight = 13.sp)
        if (f != null) call.overlay[f]?.let { Text(it, color = Bc.Text, style = mono) }
        Text(call.overlayCall, color = Bc.TextDim, style = mono)
        for (e in call.events.take(5)) Text(e, color = Bc.TextDim, style = mono, maxLines = 1, overflow = TextOverflow.Ellipsis)
    }
}

/** How a connection is doing, in the desktop's words. */
private fun quality(p: Person): Pair<String, Color>? = when {
    p.state != "connected" -> null
    p.rttMs > 300 || p.lossPct > 5 -> "Unstable" to Bc.Danger
    p.rttMs > 150 || p.lossPct > 1 -> "Fair" to Bc.Warning
    else -> "Good" to Bc.Success
}

@OptIn(ExperimentalMaterial3Api::class)
@Composable
fun PeopleSheet(call: Call, onClose: () -> Unit) {
    ModalBottomSheet(onDismissRequest = onClose, sheetState = rememberModalBottomSheetState(skipPartiallyExpanded = true), containerColor = Bc.Elevated) {
        Column(Modifier.fillMaxWidth().verticalScroll(rememberScrollState()).padding(horizontal = 16.dp).padding(bottom = 24.dp),
            verticalArrangement = Arrangement.spacedBy(12.dp)) {
            Text("People (${call.people.size + 1})", color = Bc.Text, style = MaterialTheme.typography.titleLarge)
            BCard {
                Text("Safety code", color = Bc.TextDim, style = MaterialTheme.typography.labelMedium)
                Text(call.safetyCode, color = Bc.Text, style = MaterialTheme.typography.titleLarge.copy(fontFamily = FontFamily.Monospace, letterSpacing = 1.sp))
                Text("Read it aloud once: everyone should see the same numbers. If someone's differs, the connection is being intercepted.",
                    color = Bc.TextDim, style = MaterialTheme.typography.bodySmall)
            }
            Row(verticalAlignment = Alignment.CenterVertically) {
                Avatar(call.core.name(), 36)
                Spacer(Modifier.size(12.dp))
                Text(call.core.displayName() + " (you)" + if (call.owner == call.self) " (owner)" else "", color = Bc.Text, style = MaterialTheme.typography.bodyLarge)
            }
            for (p in call.people.values.sortedBy { it.display }) {
                HorizontalDivider(color = Bc.Separator)
                PersonRow(call, p)
            }
            HorizontalDivider(color = Bc.Separator)
            SecondaryButton(if (call.mutedAll) "Unmute everyone" else "Mute everyone", { call.setMuteAll(!call.mutedAll) }, Modifier.fillMaxWidth(),
                icon = { Icon(if (call.mutedAll) Icons.Filled.VolumeUp else Icons.Filled.VolumeOff, null) })
        }
    }
}

@Composable
private fun PersonRow(call: Call, p: Person) {
    Column(verticalArrangement = Arrangement.spacedBy(6.dp)) {
        Row(verticalAlignment = Alignment.CenterVertically) {
            Avatar(p.name.ifBlank { p.display }, 36)
            Spacer(Modifier.size(12.dp))
            Column(Modifier.weight(1f)) {
                Text(p.display + if (call.owner == p.id) " (owner)" else "", color = Bc.Text, style = MaterialTheme.typography.bodyLarge,
                    maxLines = 1, overflow = TextOverflow.Ellipsis)
                val q = quality(p)
                val state = when (p.state) {
                    "connected" -> null
                    "reconnecting" -> "Reconnecting..."
                    "unreachable" -> "Can't connect, trying again"
                    else -> "Connecting..."
                }
                val sharing = when {
                    p.top <= 0 -> "not sharing"
                    p.sendingHeight in 1 until p.top -> "sharing ${p.top}p, you get ${p.sendingHeight}p"
                    else -> "sharing ${p.top}p"
                }
                Row(verticalAlignment = Alignment.CenterVertically) {
                    if (q != null) {
                        Text(q.first, color = q.second, style = MaterialTheme.typography.bodySmall, fontWeight = FontWeight.Medium)
                        Text(", ", color = Bc.TextDim, style = MaterialTheme.typography.bodySmall)
                    }
                    Text(listOfNotNull(state, sharing, if (p.rttMs > 0) "${p.rttMs} ms" else null).joinToString(", "),
                        color = Bc.TextDim, style = MaterialTheme.typography.bodySmall, maxLines = 1, overflow = TextOverflow.Ellipsis)
                }
            }
            if (p.top > 0 && call.focus != p.id) TextButton(onClick = { call.focusOn(p.id) }) { Text("Watch", color = Bc.Accent) }
        }
        if (p.keyChanged) {
            Row(Modifier.fillMaxWidth().clip(RoundedCornerShape(8.dp)).background(Bc.WarningBg).padding(8.dp), verticalAlignment = Alignment.CenterVertically) {
                Icon(Icons.Filled.Warning, null, tint = Bc.Warning, modifier = Modifier.size(16.dp))
                Spacer(Modifier.size(8.dp))
                Text("New device or key since you last saw this name.", color = Bc.Warning, style = MaterialTheme.typography.bodySmall)
            }
        }
        if (p.hasAudio) {
            Row(verticalAlignment = Alignment.CenterVertically) {
                IconButton(onClick = { call.setMuted(p.id, !p.muted) }) {
                    Icon(if (p.muted) Icons.Filled.VolumeOff else Icons.Filled.VolumeUp, if (p.muted) "Unmute ${p.display}" else "Mute ${p.display}",
                        tint = if (p.muted) Bc.Warning else Bc.TextDim)
                }
                Slider(p.volume, { call.setVolume(p.id, it) }, Modifier.weight(1f), enabled = !p.muted,
                    colors = SliderDefaults.colors(thumbColor = Bc.Accent, activeTrackColor = Bc.Accent, inactiveTrackColor = Bc.Button))
                Text("${(p.volume * 100).toInt()}%", color = Bc.TextDim, style = MaterialTheme.typography.labelMedium, modifier = Modifier.width(44.dp))
            }
        }
    }
}

@Composable
fun InviteDialog(call: Call, onClose: () -> Unit) {
    val ctx = LocalContext.current
    var copied by remember { mutableStateOf(false) }
    AlertDialog(
        onDismissRequest = onClose,
        containerColor = Bc.Elevated,
        title = { Text(if (call.created) "Your room is ready" else "Invite people") },
        text = {
            Column(verticalArrangement = Arrangement.spacedBy(10.dp)) {
                Text("Send this link to the people you want in the room. On a computer it opens Bellion Share, where they can share their screen.",
                    color = Bc.TextDim, style = MaterialTheme.typography.bodyMedium)
                Text(if (call.server.startsWith("ws://")) call.appLink else call.link, color = Bc.Text,
                    style = MaterialTheme.typography.bodySmall.copy(fontFamily = FontFamily.Monospace),
                    modifier = Modifier.fillMaxWidth().clip(RoundedCornerShape(8.dp)).background(Bc.InputBg).padding(10.dp))
                Row(horizontalArrangement = Arrangement.spacedBy(8.dp)) {
                    PrimaryButton("Share link", { ctx.startActivity(call.shareIntent()) }, Modifier.weight(1f), icon = { Icon(Icons.Filled.Share, null) })
                    SecondaryButton(if (copied) "Copied" else "Copy", {
                        val cm = ctx.getSystemService(Context.CLIPBOARD_SERVICE) as ClipboardManager
                        cm.setPrimaryClip(ClipData.newPlainText("Bellion Share link", if (call.server.startsWith("ws://")) call.appLink else call.link))
                        copied = true
                    }, icon = { Icon(Icons.Filled.ContentCopy, null) })
                }
            }
        },
        confirmButton = { TextButton(onClick = onClose) { Text("Done") } },
    )
}
