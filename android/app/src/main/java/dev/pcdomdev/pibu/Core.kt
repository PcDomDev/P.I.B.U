package dev.pcdomdev.pibu

import android.content.Context
import android.content.Intent
import android.os.Handler
import android.os.Looper
import androidx.core.content.ContextCompat
import dev.pcdomdev.pibu.bridge.Bridge
import dev.pcdomdev.pibu.bridge.Notifier
import org.json.JSONArray
import org.json.JSONObject
import java.io.File
import java.net.Inet4Address
import java.net.NetworkInterface

/** Starts the Go engine once per process and keeps the foreground service in sync. */
object Core {
    @Volatile var url: String? = null
    private var serviceOn = false
    private val main = Handler(Looper.getMainLooper())

    @Synchronized
    fun start(ctx: Context): String {
        url?.let { return it }
        val app = ctx.applicationContext
        val ui = File(app.filesDir, "ui").apply { mkdirs() }
        for (n in app.assets.list("ui") ?: emptyArray()) {
            app.assets.open("ui/$n").use { i -> File(ui, n).outputStream().use { o -> i.copyTo(o) } }
        }
        val data = File(app.filesDir, "data").apply { mkdirs() }
        Notify.init(app)
        val u = Bridge.start(data.absolutePath, ui.absolutePath, StorageImpl(app), object : Notifier {
            override fun notify(kind: String, who: String) =
                if (kind == "msg") Notify.message(app, who) else Notify.done(app, who)
        })
        url = u
        watch(app)
        return u
    }

    private fun netJson(): String {
        val addrs = JSONArray()
        val bcast = JSONArray()
        try {
            for (ni in NetworkInterface.getNetworkInterfaces()) {
                if (!ni.isUp || ni.isLoopback) continue
                for (ia in ni.interfaceAddresses) {
                    val a = ia.address
                    if (a is Inet4Address && !a.isLinkLocalAddress) {
                        addrs.put(a.hostAddress)
                        ia.broadcast?.hostAddress?.let { bcast.put(it) }
                    }
                }
            }
        } catch (_: Exception) {}
        return JSONObject().put("addrs", addrs).put("bcast", bcast).toString()
    }

    private fun watch(app: Context) {
        main.post(object : Runnable {
            override fun run() {
                try {
                    Bridge.setNetInfo(netJson())
                    val active = Bridge.sessionActive()
                    if (active && !serviceOn) {
                        ContextCompat.startForegroundService(app, Intent(app, PibuService::class.java))
                        serviceOn = true
                    } else if (!active && serviceOn) {
                        app.stopService(Intent(app, PibuService::class.java))
                        serviceOn = false
                    }
                } catch (_: Exception) {
                    // starting a foreground service can be refused while the app is in the background
                }
                main.postDelayed(this, 2000)
            }
        })
    }
}
