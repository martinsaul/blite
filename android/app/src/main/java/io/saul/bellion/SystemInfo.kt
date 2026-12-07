package io.saul.bellion

import android.app.ActivityManager
import android.content.Context
import android.content.pm.PackageManager
import android.hardware.display.DisplayManager
import android.media.AudioDeviceInfo
import android.media.AudioManager
import android.media.MediaCodecInfo.CodecProfileLevel
import android.media.MediaCodecList
import android.media.MediaFormat
import android.os.Build
import android.view.Display
import io.saul.blite.core.blitecore.Blitecore

/**
 * The startup "system" record: device, SoC, Android, screen, the H.264 and
 * Opus decoders with what they support, audio output, app and core
 * versions. It goes into the log once and into reports as system.txt.
 */
object SystemInfo {
    fun text(ctx: Context): String = buildString {
        val pm = ctx.packageManager
        appendLine("Bellion Share for Android ${BuildConfig.VERSION_NAME} (versionCode ${BuildConfig.VERSION_CODE}), ${BuildConfig.APPLICATION_ID}, ${BuildConfig.BUILD_TYPE}")
        appendLine(Blitecore.coreVersion())
        try {
            val installer = if (Build.VERSION.SDK_INT >= 30) pm.getInstallSourceInfo(ctx.packageName).installingPackageName
            else @Suppress("DEPRECATION") pm.getInstallerPackageName(ctx.packageName)
            appendLine("Installed by: ${installer ?: "unknown (sideloaded)"}")
        } catch (_: Exception) {
        }
        appendLine()
        appendLine("Device: ${Build.MANUFACTURER} ${Build.MODEL} (${Build.DEVICE}, product ${Build.PRODUCT}, hardware ${Build.HARDWARE}, board ${Build.BOARD})")
        if (Build.VERSION.SDK_INT >= 31) appendLine("SoC: ${Build.SOC_MANUFACTURER} ${Build.SOC_MODEL}")
        appendLine("ABIs: ${Build.SUPPORTED_ABIS.joinToString()}; CPU cores: ${Runtime.getRuntime().availableProcessors()}")
        val am = ctx.getSystemService(ActivityManager::class.java)
        val mi = ActivityManager.MemoryInfo().also { am.getMemoryInfo(it) }
        appendLine("RAM: ${mi.totalMem shr 20} MB, available ${mi.availMem shr 20} MB, low-RAM device ${am.isLowRamDevice}, memory class ${am.memoryClass} MB")
        appendLine("Android ${Build.VERSION.RELEASE} (API ${Build.VERSION.SDK_INT}), security patch ${Build.VERSION.SECURITY_PATCH}, build ${Build.ID} ${Build.TYPE}")
        appendLine("Fingerprint: ${Build.FINGERPRINT}")
        appendLine()
        val dm = ctx.getSystemService(DisplayManager::class.java)
        for (d in dm.displays) appendDisplay(ctx, d)
        appendLine()
        appendLine("Video decoders (video/avc):")
        val codecs = MediaCodecList(MediaCodecList.ALL_CODECS).codecInfos
        for (ci in codecs) {
            if (ci.isEncoder || MediaFormat.MIMETYPE_VIDEO_AVC !in ci.supportedTypes.map { it.lowercase() }) continue
            val caps = try { ci.getCapabilitiesForType(MediaFormat.MIMETYPE_VIDEO_AVC) } catch (_: Exception) { continue }
            val v = caps.videoCapabilities
            val kind = when {
                ci.isHardwareAccelerated -> "HW"
                ci.isSoftwareOnly -> "SW"
                else -> "?"
            }
            appendLine("  ${ci.name} [$kind${if (ci.isVendor) ", vendor" else ""}${if (ci.isAlias) ", alias of ${ci.canonicalName}" else ""}]")
            appendLine("    sizes ${v.supportedWidths} x ${v.supportedHeights}, align ${v.widthAlignment}x${v.heightAlignment}, " +
                "max instances ${caps.maxSupportedInstances}, bitrate ${v.bitrateRange}")
            val sizes = listOf(640 to 360, 1280 to 720, 1920 to 1080, 2560 to 1440, 3840 to 2160).joinToString { (w, h) ->
                if (!v.isSizeSupported(w, h)) "${h}p no" else {
                    val r = try { v.getAchievableFrameRatesFor(w, h) } catch (_: Exception) { null }
                    "${h}p max ${v.getSupportedFrameRatesFor(w, h).upper.toInt()} fps" + (r?.let { ", measured ${it.lower.toInt()}-${it.upper.toInt()}" } ?: "")
                }
            }
            appendLine("    $sizes")
            appendLine("    low latency ${caps.isFeatureSupported("low-latency")}, adaptive ${caps.isFeatureSupported("adaptive-playback")}")
            appendLine("    profiles: " + caps.profileLevels.joinToString { "${profileName(it.profile)}@${levelName(it.level)}" })
        }
        appendLine("Audio decoders (audio/opus):")
        for (ci in codecs) {
            if (ci.isEncoder || MediaFormat.MIMETYPE_AUDIO_OPUS !in ci.supportedTypes.map { it.lowercase() }) continue
            appendLine("  ${ci.name} [${if (ci.isHardwareAccelerated) "HW" else "SW"}]")
        }
        appendLine()
        val aud = ctx.getSystemService(AudioManager::class.java)
        appendLine("Audio: output ${aud.getProperty(AudioManager.PROPERTY_OUTPUT_SAMPLE_RATE)} Hz, " +
            "${aud.getProperty(AudioManager.PROPERTY_OUTPUT_FRAMES_PER_BUFFER)} frames per buffer, " +
            "low latency ${pm.hasSystemFeature(PackageManager.FEATURE_AUDIO_LOW_LATENCY)}, pro ${pm.hasSystemFeature(PackageManager.FEATURE_AUDIO_PRO)}")
        appendLine("Audio outputs: " + aud.getDevices(AudioManager.GET_DEVICES_OUTPUTS).joinToString { "${deviceType(it.type)} \"${it.productName}\"" })
        appendLine("Picture-in-picture: ${pm.hasSystemFeature(PackageManager.FEATURE_PICTURE_IN_PICTURE)}")
    }

