package com.directmesh.app

import java.io.BufferedReader
import java.io.InputStreamReader
import java.net.DatagramPacket
import java.net.DatagramSocket
import java.net.HttpURLConnection
import java.net.Inet4Address
import java.net.InetAddress
import java.net.InetSocketAddress
import java.net.URL
import java.nio.ByteBuffer

object UpnpClient {

    /**
     * Tries NAT-PMP (RFC 6886) first, then UPnP IGD (SSDP + SOAP AddPortMapping).
     * Returns Pair("<externalIP>:<externalPort>", "NAT-PMP" | "UPnP") or null.
     */
    fun mapPort(localUdpPort: Int, protectFn: (DatagramSocket) -> Unit): Pair<String, String>? {
        val localIp = findOutboundIPv4() ?: return null
        tryNatPmp(localIp, localUdpPort, protectFn)?.let { return Pair(it, "NAT-PMP") }
        tryUpnpIgd(localIp, localUdpPort, protectFn)?.let { return Pair(it, "UPnP") }
        return null
    }

    private fun findOutboundIPv4(): Inet4Address? {
        return try {
            DatagramSocket().use { s ->
                // UDP connect does not transmit packets; it only queries the OS route table for our LAN IPv4.
                s.connect(InetAddress.getByName("1.1.1.1"), 80)
                s.localAddress as? Inet4Address
            }
        } catch (_: Exception) {
            null
        }
    }

    private fun isPublicIPv4(ip: InetAddress): Boolean {
        if (ip !is Inet4Address) return false
        return !ip.isSiteLocalAddress && !ip.isLoopbackAddress && !ip.isLinkLocalAddress && !ip.isAnyLocalAddress
    }

    private fun tryNatPmp(localIp: Inet4Address, localPort: Int, protectFn: (DatagramSocket) -> Unit): String? {
        val b = localIp.address
        val gateways = listOf(
            byteArrayOf(b[0], b[1], b[2], 1),
            byteArrayOf(b[0], b[1], b[2], 254.toByte())
        )
        for (gwBytes in gateways) {
            try {
                val gw = InetAddress.getByAddress(gwBytes)
                DatagramSocket().use { sock ->
                    protectFn(sock)
                    sock.soTimeout = 900
                    // 1. Public address request
                    val addrReq = byteArrayOf(0, 0)
                    sock.send(DatagramPacket(addrReq, addrReq.size, gw, 5351))
                    val buf = ByteArray(64)
                    val resp = DatagramPacket(buf, buf.size)
                    sock.receive(resp)
                    if (resp.length < 12 || (buf[1].toInt() and 0xFF) != 128) return@use
                    val rc = ((buf[2].toInt() and 0xFF) shl 8) or (buf[3].toInt() and 0xFF)
                    if (rc != 0) return@use
                    val extIp = InetAddress.getByAddress(buf.copyOfRange(8, 12))
                    if (!isPublicIPv4(extIp)) return@use

                    // 2. UDP port mapping request
                    val mapReq = ByteArray(12)
                    mapReq[0] = 0
                    mapReq[1] = 1 // UDP
                    ByteBuffer.wrap(mapReq, 4, 8).apply {
                        putShort(localPort.toShort())
                        putShort(localPort.toShort())
                        putInt(3600)
                    }
                    sock.send(DatagramPacket(mapReq, mapReq.size, gw, 5351))
                    val resp2 = DatagramPacket(buf, buf.size)
                    sock.receive(resp2)
                    if (resp2.length < 16 || (buf[1].toInt() and 0xFF) != 129) return@use
                    val rc2 = ((buf[2].toInt() and 0xFF) shl 8) or (buf[3].toInt() and 0xFF)
                    if (rc2 != 0) return@use
                    val extPort = ((buf[10].toInt() and 0xFF) shl 8) or (buf[11].toInt() and 0xFF)
                    if (extPort > 0) return "${extIp.hostAddress}:$extPort"
                }
            } catch (_: Exception) {
            }
        }
        return null
    }

