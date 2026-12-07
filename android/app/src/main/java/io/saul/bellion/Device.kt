package io.saul.bellion

import android.content.Context
import android.content.Intent
import android.content.IntentFilter
import android.net.ConnectivityManager
import android.net.LinkProperties
import android.net.Network
import android.net.NetworkCapabilities
import android.os.BatteryManager
import android.os.Debug
import android.os.PowerManager
import android.os.SystemClock
import android.telephony.TelephonyManager
import org.json.JSONObject
import java.io.File

/** What the device says each second: battery, heat, CPU, memory, network. */
class Device(private val ctx: Context) {
    private val power = ctx.getSystemService(PowerManager::class.java)
    private val tel = ctx.getSystemService(TelephonyManager::class.java)
    private var cpuPrev = 0L
    private var cpuAt = 0L

    /** Adds the device's fields (tickIn in the core) to o. */
    fun fill(o: JSONObject, net: Net) {
        val bat = ctx.registerReceiver(null, IntentFilter(Intent.ACTION_BATTERY_CHANGED))
        if (bat != null) {
            val scale = maxOf(1, bat.getIntExtra(BatteryManager.EXTRA_SCALE, 100))
            o.put("battery", 100 * bat.getIntExtra(BatteryManager.EXTRA_LEVEL, 0) / scale)
            o.put("battTemp", bat.getIntExtra(BatteryManager.EXTRA_TEMPERATURE, 0))
            o.put("charging", bat.getIntExtra(BatteryManager.EXTRA_PLUGGED, 0) != 0)
        }
        o.put("powerSave", power.isPowerSaveMode)
        o.put("thermal", power.currentThermalStatus)
        o.put("cpu", cpuPercent())
        val rt = Runtime.getRuntime()
        o.put("javaMB", (rt.totalMemory() - rt.freeMemory()) shr 20)
        o.put("nativeMB", Debug.getNativeHeapAllocatedSize() shr 20)
        o.put("rssMB", rssKB() shr 10)
        o.put("net", net.kind)
        o.put("netDesc", net.desc)
        o.put("downKbps", net.downKbps)
        o.put("metered", net.metered)
        o.put("signalDbm", net.signalDbm)
        o.put("signalBars", if (net.kind == NET_CELL) cellBars() else -1)
    }

    /** The app's CPU since the last call, percent of one core. */
    private fun cpuPercent(): Int {
        val ticks = try {
            val f = File("/proc/self/stat").readText()
            val rest = f.substring(f.lastIndexOf(')') + 2).split(' ')
            rest[11].toLong() + rest[12].toLong() // utime, stime (fields 14, 15)
        } catch (_: Exception) {
            return 0
        }
        val now = SystemClock.elapsedRealtime()
        val pct = if (cpuAt == 0L) 0 else ((ticks - cpuPrev) * 10 * 1000 / maxOf(1, now - cpuAt) / 10).toInt() // 100 Hz ticks
        cpuPrev = ticks
        cpuAt = now
        return pct
    }

    private fun rssKB(): Long = try {
        File("/proc/self/status").useLines { l -> l.first { it.startsWith("VmRSS:") }.filter { it.isDigit() }.toLong() }
    } catch (_: Exception) {
        0
    }

    private fun cellBars(): Int = try {
        tel.signalStrength?.level ?: -1
    } catch (_: Exception) {
        -1
    }

    /** The network as the system describes it. */
    data class Net(val kind: Int, val desc: String, val downKbps: Int, val metered: Boolean, val signalDbm: Int)

    companion object {
        // metrics.Net*
        const val NET_NONE = 0
        const val NET_WIFI = 1
        const val NET_CELL = 2
        const val NET_ETHERNET = 3
        const val NET_OTHER = 4
        val NONE = Net(NET_NONE, "none", 0, false, 0)
    }
}

/**
 * Follows the default network: tells the core when it changes (Wi-Fi to
 * mobile data and back, so connections restart ICE at once) and keeps the
 * current one for the per-second readings and the UI.
 */
class NetworkWatch(ctx: Context, private val onChange: (Device.Net, Boolean) -> Unit) {
    private val cm = ctx.getSystemService(ConnectivityManager::class.java)
    @Volatile var current: Device.Net = Device.NONE
        private set
    private var network: Network? = null

    private val cb = object : ConnectivityManager.NetworkCallback() {
        override fun onAvailable(n: Network) {
            val switched = network != null && network != n
            network = n
            update(n, cm.getNetworkCapabilities(n), switched || current.kind == Device.NET_NONE)
        }

        override fun onCapabilitiesChanged(n: Network, caps: NetworkCapabilities) {
            if (n == network) update(n, caps, false)
        }

        override fun onLinkPropertiesChanged(n: Network, lp: LinkProperties) {
            AppLog.d(TAG, "link properties of ${describe(current)}: ${lp.interfaceName}, ${lp.linkAddresses.size} addresses")
        }

        override fun onLost(n: Network) {
            if (n != network) return
            network = null
            current = Device.NONE
            AppLog.i(TAG, "network lost")
            onChange(current, true)
        }
    }

    fun start() {
        cm.registerDefaultNetworkCallback(cb)
    }

    private fun update(n: Network, caps: NetworkCapabilities?, changed: Boolean) {
        val kind = when {
            caps == null -> Device.NET_OTHER
            caps.hasTransport(NetworkCapabilities.TRANSPORT_WIFI) -> Device.NET_WIFI
            caps.hasTransport(NetworkCapabilities.TRANSPORT_CELLULAR) -> Device.NET_CELL
            caps.hasTransport(NetworkCapabilities.TRANSPORT_ETHERNET) -> Device.NET_ETHERNET
            else -> Device.NET_OTHER
        }
        val desc = when (kind) {
            Device.NET_WIFI -> "wifi"
            Device.NET_CELL -> "cellular"
            Device.NET_ETHERNET -> "ethernet"
            else -> "other"
        } + (if (caps?.hasTransport(NetworkCapabilities.TRANSPORT_VPN) == true) "+vpn" else "")
        val sig = caps?.signalStrength?.takeIf { it != NetworkCapabilities.SIGNAL_STRENGTH_UNSPECIFIED } ?: 0
        val net = Device.Net(kind, desc, caps?.linkDownstreamBandwidthKbps ?: 0,
            caps?.hasCapability(NetworkCapabilities.NET_CAPABILITY_NOT_METERED) == false, sig)
        val was = current
        current = net
        if (changed || was.kind != net.kind) {
            AppLog.i(TAG, "network now ${describe(net)} (was ${describe(was)})")
            onChange(net, true)
        } else if (was != net) {
            onChange(net, false)
        }
    }

    fun describe(n: Device.Net) = if (n.kind == Device.NET_NONE) "none" else
        "${n.desc}, down ${n.downKbps} kbps${if (n.metered) ", metered" else ""}${if (n.signalDbm != 0) ", ${n.signalDbm} dBm" else ""}"

    companion object {
        private const val TAG = "BellionNet"
    }
}
