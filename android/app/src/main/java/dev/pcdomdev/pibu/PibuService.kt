package dev.pcdomdev.pibu

import android.app.Service
import android.content.Context
import android.content.Intent
import android.content.pm.ServiceInfo
import android.net.wifi.WifiManager
import android.os.IBinder
import android.os.PowerManager
import dev.pcdomdev.pibu.bridge.Bridge

/** Keeps the process, CPU and Wi-Fi awake while files are being exchanged. */
class PibuService : Service() {
    private var wake: PowerManager.WakeLock? = null
    private var wifi: WifiManager.WifiLock? = null
    private var multicast: WifiManager.MulticastLock? = null

    override fun onBind(intent: Intent?): IBinder? = null

    override fun onStartCommand(intent: Intent?, flags: Int, startId: Int): Int {
        startForeground(1, Notify.running(this), ServiceInfo.FOREGROUND_SERVICE_TYPE_DATA_SYNC)
        if (wake == null) {
            wake = (getSystemService(Context.POWER_SERVICE) as PowerManager)
                .newWakeLock(PowerManager.PARTIAL_WAKE_LOCK, "pibu:transfer").apply { acquire() }
            val wm = applicationContext.getSystemService(Context.WIFI_SERVICE) as WifiManager
            wifi = wm.createWifiLock(WifiManager.WIFI_MODE_FULL_HIGH_PERF, "pibu:wifi").apply { acquire() }
            multicast = wm.createMulticastLock("pibu:mc").apply { acquire() }
        }
        return START_NOT_STICKY
    }

    /** The app was swiped away: tell friends we are gone instead of leaving them waiting. */
    override fun onTaskRemoved(rootIntent: Intent?) {
        Bridge.shutdown()
        stopSelf()
        super.onTaskRemoved(rootIntent)
    }

    override fun onDestroy() {
        wake?.takeIf { it.isHeld }?.release()
        wifi?.takeIf { it.isHeld }?.release()
        multicast?.takeIf { it.isHeld }?.release()
        wake = null; wifi = null; multicast = null
        super.onDestroy()
    }
}