    private fun StringBuilder.appendDisplay(ctx: Context, d: Display) {
        val m = d.mode
        val dens = ctx.resources.displayMetrics
        appendLine("Display ${d.displayId} \"${d.name}\": ${m.physicalWidth}x${m.physicalHeight} @ ${"%.1f".format(m.refreshRate)} Hz, " +
            "density ${dens.densityDpi} dpi (${dens.density}x), modes " +
            d.supportedModes.joinToString { "${it.physicalWidth}x${it.physicalHeight}@${it.refreshRate.toInt()}" } +
            (d.hdrCapabilities?.supportedHdrTypes?.takeIf { it.isNotEmpty() }?.let { ", HDR types ${it.joinToString()}" } ?: ""))
    }

    /** The screen's short side in pixels: the tallest video worth taking. */
    fun screenShortSide(ctx: Context): Int {
        val d = ctx.getSystemService(DisplayManager::class.java).getDisplay(Display.DEFAULT_DISPLAY) ?: return 1080
        return minOf(d.mode.physicalWidth, d.mode.physicalHeight)
    }

    fun deviceType(t: Int) = when (t) {
        AudioDeviceInfo.TYPE_BUILTIN_SPEAKER -> "speaker"
        AudioDeviceInfo.TYPE_BUILTIN_EARPIECE -> "earpiece"
        AudioDeviceInfo.TYPE_WIRED_HEADPHONES -> "wired headphones"
        AudioDeviceInfo.TYPE_WIRED_HEADSET -> "wired headset"
        AudioDeviceInfo.TYPE_BLUETOOTH_A2DP -> "Bluetooth A2DP"
        AudioDeviceInfo.TYPE_BLUETOOTH_SCO -> "Bluetooth SCO"
        AudioDeviceInfo.TYPE_USB_HEADSET -> "USB headset"
        AudioDeviceInfo.TYPE_USB_DEVICE -> "USB device"
        AudioDeviceInfo.TYPE_HDMI -> "HDMI"
        AudioDeviceInfo.TYPE_TELEPHONY -> "telephony"
        26 -> "BLE headset"
        27 -> "BLE speaker"
        else -> "type $t"
    }

    fun profileName(p: Int) = when (p) {
        CodecProfileLevel.AVCProfileBaseline -> "Baseline"
        CodecProfileLevel.AVCProfileConstrainedBaseline -> "CBP"
        CodecProfileLevel.AVCProfileMain -> "Main"
        CodecProfileLevel.AVCProfileExtended -> "Extended"
        CodecProfileLevel.AVCProfileHigh -> "High"
        CodecProfileLevel.AVCProfileConstrainedHigh -> "CHP"
        CodecProfileLevel.AVCProfileHigh10 -> "High10"
        CodecProfileLevel.AVCProfileHigh422 -> "High422"
        CodecProfileLevel.AVCProfileHigh444 -> "High444"
        else -> "p$p"
    }

    fun levelName(l: Int): String {
        val names = mapOf(
            CodecProfileLevel.AVCLevel1 to "1", CodecProfileLevel.AVCLevel1b to "1b", CodecProfileLevel.AVCLevel11 to "1.1",
            CodecProfileLevel.AVCLevel12 to "1.2", CodecProfileLevel.AVCLevel13 to "1.3", CodecProfileLevel.AVCLevel2 to "2",
            CodecProfileLevel.AVCLevel21 to "2.1", CodecProfileLevel.AVCLevel22 to "2.2", CodecProfileLevel.AVCLevel3 to "3",
            CodecProfileLevel.AVCLevel31 to "3.1", CodecProfileLevel.AVCLevel32 to "3.2", CodecProfileLevel.AVCLevel4 to "4",
            CodecProfileLevel.AVCLevel41 to "4.1", CodecProfileLevel.AVCLevel42 to "4.2", CodecProfileLevel.AVCLevel5 to "5",
            CodecProfileLevel.AVCLevel51 to "5.1", CodecProfileLevel.AVCLevel52 to "5.2", CodecProfileLevel.AVCLevel6 to "6",
            CodecProfileLevel.AVCLevel61 to "6.1", CodecProfileLevel.AVCLevel62 to "6.2",
        )
        return names[l] ?: "l$l"
    }
}
