package com.directmesh.app

import android.content.Context
import android.net.ConnectivityManager
import android.net.NetworkCapabilities
import java.net.Inet4Address
import java.net.Inet6Address
import java.net.InetAddress
import java.net.InetSocketAddress
import java.net.NetworkInterface
import java.nio.ByteBuffer
import java.security.SecureRandom

object StunClient {
    private const val MAGIC_COOKIE = 0x2112A442
    private const val BINDING_REQUEST = 0x0001
    private const val BINDING_RESPONSE = 0x0101
    private const val ATTR_MAPPED_ADDR = 0x0001
    private const val ATTR_XOR_MAPPED = 0x0020

    fun buildRequest(): ByteArray {
        val req = ByteArray(20)
        val bb = ByteBuffer.wrap(req)
        bb.putShort(BINDING_REQUEST.toShort())
        bb.putShort(0)
        bb.putInt(MAGIC_COOKIE)
        val tx = ByteArray(12)
        SecureRandom().nextBytes(tx)
        bb.put(tx)
        return req
    }

    fun isStunResponse(buf: ByteArray, len: Int): Boolean {
        if (len < 20) return false
        val type = ((buf[0].toInt() and 0xFF) shl 8) or (buf[1].toInt() and 0xFF)
        val cookie = ByteBuffer.wrap(buf, 4, 4).int
        return type == BINDING_RESPONSE && cookie == MAGIC_COOKIE
    }

    fun parseResponse(buf: ByteArray, len: Int): InetSocketAddress? {
        if (!isStunResponse(buf, len)) return null
        val msgLen = ((buf[2].toInt() and 0xFF) shl 8) or (buf[3].toInt() and 0xFF)
        if (len < 20 + msgLen) return null
        val cookieAndTx = ByteArray(16)
        System.arraycopy(buf, 4, cookieAndTx, 0, 16)

        var fallback: InetSocketAddress? = null
        var off = 20
        val end = 20 + msgLen
        while (off + 4 <= end) {
            val attrType = ((buf[off].toInt() and 0xFF) shl 8) or (buf[off + 1].toInt() and 0xFF)
            val attrLen = ((buf[off + 2].toInt() and 0xFF) shl 8) or (buf[off + 3].toInt() and 0xFF)
            off += 4
            if (off + attrLen > end) break
            when (attrType) {
                ATTR_XOR_MAPPED -> {
                    parseAddrAttr(buf, off, attrLen, true, cookieAndTx)?.let { return it }
                }
                ATTR_MAPPED_ADDR -> {
                    parseAddrAttr(buf, off, attrLen, false, cookieAndTx)?.let { fallback = it }
                }
            }
            val pad = (4 - (attrLen % 4)) % 4
            off += attrLen + pad
        }
        return fallback
    }

    private fun parseAddrAttr(
        buf: ByteArray,
        off: Int,
        len: Int,
        xor: Boolean,
        cookieAndTx: ByteArray
    ): InetSocketAddress? {
        if (len < 8) return null
        val family = buf[off + 1].toInt() and 0xFF
        var port = ((buf[off + 2].toInt() and 0xFF) shl 8) or (buf[off + 3].toInt() and 0xFF)
        if (xor) port = port xor ((MAGIC_COOKIE ushr 16) and 0xFFFF)

        val ipLen = when (family) {
            0x01 -> 4
            0x02 -> 16
            else -> return null
        }
        if (len < 4 + ipLen) return null
        val ipBytes = ByteArray(ipLen)
        for (i in 0 until ipLen) {
            val b = buf[off + 4 + i].toInt() and 0xFF
            ipBytes[i] = (if (xor) b xor (cookieAndTx[i].toInt() and 0xFF) else b).toByte()
        }
        return try {
            InetSocketAddress(InetAddress.getByAddress(ipBytes), port)
        } catch (_: Exception) {
            null
        }
    }

    fun formatEndpoint(addr: InetSocketAddress): String {
        val ip = addr.address
        val host = ip.hostAddress?.substringBefore('%') ?: return ""
        return if (ip is Inet6Address) "[$host]:${addr.port}" else "$host:${addr.port}"
    }

    fun parseEndpoint(ep: String): InetSocketAddress? {
        val s = ep.trim()
        if (s.isEmpty()) return null
        return try {
            if (s.startsWith("[")) {
                val close = s.indexOf(']')
                if (close < 0) return null
                val host = s.substring(1, close).substringBefore('%')
                val port = s.substring(close + 2).toInt()
                InetSocketAddress(InetAddress.getByName(host), port)
            } else {
                val colon = s.lastIndexOf(':')
                if (colon < 0) return null
                val host = s.substring(0, colon)
                val port = s.substring(colon + 1).toInt()
                InetSocketAddress(InetAddress.getByName(host), port)
            }
        } catch (_: Exception) {
            null
        }
    }

