package dev.pcdomdev.pibu

import android.app.Notification
import android.app.NotificationChannel
import android.app.NotificationManager
import android.app.PendingIntent
import android.content.Context
import android.content.Intent
import java.util.Locale

object Notify {
    const val RUN = "pibu_run"
    const val DONE = "pibu_done"

    fun init(ctx: Context) {
        val nm = ctx.getSystemService(NotificationManager::class.java)
        nm.createNotificationChannel(NotificationChannel(RUN, "P.I.B.U.", NotificationManager.IMPORTANCE_LOW))
        nm.createNotificationChannel(NotificationChannel(DONE, "Transfers", NotificationManager.IMPORTANCE_DEFAULT))
    }

    private fun open(ctx: Context) = PendingIntent.getActivity(
        ctx, 0, Intent(ctx, MainActivity::class.java), PendingIntent.FLAG_IMMUTABLE or PendingIntent.FLAG_UPDATE_CURRENT
    )

    fun running(ctx: Context): Notification {
        val ru = Locale.getDefault().language == "ru"
        return Notification.Builder(ctx, RUN)
            .setSmallIcon(android.R.drawable.stat_sys_download)
            .setContentTitle("P.I.B.U.")
            .setContentText(if (ru) "P.I.B.U. работает" else "P.I.B.U. is running")
            .setContentIntent(open(ctx)).setOngoing(true).build()
    }

    fun done(ctx: Context, who: String) {
        val ru = Locale.getDefault().language == "ru"
        val text = (if (who.isNotEmpty()) "$who: " else "") + (if (ru) "передача завершена" else "transfer complete")
        val n = Notification.Builder(ctx, DONE)
            .setSmallIcon(android.R.drawable.stat_sys_download_done)
            .setContentTitle("P.I.B.U.").setContentText(text)
            .setContentIntent(open(ctx)).setAutoCancel(true).build()
        try { ctx.getSystemService(NotificationManager::class.java).notify(2, n) } catch (_: Exception) {}
    }

    fun message(ctx: Context, who: String) {
        val ru = Locale.getDefault().language == "ru"
        val text = (if (who.isNotEmpty()) "$who: " else "") + (if (ru) "новое сообщение" else "new message")
        val n = Notification.Builder(ctx, DONE)
            .setSmallIcon(android.R.drawable.stat_notify_chat)
            .setContentTitle("P.I.B.U.").setContentText(text)
            .setContentIntent(open(ctx)).setAutoCancel(true).build()
        try { ctx.getSystemService(NotificationManager::class.java).notify(3, n) } catch (_: Exception) {}
    }
}
