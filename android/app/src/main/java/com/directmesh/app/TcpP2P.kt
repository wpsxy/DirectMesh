package com.directmesh.app

import org.json.JSONObject
import java.io.BufferedInputStream
import java.io.BufferedReader
import java.io.DataInputStream
import java.io.InputStreamReader
import java.net.InetAddress
import java.net.InetSocketAddress
import java.net.ServerSocket
import java.net.Socket
import java.nio.ByteBuffer

object TcpP2P {

    fun listenReusable(): ServerSocket {
        return ServerSocket().apply {
            reuseAddress = true
            bind(InetSocketAddress(InetAddress.getByName("0.0.0.0"), 0))
        }
    }

    fun dialReusable(localPort: Int, remote: InetSocketAddress, timeoutMs: Int, protectFn: (Socket) -> Unit): Socket? {
        // First attempt bound to reusable local port (RFC 5382 Simultaneous Open)
        try {
            val s = Socket()
            s.reuseAddress = true
            s.tcpNoDelay = true
            s.keepAlive = true
            protectFn(s)
            s.bind(InetSocketAddress(InetAddress.getByName("0.0.0.0"), localPort))
            s.connect(remote, timeoutMs)
            return s
        } catch (_: Exception) {
        }
        // Fallback to ephemeral local port (works when peer has Cone/UPnP/LAN open)
        return try {
            val s = Socket()
            s.tcpNoDelay = true
            s.keepAlive = true
            protectFn(s)
            s.connect(remote, timeoutMs)
            s
        } catch (_: Exception) {
            null
        }
    }

    fun discoverPublicTcp(localPort: Int, reflectorEp: String, protectFn: (Socket) -> Unit): String {
        val remote = StunClient.parseEndpoint(reflectorEp) ?: return ""
        val sock = dialReusable(localPort, remote, 2200, protectFn) ?: return ""
        return try {
            sock.use { s ->
                s.soTimeout = 4000
                s.getOutputStream().write("PING\n".toByteArray(Charsets.US_ASCII))
                s.getOutputStream().flush()
                val line = BufferedReader(InputStreamReader(s.getInputStream())).readLine() ?: return ""
                val obj = JSONObject(line)
                val ip = obj.optString("ip", "")
                val port = obj.optInt("port", 0)
                if (ip.isNotEmpty() && port > 0) "$ip:$port" else ""
            }
        } catch (_: Exception) {
            ""
        }
    }

    fun writeFramed(sock: Socket, pkt: ByteArray): Boolean {
        if (pkt.size > 65535) return false
        return try {
            val out = ByteArray(2 + pkt.size)
            ByteBuffer.wrap(out, 0, 2).putShort(pkt.size.toShort())
            System.arraycopy(pkt, 0, out, 2, pkt.size)
            sock.getOutputStream().write(out)
            sock.getOutputStream().flush()
            true
        } catch (_: Exception) {
            false
        }
    }

    fun readFramed(din: DataInputStream): ByteArray? {
        return try {
            val len = din.readUnsignedShort()
            if (len <= 0 || len > 4096) return null
            val buf = ByteArray(len)
            din.readFully(buf)
            buf
        } catch (_: Exception) {
            null
        }
    }

    fun wrapInput(sock: Socket): DataInputStream = DataInputStream(BufferedInputStream(sock.getInputStream(), 8192))
}