    fun isGlobalUnicastIPv6(addr: InetAddress): Boolean {
        if (addr !is Inet6Address) return false
        if (addr.isLoopbackAddress || addr.isLinkLocalAddress || addr.isSiteLocalAddress || addr.isMulticastAddress || addr.isAnyLocalAddress) {
            return false
        }
        val b = addr.address
        if (b.size != 16) return false
        // Exclude ULA fc00::/7
        if ((b[0].toInt() and 0xFE) == 0xFC) return false
        // Global Unicast 2000::/3 (includes China Mobile 2409::, Telecom 240e::, Unicom 2408::, etc.)
        return (b[0].toInt() and 0xE0) == 0x20
    }

    /**
     * Collects global unicast IPv6 endpoints using Android ConnectivityManager (reliable on Android 11-15
     * across Wi-Fi and 4G/5G cellular ROMs) PLUS NetworkInterface fallback.
     */
    fun collectLocalGlobalIPv6(ctx: Context, port: Int): List<String> {
        val res = LinkedHashSet<String>()

        // 1. Primary: Android ConnectivityManager LinkProperties (works on MIUI/HyperOS/HarmonyOS/ColorOS/Android 15)
        try {
            val cm = ctx.getSystemService(Context.CONNECTIVITY_SERVICE) as? ConnectivityManager
            if (cm != null) {
                val networks = LinkedHashSet<android.net.Network>()
                cm.activeNetwork?.let { networks.add(it) }
                @Suppress("DEPRECATION")
                cm.allNetworks.forEach { networks.add(it) }

                for (net in networks) {
                    val caps = cm.getNetworkCapabilities(net) ?: continue
                    if (caps.hasTransport(NetworkCapabilities.TRANSPORT_VPN)) continue
                    val lp = cm.getLinkProperties(net) ?: continue
                    for (la in lp.linkAddresses) {
                        val addr = la.address
                        if (isGlobalUnicastIPv6(addr)) {
                            val host = addr.hostAddress?.substringBefore('%') ?: continue
                            res.add("[$host]:$port")
                        }
                    }
                }
            }
        } catch (_: Exception) {
        }

        // 2. Fallback: NetworkInterface enumeration
        try {
            val ifaces = NetworkInterface.getNetworkInterfaces()
            if (ifaces != null) {
                for (iface in ifaces) {
                    if (!iface.isUp || iface.isLoopback || iface.name.startsWith("tun") || iface.name.startsWith("dummy")) continue
                    for (addr in iface.inetAddresses) {
                        if (isGlobalUnicastIPv6(addr)) {
                            val host = addr.hostAddress?.substringBefore('%') ?: continue
                            res.add("[$host]:$port")
                        }
                    }
                }
            }
        } catch (_: Exception) {
        }

        return res.toList()
    }

    fun collectLocalIPv4(ctx: Context, port: Int): List<String> {
        val res = LinkedHashSet<String>()

        try {
            val cm = ctx.getSystemService(Context.CONNECTIVITY_SERVICE) as? ConnectivityManager
            if (cm != null) {
                val networks = LinkedHashSet<android.net.Network>()
                cm.activeNetwork?.let { networks.add(it) }
                @Suppress("DEPRECATION")
                cm.allNetworks.forEach { networks.add(it) }
                for (net in networks) {
                    val caps = cm.getNetworkCapabilities(net) ?: continue
                    if (caps.hasTransport(NetworkCapabilities.TRANSPORT_VPN)) continue
                    val lp = cm.getLinkProperties(net) ?: continue
                    for (la in lp.linkAddresses) {
                        val addr = la.address
                        if (addr is Inet4Address && !addr.isLoopbackAddress && !addr.isLinkLocalAddress) {
                            val b = addr.address
                            if (b[0].toInt() == 10 && b[1].toInt() == 1 && b[2].toInt() == 16) continue
                            addr.hostAddress?.let { res.add("$it:$port") }
                        }
                    }
                }
            }
        } catch (_: Exception) {
        }

        try {
            val ifaces = NetworkInterface.getNetworkInterfaces()
            if (ifaces != null) {
                for (iface in ifaces) {
                    if (!iface.isUp || iface.isLoopback || iface.name.startsWith("tun")) continue
                    for (addr in iface.inetAddresses) {
                        if (addr is Inet4Address && !addr.isLoopbackAddress && !addr.isLinkLocalAddress) {
                            val b = addr.address
                            if (b[0].toInt() == 10 && b[1].toInt() == 1 && b[2].toInt() == 16) continue
                            addr.hostAddress?.let { res.add("$it:$port") }
                        }
                    }
                }
            }
        } catch (_: Exception) {
        }
        return res.toList()
    }
}
