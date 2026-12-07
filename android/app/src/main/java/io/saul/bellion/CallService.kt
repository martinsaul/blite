package io.saul.bellion

import android.app.Notification
import android.app.NotificationChannel
import android.app.NotificationManager
import android.app.PendingIntent
import android.app.Service
import android.content.Context
import android.content.Intent
import android.content.pm.ServiceInfo
import android.net.wifi.WifiManager
import android.os.IBinder
import android.os.PowerManager

/**
 * The foreground service (mediaPlayback) of a call: it keeps the process
 * and the sound going while the app is in the background, with a
 * notification that opens the call or leaves it. It also holds a partial
 * wake lock and a Wi-Fi lock, so the CPU and Wi-Fi don't doze mid-call.
 */
class CallService : Service() {
    private var wake: PowerManager.WakeLock? = null
    private var wifi: WifiManager.WifiLock? = null

    override fun onBind(intent: Intent?): IBinder? = null

    override fun onStartCommand(intent: Intent?, flags: Int, startId: Int): Int {
        val call = (application as BellionApp).call
        if (intent?.action == ACTION_LEAVE) {
            AppLog.i(TAG, "leave from the notification")
            call.leave("notification")
            stopSelf()
            return START_NOT_STICKY
        }
        if (call.phase == Call.Phase.Idle) { // started for a call that has ended
            stopSelf()
            return START_NOT_STICKY
        }
        startForeground(NOTIFICATION, notification(call), ServiceInfo.FOREGROUND_SERVICE_TYPE_MEDIA_PLAYBACK)
        if (wake == null) {
            wake = getSystemService(PowerManager::class.java).newWakeLock(PowerManager.PARTIAL_WAKE_LOCK, "bellion:call").apply {
                setReferenceCounted(false)
                acquire(12 * 60 * 60 * 1000L)
            }
            @Suppress("DEPRECATION")
            wifi = getSystemService(WifiManager::class.java).createWifiLock(WifiManager.WIFI_MODE_FULL_LOW_LATENCY, "bellion:call").apply {
                setReferenceCounted(false)
                acquire()
            }
            AppLog.i(TAG, "call service started")
        }
        return START_NOT_STICKY
    }

    private fun notification(call: Call): Notification {
        val nm = getSystemService(NotificationManager::class.java)
        nm.createNotificationChannel(NotificationChannel(CHANNEL, "Calls", NotificationManager.IMPORTANCE_LOW).apply {
            description = "Shown while you're in a room, so its sound keeps playing in the background."
            setShowBadge(false)
        })
        val open = PendingIntent.getActivity(this, 0, Intent(this, MainActivity::class.java).addFlags(Intent.FLAG_ACTIVITY_SINGLE_TOP),
            PendingIntent.FLAG_IMMUTABLE)
        val leave = PendingIntent.getService(this, 1, Intent(this, CallService::class.java).setAction(ACTION_LEAVE), PendingIntent.FLAG_IMMUTABLE)
        return Notification.Builder(this, CHANNEL)
            .setSmallIcon(R.drawable.ic_notification)
            .setContentTitle("In room ${call.displayCode}")
            .setContentText(if (call.e2ee) "End-to-end encrypted. Tap to open." else "Tap to open.")
            .setContentIntent(open)
            .setOngoing(true)
            .setCategory(Notification.CATEGORY_CALL)
            .setColor(getColor(R.color.bellion_blue))
            .addAction(Notification.Action.Builder(null, "Leave", leave).build())
            .setForegroundServiceBehavior(Notification.FOREGROUND_SERVICE_IMMEDIATE)
            .build()
    }

    override fun onDestroy() {
        wake?.let { if (it.isHeld) it.release() }
        wifi?.let { if (it.isHeld) it.release() }
        wake = null
        wifi = null
        AppLog.i(TAG, "call service stopped")
        super.onDestroy()
    }

    override fun onTaskRemoved(rootIntent: Intent?) {
        // Swiped away from recents: the call ends with the app.
        AppLog.i(TAG, "task removed: leaving")
        (application as BellionApp).call.leave("task removed")
        stopSelf()
    }

    companion object {
        private const val TAG = "BellionService"
        private const val CHANNEL = "call"
        private const val NOTIFICATION = 1
        const val ACTION_LEAVE = "io.saul.bellion.LEAVE"

        fun start(ctx: Context) {
            try {
                ctx.startForegroundService(Intent(ctx, CallService::class.java))
            } catch (e: Exception) {
                AppLog.w(TAG, "can't start the call service", e)
            }
        }

        fun stop(ctx: Context) {
            ctx.stopService(Intent(ctx, CallService::class.java))
        }
    }
}