    private fun tryUpnpIgd(localIp: Inet4Address, localPort: Int, protectFn: (DatagramSocket) -> Unit): String? {
        val mcast = InetSocketAddress(InetAddress.getByName("239.255.255.250"), 1900)
        val targets = listOf(
            "urn:schemas-upnp-org:device:InternetGatewayDevice:1",
            "urn:schemas-upnp-org:device:InternetGatewayDevice:2",
            "urn:schemas-upnp-org:service:WANIPConnection:1"
        )
        return try {
            DatagramSocket().use { sock ->
                protectFn(sock)
                sock.soTimeout = 1600
                for (st in targets) {
                    val msg = "M-SEARCH * HTTP/1.1\r\nHOST: 239.255.255.250:1900\r\nMAN: \"ssdp:discover\"\r\nMX: 2\r\nST: $st\r\n\r\n"
                    val bytes = msg.toByteArray(Charsets.UTF_8)
                    sock.send(DatagramPacket(bytes, bytes.size, mcast))
                }
                val seen = HashSet<String>()
                val buf = ByteArray(4096)
                val endMs = System.currentTimeMillis() + 1800L
                while (System.currentTimeMillis() < endMs) {
                    val pkt = DatagramPacket(buf, buf.size)
                    try {
                        sock.receive(pkt)
                    } catch (_: Exception) {
                        break
                    }
                    val text = String(buf, 0, pkt.length, Charsets.UTF_8)
                    val loc = text.lines().firstOrNull { it.lowercase().startsWith("location:") }
                        ?.substringAfter(':')?.trim() ?: continue
                    if (!seen.add(loc)) continue
                    mapViaLocation(loc, localIp.hostAddress ?: continue, localPort)?.let { return it }
                }
                null
            }
        } catch (_: Exception) {
            null
        }
    }

    private fun mapViaLocation(locUrl: String, localIp: String, localPort: Int): String? {
        return try {
            val conn = (URL(locUrl).openConnection() as HttpURLConnection).apply {
                connectTimeout = 2000
                readTimeout = 2000
            }
            val xml = BufferedReader(InputStreamReader(conn.inputStream)).use { it.readText() }
            conn.disconnect()

            val serviceRegex = Regex("<service>(.*?)</service>", RegexOption.DOT_MATCHES_ALL)
            var serviceType = ""
            var controlUrl = ""
            for (m in serviceRegex.findAll(xml)) {
                val block = m.groupValues[1]
                val st = Regex("<serviceType>(.*?)</serviceType>").find(block)?.groupValues?.get(1)?.trim() ?: ""
                if (st.contains("WANIPConnection") || st.contains("WANPPPConnection")) {
                    serviceType = st
                    controlUrl = Regex("<controlURL>(.*?)</controlURL>").find(block)?.groupValues?.get(1)?.trim() ?: ""
                    break
                }
            }
            if (serviceType.isEmpty() || controlUrl.isEmpty()) return null

            val resolvedCtrl = URL(URL(locUrl), controlUrl).toString()

            // 1. GetExternalIPAddress
            val ipSoap = """<?xml version="1.0"?><s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/"><s:Body><u:GetExternalIPAddress xmlns:u="$serviceType"/></s:Body></s:Envelope>"""
            val ipResp = postSoap(resolvedCtrl, "$serviceType#GetExternalIPAddress", ipSoap) ?: return null
            val extIpStr = Regex("<NewExternalIPAddress>(.*?)</NewExternalIPAddress>").find(ipResp)?.groupValues?.get(1)?.trim() ?: return null
            val extIp = InetAddress.getByName(extIpStr)
            if (!isPublicIPv4(extIp)) return null

            // 2. AddPortMapping
            val mapSoap = """<?xml version="1.0"?><s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/"><s:Body><u:AddPortMapping xmlns:u="$serviceType"><NewRemoteHost></NewRemoteHost><NewExternalPort>$localPort</NewExternalPort><NewProtocol>UDP</NewProtocol><NewInternalPort>$localPort</NewInternalPort><NewInternalClient>$localIp</NewInternalClient><NewEnabled>1</NewEnabled><NewPortMappingDescription>DirectMesh</NewPortMappingDescription><NewLeaseDuration>3600</NewLeaseDuration></u:AddPortMapping></s:Body></s:Envelope>"""
            postSoap(resolvedCtrl, "$serviceType#AddPortMapping", mapSoap) ?: return null
            "${extIp.hostAddress}:$localPort"
        } catch (_: Exception) {
            null
        }
    }

    private fun postSoap(url: String, soapAction: String, body: String): String? {
        return try {
            val conn = (URL(url).openConnection() as HttpURLConnection).apply {
                requestMethod = "POST"
                doOutput = true
                connectTimeout = 2000
                readTimeout = 2000
                setRequestProperty("Content-Type", "text/xml; charset=\"utf-8\"")
                setRequestProperty("SOAPACTION", "\"$soapAction\"")
            }
            conn.outputStream.use { it.write(body.toByteArray(Charsets.UTF_8)) }
            if (conn.responseCode in 200..299) {
                BufferedReader(InputStreamReader(conn.inputStream)).use { it.readText() }
            } else null
        } catch (_: Exception) {
            null
        }
    }
}
