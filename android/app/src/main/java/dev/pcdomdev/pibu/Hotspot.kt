package dev.pcdomdev.pibu

import android.annotation.SuppressLint
import android.content.Context
import android.net.wifi.WifiManager
import android.os.Build
import android.os.Handler
import android.os.Looper

/** Creates a local-only Wi-Fi network (no internet) that other devices can join. */
object Hotspot {
    private var reservation: WifiManager.LocalOnlyHotspotReservation? = null

    @SuppressLint("MissingPermission", "NewApi")
    fun start(ctx: Context, cb: (ok: Boolean, ssid: String, pass: String, err: String) -> Unit) {
        val wm = ctx.applicationContext.getSystemService(Context.WIFI_SERVICE) as WifiManager
        stop()
        try {
            wm.startLocalOnlyHotspot(object : WifiManager.LocalOnlyHotspotCallback() {
                override fun onStarted(r: WifiManager.LocalOnlyHotspotReservation) {
                    reservation = r
                    var ssid = ""
                    var pass = ""
                    if (Build.VERSION.SDK_INT >= 30) {
                        val c = r.softApConfiguration
                        @Suppress("DEPRECATION")
                        ssid = c.ssid ?: (if (Build.VERSION.SDK_INT >= 33) String(c.wifiSsid?.bytes ?: ByteArray(0)) else "")
                        pass = c.passphrase ?: ""
                    } else {
                        @Suppress("DEPRECATION")
                        val c = r.wifiConfiguration
                        ssid = c?.SSID ?: ""
                        pass = c?.preSharedKey ?: ""
                    }
                    cb(true, ssid.trim('"'), pass.trim('"'), "")
                }
                override fun onStopped() {}
                override fun onFailed(reason: Int) = cb(false, "", "", "failed:$reason")
            }, Handler(Looper.getMainLooper()))
        } catch (e: Exception) {
            cb(false, "", "", e.message ?: "error")
        }
    }

    fun stop() {
        try { reservation?.close() } catch (_: Exception) {}
        reservation = null
    }
}
