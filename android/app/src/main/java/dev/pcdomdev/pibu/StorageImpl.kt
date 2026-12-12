package dev.pcdomdev.pibu

import android.content.ContentValues
import android.content.Context
import android.net.Uri
import android.provider.DocumentsContract
import android.provider.MediaStore
import android.webkit.MimeTypeMap
import androidx.documentfile.provider.DocumentFile
import dev.pcdomdev.pibu.bridge.Storage
import org.json.JSONArray
import org.json.JSONObject
import java.util.concurrent.ConcurrentHashMap

/** Reads picked documents through SAF and writes received files into Download/PIBU via MediaStore. */
class StorageImpl(private val ctx: Context) : Storage {
    private val cr = ctx.contentResolver
    private val handles = ConcurrentHashMap<String, Uri>()
    private val docs = ConcurrentHashMap<String, DocumentFile>()   // folder chosen by the user (SAF)
    private val finalNames = ConcurrentHashMap<String, String>()

    private fun isTree(dest: String) = dest.startsWith("content://")

    private fun doc(item: String): DocumentFile? {
        val u = Uri.parse(item)
        return if (DocumentsContract.isTreeUri(u)) DocumentFile.fromTreeUri(ctx, u) else DocumentFile.fromSingleUri(ctx, u)
    }

    override fun name(item: String): String = doc(item)?.name ?: "file"

    override fun expand(item: String): String {
        val d = doc(item) ?: throw Exception("not found")
        val out = JSONArray()
        val base = d.name ?: "item"
        if (d.isDirectory) walk(d, base, out)
        else out.put(JSONObject().put("p", base).put("s", d.length()).put("id", d.uri.toString()))
        return out.toString()
    }

    private fun walk(dir: DocumentFile, prefix: String, out: JSONArray) {
        for (c in dir.listFiles()) {
            val n = c.name ?: continue
            if (c.isDirectory) walk(c, "$prefix/$n", out)
            else out.put(JSONObject().put("p", "$prefix/$n").put("s", c.length()).put("id", c.uri.toString()))
        }
    }

    override fun openRead(id: String): Long =
        (cr.openFileDescriptor(Uri.parse(id), "r") ?: throw Exception("open failed")).detachFd().toLong()

    override fun prepare(dest: String) {}

    private fun base(dest: String) = dest.trim('/') + "/"

    private fun exists(dest: String, name: String, isDir: Boolean): Boolean {
        val b = base(dest)
        val sel: String
        val args: Array<String>
        if (isDir) {
            sel = "${MediaStore.MediaColumns.RELATIVE_PATH} = ? OR ${MediaStore.MediaColumns.RELATIVE_PATH} LIKE ?"
            args = arrayOf("$b$name/", "$b$name/%")
        } else {
            sel = "${MediaStore.MediaColumns.DISPLAY_NAME} = ? AND ${MediaStore.MediaColumns.RELATIVE_PATH} = ?"
            args = arrayOf(name, b)
        }
        return cr.query(MediaStore.Downloads.EXTERNAL_CONTENT_URI, arrayOf(MediaStore.MediaColumns._ID), sel, args, null)
            ?.use { it.count > 0 } ?: false
    }

    private fun existsTree(root: DocumentFile, name: String, isDir: Boolean) =
        root.findFile(name) != null || (!isDir && root.findFile("$name.part") != null)

    override fun uniqueTop(dest: String, name: String, isDir: Boolean): String {
        val root = if (isTree(dest)) DocumentFile.fromTreeUri(ctx, Uri.parse(dest)) else null
        fun taken(n: String): Boolean = if (root != null) existsTree(root, n, isDir) else exists(dest, n, isDir)
        if (!taken(name)) return name
        val dot = name.lastIndexOf('.')
        val stem = if (isDir || dot <= 0) name else name.substring(0, dot)
        val ext = if (isDir || dot <= 0) "" else name.substring(dot)
        for (i in 1..999) {
            val n = "$stem ($i)$ext"
            if (!taken(n)) return n
        }
        return name
    }

    override fun create(dest: String, rel: String): String {
        if (isTree(dest)) {
            var dir = DocumentFile.fromTreeUri(ctx, Uri.parse(dest)) ?: throw Exception("folder unavailable")
            val ps = rel.split("/")
            for (p in ps.dropLast(1)) {
                dir = dir.findFile(p)?.takeIf { it.isDirectory } ?: dir.createDirectory(p) ?: throw Exception("cannot create folder")
            }
            val fname = ps.last()
            val f = dir.createFile("application/octet-stream", "$fname.part") ?: throw Exception("create failed")
            val h = f.uri.toString()
            docs[h] = f
            finalNames[h] = fname
            return h
        }
        val parts = rel.split("/")
        val fname = parts.last()
        val dirs = parts.dropLast(1)
        val relPath = base(dest) + (if (dirs.isEmpty()) "" else dirs.joinToString("/") + "/")
        val ext = fname.substringAfterLast('.', "")
        val mime = MimeTypeMap.getSingleton().getMimeTypeFromExtension(ext.lowercase()) ?: "application/octet-stream"
        val v = ContentValues().apply {
            put(MediaStore.MediaColumns.DISPLAY_NAME, fname)
            put(MediaStore.MediaColumns.MIME_TYPE, mime)
            put(MediaStore.MediaColumns.RELATIVE_PATH, relPath)
            put(MediaStore.MediaColumns.IS_PENDING, 1)
        }
        val uri = cr.insert(MediaStore.Downloads.EXTERNAL_CONTENT_URI, v) ?: throw Exception("create failed")
        val h = uri.toString()
        handles[h] = uri
        return h
    }

    override fun openWrite(handle: String): Long {
        val uri = docs[handle]?.uri ?: handles[handle] ?: throw Exception("bad handle")
        return (cr.openFileDescriptor(uri, "w") ?: throw Exception("open failed")).detachFd().toLong()
    }

    override fun commit(handle: String) {
        docs[handle]?.let { d ->
            if (!d.renameTo(finalNames[handle] ?: throw Exception("bad handle"))) throw Exception("rename failed")
            return
        }
        val uri = handles[handle] ?: throw Exception("bad handle")
        cr.update(uri, ContentValues().apply { put(MediaStore.MediaColumns.IS_PENDING, 0) }, null, null)
    }

    override fun abort(handle: String, keepPartial: Boolean) {
        docs[handle]?.let { d ->
            if (!keepPartial) d.delete()
            return
        }
        val uri = handles[handle] ?: return
        if (keepPartial) {
            val n = cr.query(uri, arrayOf(MediaStore.MediaColumns.DISPLAY_NAME), null, null, null)
                ?.use { if (it.moveToFirst()) it.getString(0) else null }
            cr.update(uri, ContentValues().apply {
                put(MediaStore.MediaColumns.IS_PENDING, 0)
                if (n != null) put(MediaStore.MediaColumns.DISPLAY_NAME, "$n.part")
            }, null, null)
        } else {
            cr.delete(uri, null, null)
        }
    }

    override fun delete(handle: String) {
        docs[handle]?.let { it.delete(); return }
        handles[handle]?.let { cr.delete(it, null, null) }
    }
}
