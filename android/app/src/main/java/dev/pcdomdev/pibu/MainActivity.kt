package dev.pcdomdev.pibu

import android.Manifest
import android.app.Activity
import android.app.DownloadManager
import android.content.ClipData
import android.content.ClipboardManager
import android.content.Context
import android.content.Intent
import android.content.pm.PackageManager
import android.graphics.Color
import android.net.Uri
import android.os.Build
import android.os.Bundle
import android.view.View
import android.webkit.JavascriptInterface
import android.webkit.ValueCallback
import android.webkit.WebChromeClient
import android.webkit.WebView
import androidx.documentfile.provider.DocumentFile
import dev.pcdomdev.pibu.bridge.Bridge
import org.json.JSONArray
import org.json.JSONObject

class MainActivity : Activity() {
    private lateinit var web: WebView
    private var pendingHotspot = false
    private var fileCb: ValueCallback<Array<Uri>>? = null

    /** What another app shared with us, waiting for the page to pick it up ("" = nothing). */
    @Volatile private var pendingShare = ""

    companion object {
        const val REQ_FILES = 1
        const val REQ_TREE = 2
        const val REQ_PERM = 3
        const val REQ_IMG = 4
        const val REQ_DEST = 5
    }

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        if (Build.VERSION.SDK_INT >= 33 && checkSelfPermission(Manifest.permission.POST_NOTIFICATIONS) != PackageManager.PERMISSION_GRANTED) {
            requestPermissions(arrayOf(Manifest.permission.POST_NOTIFICATIONS), 99)
        }
        val url = Core.start(this)
        web = WebView(this).apply {
            setBackgroundColor(Color.parseColor("#15171C"))
            settings.javaScriptEnabled = true
            settings.domStorageEnabled = true
            settings.mediaPlaybackRequiresUserGesture = false
            // fit the screen exactly: no zoom, no panning, no font scaling
            settings.useWideViewPort = true
            settings.loadWithOverviewMode = true
            settings.setSupportZoom(false)
            settings.builtInZoomControls = false
            settings.displayZoomControls = false
            settings.textZoom = 100
            overScrollMode = View.OVER_SCROLL_NEVER
            isVerticalScrollBarEnabled = false
            isHorizontalScrollBarEnabled = false
            webChromeClient = object : WebChromeClient() {
                // lets <input type="file"> work (profile photo)
                override fun onShowFileChooser(
                    w: WebView?, cb: ValueCallback<Array<Uri>>?, params: WebChromeClient.FileChooserParams?
                ): Boolean {
                    fileCb?.onReceiveValue(null)
                    fileCb = cb
                    return try {
                        startActivityForResult(params!!.createIntent(), REQ_IMG)
                        true
                    } catch (e: Exception) {
                        fileCb = null
                        false
                    }
                }
            }
            addJavascriptInterface(Js(), "PibuAndroid")
        }
        setContentView(web)
        web.loadUrl(url)
        handleShare(intent)
    }

    // on screen = reachable; in the background a phone is offline unless "stay online" is on
    override fun onStart() {
        super.onStart()
        Bridge.setActive(true)
    }

    override fun onStop() {
        Bridge.setActive(false)
        super.onStop()
    }

    override fun onNewIntent(intent: Intent?) {
        super.onNewIntent(intent)
        setIntent(intent)
        handleShare(intent)
    }

    @Suppress("DEPRECATION")
    private fun streamsOf(i: Intent): List<Uri> =
        if (Build.VERSION.SDK_INT >= 33) i.getParcelableArrayListExtra(Intent.EXTRA_STREAM, Uri::class.java) ?: emptyList()
        else i.getParcelableArrayListExtra<Uri>(Intent.EXTRA_STREAM) ?: emptyList()

    @Suppress("DEPRECATION")
    private fun streamOf(i: Intent): Uri? =
        if (Build.VERSION.SDK_INT >= 33) i.getParcelableExtra(Intent.EXTRA_STREAM, Uri::class.java)
        else i.getParcelableExtra<Uri>(Intent.EXTRA_STREAM)

    /** Share menu: files go straight into the send list, plain text is handed to the page. */
    private fun handleShare(i: Intent?) {
        if (i == null || (i.action != Intent.ACTION_SEND && i.action != Intent.ACTION_SEND_MULTIPLE)) return
        val uris = ArrayList<Uri>()
        if (i.action == Intent.ACTION_SEND) streamOf(i)?.let { uris.add(it) } else uris.addAll(streamsOf(i))
        val clip = i.clipData
        if (uris.isEmpty() && clip != null) {
            for (k in 0 until clip.itemCount) clip.getItemAt(k).uri?.let { uris.add(it) }
        }
        if (uris.isNotEmpty()) {
            val items = JSONArray()
            uris.forEach { items.put(it.toString()) }
            Bridge.addItems(items.toString())
            pendingShare = JSONObject().put("files", uris.size).toString()
        } else {
            val text = i.getCharSequenceExtra(Intent.EXTRA_TEXT)?.toString()
                ?: clip?.takeIf { it.itemCount > 0 }?.getItemAt(0)?.text?.toString() ?: ""
            if (text.isNotBlank()) pendingShare = JSONObject().put("text", text).toString()
        }
        i.action = null // handled: a recreated activity must not share the same thing twice
    }

    private fun js(code: String) = runOnUiThread { web.evaluateJavascript(code, null) }

    inner class Js {
        @JavascriptInterface fun pickFiles() = runOnUiThread {
            startActivityForResult(Intent(Intent.ACTION_OPEN_DOCUMENT).apply {
                addCategory(Intent.CATEGORY_OPENABLE)
                type = "*/*"
                putExtra(Intent.EXTRA_ALLOW_MULTIPLE, true)
            }, REQ_FILES)
        }

        @JavascriptInterface fun pickFolder() = runOnUiThread {
            startActivityForResult(Intent(Intent.ACTION_OPEN_DOCUMENT_TREE), REQ_TREE)
        }

        /** The page asks what was shared with us from another app; returns JSON once, then "". */
        @JavascriptInterface fun takeShare(): String {
            val r = pendingShare
            pendingShare = ""
            return r
        }

        @JavascriptInterface fun copy(text: String) = runOnUiThread {
            (getSystemService(Context.CLIPBOARD_SERVICE) as ClipboardManager)
                .setPrimaryClip(ClipData.newPlainText("P.I.B.U.", text))
        }

        @JavascriptInterface fun paste(): String {
            val cm = getSystemService(Context.CLIPBOARD_SERVICE) as ClipboardManager
            return cm.primaryClip?.takeIf { it.itemCount > 0 }?.getItemAt(0)?.coerceToText(this@MainActivity)?.toString() ?: ""
        }

        @JavascriptInterface fun openFolder(path: String) = runOnUiThread {
            try {
                if (path.startsWith("content://")) {
                    startActivity(Intent(Intent.ACTION_VIEW).setDataAndType(Uri.parse(path), "vnd.android.document/directory")
                        .addFlags(Intent.FLAG_ACTIVITY_NEW_TASK or Intent.FLAG_GRANT_READ_URI_PERMISSION))
                } else {
                    startActivity(Intent(DownloadManager.ACTION_VIEW_DOWNLOADS).addFlags(Intent.FLAG_ACTIVITY_NEW_TASK))
                }
            } catch (_: Exception) {
                try { startActivity(Intent(DownloadManager.ACTION_VIEW_DOWNLOADS).addFlags(Intent.FLAG_ACTIVITY_NEW_TASK)) } catch (_: Exception) {}
            }
        }

        @JavascriptInterface fun pickDest() = runOnUiThread {
            startActivityForResult(Intent(Intent.ACTION_OPEN_DOCUMENT_TREE).addFlags(
                Intent.FLAG_GRANT_READ_URI_PERMISSION or Intent.FLAG_GRANT_WRITE_URI_PERMISSION or
                    Intent.FLAG_GRANT_PERSISTABLE_URI_PERMISSION or Intent.FLAG_GRANT_PREFIX_URI_PERMISSION), REQ_DEST)
        }

        @JavascriptInterface fun startHotspot() = runOnUiThread { hotspotWithPermission() }

        @JavascriptInterface fun stopHotspot() = runOnUiThread { Hotspot.stop() }
    }

    private fun hotspotPermission() =
        if (Build.VERSION.SDK_INT >= 33) Manifest.permission.NEARBY_WIFI_DEVICES else Manifest.permission.ACCESS_FINE_LOCATION

    private fun hotspotWithPermission() {
        if (checkSelfPermission(hotspotPermission()) == PackageManager.PERMISSION_GRANTED) {
            runHotspot()
        } else {
            pendingHotspot = true
            requestPermissions(arrayOf(hotspotPermission()), REQ_PERM)
        }
    }

    private fun runHotspot() {
        Hotspot.start(this) { ok, ssid, pass, err ->
            val o = JSONObject().put("ok", ok).put("ssid", ssid).put("pass", pass).put("err", err)
            js("window.onHotspot&&window.onHotspot($o)")
        }
    }

    override fun onRequestPermissionsResult(code: Int, perms: Array<out String>, results: IntArray) {
        super.onRequestPermissionsResult(code, perms, results)
        if (code == REQ_PERM && pendingHotspot) {
            pendingHotspot = false
            if (results.isNotEmpty() && results[0] == PackageManager.PERMISSION_GRANTED) runHotspot()
            else js("window.onHotspot&&window.onHotspot({ok:false,err:'permission'})")
        }
    }

    @Deprecated("Deprecated in Java")
    override fun onActivityResult(requestCode: Int, resultCode: Int, data: Intent?) {
        super.onActivityResult(requestCode, resultCode, data)
        if (requestCode == REQ_IMG) {
            fileCb?.onReceiveValue(WebChromeClient.FileChooserParams.parseResult(resultCode, data))
            fileCb = null
            return
        }
        if (resultCode != RESULT_OK || data == null) return
        if (requestCode == REQ_DEST) {
            val uri = data.data ?: return
            try {
                contentResolver.takePersistableUriPermission(
                    uri, Intent.FLAG_GRANT_READ_URI_PERMISSION or Intent.FLAG_GRANT_WRITE_URI_PERMISSION)
            } catch (_: Exception) {}
            val name = DocumentFile.fromTreeUri(this, uri)?.name ?: ""
            val o = JSONObject().put("uri", uri.toString()).put("name", name)
            js("window.onDest&&window.onDest($o)")
            return
        }
        val items = JSONArray()
        when (requestCode) {
            REQ_FILES -> {
                val clip = data.clipData
                if (clip != null) for (i in 0 until clip.itemCount) items.put(clip.getItemAt(i).uri.toString())
                else data.data?.let { items.put(it.toString()) }
            }
            REQ_TREE -> data.data?.let { items.put(it.toString()) }
        }
        if (items.length() > 0) Bridge.addItems(items.toString())
    }

    @Deprecated("Deprecated in Java")
    override fun onBackPressed() {
        web.evaluateJavascript("window.__androidBack?window.__androidBack():false") {
            if (it != "true") moveTaskToBack(true)
        }
    }
}
