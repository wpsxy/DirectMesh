package com.directmesh.app

import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.Job
import kotlinx.coroutines.channels.Channel
import kotlinx.coroutines.delay
import kotlinx.coroutines.isActive
import kotlinx.coroutines.launch
import kotlinx.coroutines.withTimeoutOrNull
import org.json.JSONObject
import org.webrtc.DataChannel
import org.webrtc.IceCandidate
import org.webrtc.MediaConstraints
import org.webrtc.MediaStream
import org.webrtc.PeerConnection
import org.webrtc.RtpReceiver
import org.webrtc.SdpObserver
import org.webrtc.SessionDescription
import java.net.DatagramPacket
import java.net.DatagramSocket
import java.net.Inet6Address
import java.net.InetAddress
import java.net.InetSocketAddress
import java.net.Socket
import java.nio.ByteBuffer
import java.nio.channels.DatagramChannel
import java.nio.channels.SelectionKey
import java.nio.channels.Selector
import java.util.concurrent.atomic.AtomicLong
import kotlin.random.Random

class PeerSession(
    private val service: DirectMeshVpnService,
    private val scope: CoroutineScope,
    initialInfo: PeerInfo
) {
    private val lock = Any()
    private val tcpWriteLock = Any()
    private var info: PeerInfo = initialInfo
    val cipher: PeerCipher = PeerCipher(
        service.keyPair.privRaw,
        initialInfo.publicKey,
        service.deviceId,
        initialInfo.deviceId
    )

    private var state: String = "offline"
    private var activeMode: String = ""
    private var activeUdpAddr: InetSocketAddress? = null
    private var activeSymChan: DatagramChannel? = null
    private var activeTcpSock: Socket? = null
    private var activeEndpoint: String = ""
    private var rttMs: Long = 0
    private var failReason: String = ""
    private var txBytes: Long = 0
    private var rxBytes: Long = 0
    private var lastRxMs: Long = 0

    private var diagIPv6 = MethodDiag()
    private var diagUPnP = MethodDiag()
    private var diagUDPP2P = MethodDiag()
    private var diagSymNAT = MethodDiag()
    private var diagTCPP2P = MethodDiag()
    private var diagWebRTC = MethodDiag()

    private val raceGen = AtomicLong(0)
    private var raceJob: Job? = null
    private var raceNotify = Channel<Unit>(Channel.CONFLATED)

    // WebRTC objects are ONLY created/mutated/closed on service.rtcExecutor (prevents SIGABRT crashes!)
    private var pc: PeerConnection? = null
    private var dc: DataChannel? = null
    private val pendingIce = mutableListOf<IceCandidate>()
    private var remoteDescSet = false

    val deviceId: String get() = info.deviceId
    val virtualIp: String get() = info.virtualIp

    private fun modePriority(mode: String): Int = when (mode) {
        "ipv6" -> 6
        "upnp" -> 5
        "udp_p2p" -> 4
        "sym_nat" -> 3
        "tcp_p2p" -> 2
        "webrtc" -> 1
        else -> 0
    }

    private fun modeLabel(mode: String): String = when (mode) {
        "ipv6" -> "1. IPv6直连"
        "upnp" -> "2. UPnP/NAT-PMP直连"
        "udp_p2p" -> "3. UDP P2P直连"
        "sym_nat" -> "4. 对称NAT预测/生日打洞"
        "tcp_p2p" -> "5. TCP P2P直连"
        "webrtc" -> "6. WebRTC直连"
        else -> mode
    }

    private fun isTerminalFail(st: String): Boolean = st == "failed" || st == "skipped"

    fun updateInfo(newInfo: PeerInfo): Boolean {
        val shouldRace: Boolean
        synchronized(lock) {
            val wasOnline = info.online
            val epChanged = info.endpoints != newInfo.endpoints
            info = newInfo
            shouldRace = newInfo.online && (!wasOnline || state == "offline" || (state == "failed" && epChanged))
        }
        if (!newInfo.online) {
            setOffline()
            return false
        }
        return shouldRace
    }

    fun setOffline() {
        synchronized(lock) {
            raceJob?.cancel()
            raceJob = null
            raceGen.incrementAndGet()
            closeAuxTransportsLocked("")
            state = "offline"
            activeMode = ""
            activeUdpAddr = null
            activeEndpoint = ""
            rttMs = 0
            failReason = ""
            diagIPv6 = MethodDiag()
            diagUPnP = MethodDiag()
            diagUDPP2P = MethodDiag()
            diagSymNAT = MethodDiag()
            diagTCPP2P = MethodDiag()
            diagWebRTC = MethodDiag()
        }
        service.publishState()
    }

    fun close() = setOffline()

    fun snapshot(): PeerSnapshot = synchronized(lock) {
        PeerSnapshot(
            deviceId = info.deviceId,
            deviceName = info.deviceName,
            platform = info.platform,
            virtualIp = info.virtualIp,
            online = info.online,
            state = state,
            activeMode = activeMode,
            activeEndpoint = activeEndpoint,
            rttMs = rttMs,
            failReason = failReason,
            txBytes = txBytes,
            rxBytes = rxBytes,
            diagIPv6 = diagIPv6,
            diagUPnP = diagUPnP,
            diagUDPP2P = diagUDPP2P,
            diagSymNAT = diagSymNAT,
            diagTCPP2P = diagTCPP2P,
            diagWebRTC = diagWebRTC
        )
    }

    fun startDirectRace(reason: String) {
        val gen: Long
        val peerName: String
        val peerVip: String
        synchronized(lock) {
            if (!info.online) return
            raceJob?.cancel()
            closeAuxTransportsLocked("")
            gen = raceGen.incrementAndGet()
            raceNotify = Channel(Channel.CONFLATED)
            state = "connecting"
            activeMode = ""
            activeUdpAddr = null
            activeEndpoint = ""
            rttMs = 0
            failReason = ""
            diagIPv6 = MethodDiag("probing", "正在探测 IPv6 直连...")
            diagUPnP = MethodDiag("probing", "正在探测 UPnP/NAT-PMP 映射直连...")
            diagUDPP2P = MethodDiag("probing", "正在进行 UDP P2P 标准打洞...")
            diagSymNAT = MethodDiag("probing", "正在进行对称 NAT 预测/生日攻击...")
            diagTCPP2P = MethodDiag("probing", "正在进行 TCP P2P 同时打开打洞...")
            diagWebRTC = MethodDiag("probing", "正在建立 WebRTC 直连（禁用中继）...")
            peerName = info.deviceName
            peerVip = info.virtualIp
        }
        service.addLog("INFO", "开始对 $peerName ($peerVip) 6路并发直连竞速 [$reason]")
        service.publishState()

        raceJob = scope.launch(Dispatchers.IO) {
            val j1 = launch { probeIPv6(gen) }
            val j2 = launch { probeUPnP(gen) }
            val j3 = launch { probeUDPP2P(gen) }
            val j4 = launch { probeSymNAT(gen) }
            val j5 = launch { probeTCPP2P(gen) }
            val j6 = launch { probeWebRTC(gen) }
            try {
                arbitrateRace(gen)
            } finally {
                j1.cancel(); j2.cancel(); j3.cancel(); j4.cancel(); j5.cancel(); j6.cancel()
            }
        }
    }

    private fun buildProbePing(pathTag: Byte): ByteArray {
        val payload = ByteArray(9)
        payload[0] = pathTag
        ByteBuffer.wrap(payload, 1, 8).putLong(System.currentTimeMillis())
        return cipher.seal(WireProto.PKT_PROBE_PING, payload)
    }

    // --- 1. IPv6 Direct ---

    private suspend fun probeIPv6(gen: Long) {
        var localV6 = service.currentEndpoints().ipv6Endpoints
        var peerV6 = synchronized(lock) { info.endpoints.ipv6Endpoints }
        if ((localV6.isEmpty() || peerV6.isEmpty()) && service.hasUdp6()) {
            delay(800L)
            localV6 = service.currentEndpoints().ipv6Endpoints
            peerV6 = synchronized(lock) { info.endpoints.ipv6Endpoints }
        }
        if (!service.hasUdp6() || localV6.isEmpty() || peerV6.isEmpty()) {
            val msg = when {
                !service.hasUdp6() -> "本机 IPv6 套接字未就绪"
                localV6.isEmpty() && peerV6.isNotEmpty() -> "本机未检测到公网 IPv6"
                localV6.isNotEmpty() && peerV6.isEmpty() -> "对端无公网 IPv6"
                else -> "双端均无公网 IPv6"
            }
            setDiag(gen, "ipv6", MethodDiag("skipped", msg))
            return
        }
        val targets = peerV6.mapNotNull { StunClient.parseEndpoint(it) }.filter { it.address is Inet6Address }
        if (targets.isEmpty()) {
            setDiag(gen, "ipv6", MethodDiag("failed", "对端 IPv6 地址解析失败"))
            return
        }
        val start = System.currentTimeMillis()
        while (System.currentTimeMillis() - start < 6000L) {
            if (synchronized(lock) { raceGen.get() != gen || diagIPv6.status != "probing" }) return
            val pkt = buildProbePing(WireProto.PATH_TAG_IPV6)
            for (t in targets) service.sendUdp6(pkt, t)
            delay(300L)
        }
        if (synchronized(lock) { raceGen.get() == gen && diagIPv6.status == "probing" }) {
            setDiag(gen, "ipv6", MethodDiag("failed", "IPv6 直连探测超时"))
        }
    }

    // --- 2. UPnP / NAT-PMP Direct ---

    private suspend fun probeUPnP(gen: Long) {
        val localUpnp = service.currentEndpoints().upnpEndpoint
        val peerUpnp = synchronized(lock) { info.endpoints.upnpEndpoint }
        if (peerUpnp.isEmpty() && localUpnp.isEmpty()) {
            setDiag(gen, "upnp", MethodDiag("skipped", "双端网关均未开启 UPnP/NAT-PMP"))
            return
        }
        if (peerUpnp.isEmpty()) {
            delay(5000L)
            if (synchronized(lock) { raceGen.get() == gen && diagUPnP.status == "probing" }) {
                setDiag(gen, "upnp", MethodDiag("failed", "本机已映射 UPnP 但未收到对端探测"))
            }
            return
        }
        val target = StunClient.parseEndpoint(peerUpnp) ?: run {
            setDiag(gen, "upnp", MethodDiag("failed", "对端 UPnP 端点无效"))
            return
        }
        val start = System.currentTimeMillis()
        while (System.currentTimeMillis() - start < 6000L) {
            if (synchronized(lock) { raceGen.get() != gen || diagUPnP.status != "probing" }) return
            service.sendUdp4(buildProbePing(WireProto.PATH_TAG_UPNP), target)
            delay(250L)
        }
        if (synchronized(lock) { raceGen.get() == gen && diagUPnP.status == "probing" }) {
            setDiag(gen, "upnp", MethodDiag("failed", "UPnP/NAT-PMP 映射直连超时"))
        }
    }

    // --- 3. Standard UDP P2P ---

    private suspend fun probeUDPP2P(gen: Long) {
        service.sendSignal(JSONObject().apply {
            put("type", "punch_request")
            put("target_device_id", info.deviceId)
        })
        val start = System.currentTimeMillis()
        while (System.currentTimeMillis() - start < 10000L) {
            if (synchronized(lock) { raceGen.get() != gen || diagUDPP2P.status != "probing" }) return
            val targets = collectIPv4Targets()
            if (targets.isNotEmpty()) {
                val pkt = buildProbePing(WireProto.PATH_TAG_UDP_P2P)
                for (t in targets) service.sendUdp4(pkt, t)
            }
            delay(250L)
        }
        if (synchronized(lock) { raceGen.get() == gen && diagUDPP2P.status == "probing" }) {
            setDiag(gen, "udp_p2p", MethodDiag("failed", "标准 UDP P2P 打洞超时"))
        }
    }

    // --- 4. Symmetric NAT Port Prediction + Single-Thread NIO Selector Birthday Attack ---

    private suspend fun probeSymNAT(gen: Long) {
        var pub = synchronized(lock) { info.endpoints.ipv4Public }
        if (pub.isEmpty()) {
            delay(1200L)
            pub = synchronized(lock) { info.endpoints.ipv4Public }
        }
        val baseAddr = StunClient.parseEndpoint(pub) ?: run {
            setDiag(gen, "sym_nat", MethodDiag("skipped", "缺少对端公网 IPv4 端点"))
            return
        }
        val (peerDelta, peerNat) = synchronized(lock) { info.endpoints.natPortDelta to info.endpoints.natType }

        service.sendSignal(JSONObject().apply {
            put("type", "sym_punch_request")
            put("target_device_id", info.deviceId)
        })

        val predictedPorts = buildPredictedPorts(baseAddr.port, peerDelta, peerNat)
        val channels = mutableListOf<DatagramChannel>()
        var selector: Selector? = null
        var winner: DatagramChannel? = null

        try {
            selector = Selector.open()
            // 24 non-blocking channels multiplexed on ONE single thread (zero thread pool starvation!)
            for (i in 0 until 24) {
                try {
                    val ch = DatagramChannel.open()
                    ch.configureBlocking(false)
                    ch.socket().bind(InetSocketAddress(InetAddress.getByName("0.0.0.0"), 0))
                    service.protectSocket(ch.socket())
                    ch.register(selector, SelectionKey.OP_READ)
                    channels.add(ch)
                } catch (_: Exception) {
                    break
                }
            }

            val rxBuf = ByteBuffer.allocate(2048)
            val topPorts = predictedPorts.take(4)
            val startMs = System.currentTimeMillis()
            var lastSprayMs = 0L

            while (System.currentTimeMillis() - startMs < 9500L && winner == null) {
                if (synchronized(lock) { raceGen.get() != gen || diagSymNAT.status != "probing" }) break

                val now = System.currentTimeMillis()
                if (now - lastSprayMs >= 500L) {
                    lastSprayMs = now
                    // Wave A: main udp4 sprays predicted + random ports
                    val pkt = buildProbePing(WireProto.PATH_TAG_SYM_NAT)
                    for (pt in predictedPorts) {
                        service.sendUdp4(pkt, InetSocketAddress(baseAddr.address, pt))
                    }
                    // Wave B: non-blocking birthday channels spray basePort + top predicted ports
                    for (ch in channels) {
                        val p2 = buildProbePing(WireProto.PATH_TAG_SYM_NAT)
                        try { ch.send(ByteBuffer.wrap(p2), baseAddr) } catch (_: Exception) {}
                        for (pt in topPorts) {
                            try { ch.send(ByteBuffer.wrap(p2), InetSocketAddress(baseAddr.address, pt)) } catch (_: Exception) {}
                        }
                    }
                }

                // Single-thread non-blocking poll (100ms)
                val ready = selector.select(100L)
                if (ready > 0) {
                    val it = selector.selectedKeys().iterator()
                    while (it.hasNext()) {
                        val key = it.next()
                        it.remove()
                        if (!key.isValid || !key.isReadable) continue
                        val ch = key.channel() as DatagramChannel
                        rxBuf.clear()
                        val from = try { ch.receive(rxBuf) as? InetSocketAddress } catch (_: Exception) { null } ?: continue
                        rxBuf.flip()
                        val n = rxBuf.remaining()
                        if (n < WireProto.HEADER_LEN + WireProto.AEAD_TAG_LEN) continue
                        val raw = ByteArray(n)
                        rxBuf.get(raw)
                        if (PeerCipher.bytesToHex(raw, 1, 16) != info.deviceId) continue
                        val opened = cipher.open(raw, n) ?: continue
                        if (opened.first == WireProto.PKT_PROBE_PING && opened.second.size >= 9) {
                            val pong = cipher.seal(WireProto.PKT_PROBE_PONG, opened.second, 0, 9)
                            try { ch.send(ByteBuffer.wrap(pong), from) } catch (_: Exception) {}
                            val rev = buildProbePing(WireProto.PATH_TAG_SYM_NAT)
                            try { ch.send(ByteBuffer.wrap(rev), from) } catch (_: Exception) {}
                        } else if (opened.first == WireProto.PKT_PROBE_PONG && opened.second.size >= 9) {
                            winner = ch
                            key.cancel()
                            val ts = ByteBuffer.wrap(opened.second, 1, 8).long
                            val rtt = (System.currentTimeMillis() - ts).coerceAtLeast(0L)
                            promoteSymChannel(gen, ch, from, rtt)
                            break
                        }
                    }
                }
            }

            if (winner == null && synchronized(lock) { raceGen.get() == gen && diagSymNAT.status == "probing" }) {
                setDiag(gen, "sym_nat", MethodDiag("failed", "端口预测与生日攻击未命中"))
            }
        } catch (_: CancellationException) {
            throw CancellationException()
        } catch (_: Exception) {
            if (winner == null) setDiag(gen, "sym_nat", MethodDiag("failed", "对称 NAT 探测异常"))
        } finally {
            try { selector?.close() } catch (_: Exception) {}
            for (ch in channels) {
                if (ch != winner) {
                    try { ch.close() } catch (_: Exception) {}
                }
            }
        }
    }

    private fun buildPredictedPorts(basePort: Int, delta: Int, peerNat: String): List<Int> {
        val seen = LinkedHashSet<Int>()
        fun add(pt: Int) { if (pt in 1024..65535) seen.add(pt) }
        if (delta != 0 && delta in -32..32) {
            for (k in 1..20) add(basePort + k * delta)
        }
        for (off in 1..12) {
            add(basePort + off)
            add(basePort - off)
        }
        val extra = if (peerNat == "symmetric") 32 else 20
        repeat(extra) { add(Random.nextInt(10000, 65000)) }
        return seen.toList()
    }

    private fun promoteSymChannel(gen: Long, ch: DatagramChannel, from: InetSocketAddress, rtt: Long) {
        val epStr = StunClient.formatEndpoint(from)
        var keepOpen = false
        synchronized(lock) {
            if (raceGen.get() != gen) {
                try { ch.close() } catch (_: Exception) {}
                return
            }
            diagSymNAT = MethodDiag("ok", "对称 NAT 预测/生日打洞成功 ($epStr)", rtt)
            if (modePriority("sym_nat") > modePriority(activeMode)) {
                if (activeSymChan != null && activeSymChan != ch) {
                    try { activeSymChan?.close() } catch (_: Exception) {}
                }
                activeMode = "sym_nat"
                activeUdpAddr = from
                activeSymChan = ch
                activeEndpoint = epStr
                state = "connected"
                failReason = ""
                rttMs = rtt
                lastRxMs = System.currentTimeMillis()
                keepOpen = true
                service.addLog("INFO", "已通过 [4. 对称NAT打洞] 连通 ${info.deviceName} (${info.virtualIp}) (${rtt}ms)")
            } else {
                try { ch.close() } catch (_: Exception) {}
            }
        }
        service.publishState()
        raceNotify.trySend(Unit)

        if (keepOpen) {
            Thread({
                try {
                    ch.configureBlocking(true)
                    val buf = ByteBuffer.allocate(2048)
                    while (ch.isOpen) {
                        buf.clear()
                        val src = ch.receive(buf) as? InetSocketAddress ?: break
                        buf.flip()
                        val n = buf.remaining()
                        if (n < WireProto.HEADER_LEN + WireProto.AEAD_TAG_LEN) continue
                        val raw = ByteArray(n)
                        buf.get(raw)
                        if (PeerCipher.bytesToHex(raw, 1, 16) != info.deviceId) continue
                        val opened = cipher.open(raw, n) ?: continue
                        synchronized(lock) { lastRxMs = System.currentTimeMillis() }
                        when (opened.first) {
                            WireProto.PKT_DATA -> handleDecryptedIPPacket(opened.second, 0, opened.second.size)
                            WireProto.PKT_KEEPALIVE -> if (opened.second.size >= 8) {
                                val ack = cipher.seal(WireProto.PKT_KEEPALIVE_ACK, opened.second, 0, 8)
                                try { ch.send(ByteBuffer.wrap(ack), src) } catch (_: Exception) {}
                            }
                            WireProto.PKT_KEEPALIVE_ACK -> if (opened.second.size >= 8) {
                                val r = (System.currentTimeMillis() - ByteBuffer.wrap(opened.second, 0, 8).long).coerceAtLeast(0L)
                                synchronized(lock) { rttMs = r }
                                service.publishState()
                            }
                        }
                    }
                } catch (_: Exception) {
                }
            }, "dm-sym-${info.deviceId.take(6)}").apply { isDaemon = true; start() }
        }
    }

    fun onSymPunchSync(ep: Endpoints) {
        mergeEndpoints(ep)
        val baseAddr = StunClient.parseEndpoint(ep.ipv4Public) ?: return
        scope.launch(Dispatchers.IO) {
            val ports = buildPredictedPorts(baseAddr.port, ep.natPortDelta, ep.natType)
            val pkt = buildProbePing(WireProto.PATH_TAG_SYM_NAT)
            service.sendUdp4(pkt, baseAddr)
            for (pt in ports) service.sendUdp4(pkt, InetSocketAddress(baseAddr.address, pt))
        }
    }

    // --- 5. TCP P2P Simultaneous Open (RFC 5382) ---

    private suspend fun probeTCPP2P(gen: Long) {
        val localTcpPort = service.tcpLocalPort
        if (localTcpPort <= 0) {
            setDiag(gen, "tcp_p2p", MethodDiag("skipped", "本地 TCP P2P 监听未就绪"))
            return
        }
        service.sendSignal(JSONObject().apply {
            put("type", "tcp_punch_request")
            put("target_device_id", info.deviceId)
        })

        repeat(2) {
            if (synchronized(lock) { raceGen.get() != gen || diagTCPP2P.status != "probing" }) return
            val targets = collectTCPTargets()
            for (t in targets) {
                scope.launch(Dispatchers.IO) {
                    val sock = TcpP2P.dialReusable(localTcpPort, t, 2200) { service.protectTcp(it) } ?: return@launch
                    handleEstablishedTcp(sock, gen)
                }
            }
            delay(2000L)
        }
        delay(2500L)
        if (synchronized(lock) { raceGen.get() == gen && diagTCPP2P.status == "probing" }) {
            setDiag(gen, "tcp_p2p", MethodDiag("failed", "TCP P2P 同时打开打洞超时"))
        }
    }

    private fun collectTCPTargets(): List<InetSocketAddress> {
        val ep = synchronized(lock) { info.endpoints }
        val seen = LinkedHashSet<String>()
        val out = mutableListOf<InetSocketAddress>()
        fun add(s: String) {
            val tr = s.trim()
            if (tr.isNotEmpty() && seen.add(tr)) StunClient.parseEndpoint(tr)?.let { out.add(it) }
        }
        add(ep.tcpPublic)
        ep.tcpLocal.forEach { add(it) }
        return out
    }

    fun onTcpPunchSync(ep: Endpoints, delayMs: Int) {
        mergeEndpoints(ep)
        val localTcpPort = service.tcpLocalPort
        if (localTcpPort <= 0) return
        val gen = synchronized(lock) {
            if (state == "connected" && modePriority(activeMode) >= modePriority("tcp_p2p")) return
            raceGen.get()
        }
        scope.launch(Dispatchers.IO) {
            if (delayMs in 1..499) delay(delayMs.toLong())
            for (t in collectTCPTargets()) {
                launch {
                    val sock = TcpP2P.dialReusable(localTcpPort, t, 2200) { service.protectTcp(it) } ?: return@launch
                    handleEstablishedTcp(sock, gen)
                }
            }
        }
    }

    private fun handleEstablishedTcp(sock: Socket, gen: Long) {
        if (!TcpP2P.writeFramed(sock, buildProbePing(WireProto.PATH_TAG_TCP))) {
            try { sock.close() } catch (_: Exception) {}
            return
        }
        tcpReadLoop(sock, gen)
    }

    fun adoptInboundTcp(sock: Socket, firstType: Byte, firstPlain: ByteArray) {
        val gen = synchronized(lock) { raceGen.get() }
        if (firstType == WireProto.PKT_PROBE_PING && firstPlain.size >= 9) {
            TcpP2P.writeFramed(sock, cipher.seal(WireProto.PKT_PROBE_PONG, firstPlain, 0, 9))
            TcpP2P.writeFramed(sock, buildProbePing(WireProto.PATH_TAG_TCP))
        } else if (firstType == WireProto.PKT_PROBE_PONG && firstPlain.size >= 9) {
            val ts = ByteBuffer.wrap(firstPlain, 1, 8).long
            val rtt = (System.currentTimeMillis() - ts).coerceAtLeast(0L)
            promoteTcpSock(gen, sock, rtt)
        }
        tcpReadLoop(sock, gen)
    }

    private fun tcpReadLoop(sock: Socket, gen: Long) {
        try {
            sock.soTimeout = 25000
            val din = TcpP2P.wrapInput(sock)
            while (!sock.isClosed) {
                val raw = TcpP2P.readFramed(din) ?: break
                if (raw.size < WireProto.HEADER_LEN + WireProto.AEAD_TAG_LEN) continue
                if (PeerCipher.bytesToHex(raw, 1, 16) != info.deviceId) continue
                val opened = cipher.open(raw, raw.size) ?: continue
                synchronized(lock) { lastRxMs = System.currentTimeMillis() }
                when (opened.first) {
                    WireProto.PKT_PROBE_PING -> if (opened.second.size >= 9) {
                        synchronized(tcpWriteLock) {
                            TcpP2P.writeFramed(sock, cipher.seal(WireProto.PKT_PROBE_PONG, opened.second, 0, 9))
                        }
                    }
                    WireProto.PKT_PROBE_PONG -> if (opened.second.size >= 9) {
                        val ts = ByteBuffer.wrap(opened.second, 1, 8).long
                        val rtt = (System.currentTimeMillis() - ts).coerceAtLeast(0L)
                        promoteTcpSock(gen, sock, rtt)
                    }
                    WireProto.PKT_KEEPALIVE -> if (opened.second.size >= 8) {
                        synchronized(tcpWriteLock) {
                            TcpP2P.writeFramed(sock, cipher.seal(WireProto.PKT_KEEPALIVE_ACK, opened.second, 0, 8))
                        }
                    }
                    WireProto.PKT_KEEPALIVE_ACK -> if (opened.second.size >= 8) {
                        val rtt = (System.currentTimeMillis() - ByteBuffer.wrap(opened.second, 0, 8).long).coerceAtLeast(0L)
                        synchronized(lock) { rttMs = rtt }
                        service.publishState()
                    }
                    WireProto.PKT_DATA -> handleDecryptedIPPacket(opened.second, 0, opened.second.size)
                }
            }
        } catch (_: Exception) {
        } finally {
            try { sock.close() } catch (_: Exception) {}
            val wasActive = synchronized(lock) {
                val a = activeTcpSock == sock && activeMode == "tcp_p2p"
                if (activeTcpSock == sock) activeTcpSock = null
                a
            }
            if (wasActive) {
                service.addLog("WARN", "与 ${info.deviceName} 的 TCP P2P 直连断开，将重新竞速直连")
                scope.launch(Dispatchers.IO) { startDirectRace("TCP P2P 断开重连") }
            }
        }
    }

    private fun promoteTcpSock(gen: Long, sock: Socket, rtt: Long) {
        val epStr = "${sock.inetAddress.hostAddress}:${sock.port}"
        synchronized(lock) {
            if (raceGen.get() != gen) {
                try { sock.close() } catch (_: Exception) {}
                return
            }
            diagTCPP2P = MethodDiag("ok", "TCP P2P 直连成功 ($epStr)", rtt)
            if (modePriority("tcp_p2p") > modePriority(activeMode)) {
                if (activeTcpSock != null && activeTcpSock != sock) {
                    try { activeTcpSock?.close() } catch (_: Exception) {}
                }
                activeMode = "tcp_p2p"
                activeTcpSock = sock
                activeEndpoint = epStr
                state = "connected"
                failReason = ""
                rttMs = rtt
                lastRxMs = System.currentTimeMillis()
                service.addLog("INFO", "已通过 [5. TCP P2P直连] 连通 ${info.deviceName} (${info.virtualIp}) (${rtt}ms)")
            } else if (activeTcpSock != sock) {
                try { sock.close() } catch (_: Exception) {}
            }
        }
        service.publishState()
        raceNotify.trySend(Unit)
    }

    // --- 6. WebRTC Direct (STUN-only, strictly zero TURN, all JNI isolated on rtcExecutor!) ---

    private suspend fun probeWebRTC(gen: Long) {
        val isOfferer = service.deviceId < info.deviceId
        if (!isOfferer) {
            delay(13000L)
            if (synchronized(lock) { raceGen.get() == gen && diagWebRTC.status == "probing" }) {
                setDiag(gen, "webrtc", MethodDiag("failed", "WebRTC 等待对端信令/ICE 直连超时"))
            }
            return
        }

        // Wait up to 3s for lazy background WebRTC factory init
        var waited = 0
        while (service.rtcFactory == null && waited < 3000) {
            delay(150L)
            waited += 150
        }
        if (service.rtcFactory == null) {
            setDiag(gen, "webrtc", MethodDiag("skipped", "WebRTC 引擎尚未就绪"))
            return
        }

        service.rtcExecutor.execute {
            try {
                if (raceGen.get() != gen) return@execute
                val peerConn = createWebRTCPCOnExecutor(gen) ?: run {
                    setDiag(gen, "webrtc", MethodDiag("failed", "WebRTC PeerConnection 创建失败"))
                    return@execute
                }
                val dcInit = DataChannel.Init().apply { ordered = false; maxRetransmits = 0 }
                val channel = peerConn.createDataChannel("directmesh-tun", dcInit) ?: run {
                    setDiag(gen, "webrtc", MethodDiag("failed", "创建 DataChannel 失败"))
                    return@execute
                }
                attachDataChannel(channel, gen)
                peerConn.createOffer(object : SimpleSdpObserver() {
                    override fun onCreateSuccess(sdp: SessionDescription) {
                        service.rtcExecutor.execute {
                            try {
                                if (raceGen.get() != gen) return@execute
                                peerConn.setLocalDescription(SimpleSdpObserver(), sdp)
                                service.sendSignal(JSONObject().apply {
                                    put("type", "webrtc_signal")
                                    put("target_device_id", info.deviceId)
                                    put("signal_type", "offer")
                                    put("sdp", sdp.description)
                                })
                            } catch (_: Throwable) {}
                        }
                    }
                    override fun onCreateFailure(err: String?) {
                        setDiag(gen, "webrtc", MethodDiag("failed", "创建 Offer 失败: ${err ?: "unknown"}"))
                    }
                }, MediaConstraints())
            } catch (t: Throwable) {
                setDiag(gen, "webrtc", MethodDiag("failed", "WebRTC 启动异常: ${t.message}"))
            }
        }

        delay(13000L)
        if (synchronized(lock) { raceGen.get() == gen && diagWebRTC.status == "probing" }) {
            setDiag(gen, "webrtc", MethodDiag("failed", "WebRTC ICE 直连超时（已禁用 TURN 中继）"))
        }
    }

    private fun createWebRTCPCOnExecutor(gen: Long): PeerConnection? {
        val factory = service.rtcFactory ?: return null
        val iceServers = mutableListOf(PeerConnection.IceServer.builder("stun:${service.stunV4}").createIceServer())
        if (service.stunV4Alt.isNotEmpty()) {
            iceServers.add(PeerConnection.IceServer.builder("stun:${service.stunV4Alt}").createIceServer())
        }
        val rtcConfig = PeerConnection.RTCConfiguration(iceServers).apply {
            sdpSemantics = PeerConnection.SdpSemantics.UNIFIED_PLAN
            iceTransportsType = PeerConnection.IceTransportsType.ALL
        }
        val observer = object : PeerConnection.Observer {
            override fun onIceCandidate(cand: IceCandidate) {
                if (cand.sdp.lowercase().contains(" typ relay")) return
                service.sendSignal(JSONObject().apply {
                    put("type", "webrtc_signal")
                    put("target_device_id", info.deviceId)
                    put("signal_type", "ice")
                    put("candidate", JSONObject().apply {
                        put("candidate", cand.sdp)
                        put("sdpMid", cand.sdpMid)
                        put("sdpMLineIndex", cand.sdpMLineIndex)
                    })
                })
            }
            override fun onIceConnectionChange(newState: PeerConnection.IceConnectionState) {
                // CRITICAL: NEVER close PeerConnection synchronously inside WebRTC callback!
                if (newState == PeerConnection.IceConnectionState.FAILED) {
                    scope.launch(Dispatchers.IO) {
                        setDiag(gen, "webrtc", MethodDiag("failed", "WebRTC ICE 直连失败"))
                    }
                } else if (newState == PeerConnection.IceConnectionState.DISCONNECTED ||
                    newState == PeerConnection.IceConnectionState.CLOSED
                ) {
                    scope.launch(Dispatchers.IO) {
                        val wasActive = synchronized(lock) { activeMode == "webrtc" && raceGen.get() == gen }
                        if (wasActive) {
                            service.addLog("WARN", "与 ${info.deviceName} 的 WebRTC 直连断开，将重新发起 6 路直连竞速")
                            startDirectRace("WebRTC 断开重连")
                        }
                    }
                }
            }
            override fun onDataChannel(channel: DataChannel) {
                if (channel.label() == "directmesh-tun") attachDataChannel(channel, gen)
            }
            override fun onSignalingChange(s: PeerConnection.SignalingState) {}
            override fun onIceConnectionReceivingChange(b: Boolean) {}
            override fun onIceGatheringChange(s: PeerConnection.IceGatheringState) {}
            override fun onIceCandidatesRemoved(c: Array<out IceCandidate>) {}
            override fun onAddStream(s: MediaStream) {}
            override fun onRemoveStream(s: MediaStream) {}
            override fun onRenegotiationNeeded() {}
            override fun onAddTrack(r: RtpReceiver, s: Array<out MediaStream>) {}
        }

        val peerConn = try { factory.createPeerConnection(rtcConfig, observer) } catch (_: Throwable) { null } ?: return null
        val oldPc: PeerConnection?
        val oldDc: DataChannel?
        synchronized(lock) {
            if (raceGen.get() != gen) {
                try { peerConn.close() } catch (_: Throwable) {}
                return null
            }
            oldPc = pc
            oldDc = dc
            pc = peerConn
            dc = null
            pendingIce.clear()
            remoteDescSet = false
        }
        try { oldDc?.close() } catch (_: Throwable) {}
        try { oldPc?.close() } catch (_: Throwable) {}
        return peerConn
    }

    private fun attachDataChannel(channel: DataChannel, gen: Long) {
        synchronized(lock) {
            if (raceGen.get() != gen) {
                service.rtcExecutor.execute { try { channel.close() } catch (_: Throwable) {} }
                return
            }
            dc = channel
        }
        channel.registerObserver(object : DataChannel.Observer {
            override fun onBufferedAmountChange(previousAmount: Long) {}
            override fun onStateChange() {
                if (channel.state() == DataChannel.State.OPEN) {
                    val ping = ByteArray(9)
                    ping[0] = WireProto.PKT_KEEPALIVE
                    ByteBuffer.wrap(ping, 1, 8).putLong(System.currentTimeMillis())
                    try { channel.send(DataChannel.Buffer(ByteBuffer.wrap(ping), true)) } catch (_: Throwable) {}
                }
            }
            override fun onMessage(buffer: DataChannel.Buffer) {
                val data = ByteArray(buffer.data.remaining())
                buffer.data.get(data)
                if (data.isEmpty()) return
                synchronized(lock) { lastRxMs = System.currentTimeMillis() }
                when (data[0]) {
                    WireProto.PKT_DATA -> if (data.size > 1) handleDecryptedIPPacket(data, 1, data.size - 1)
                    WireProto.PKT_KEEPALIVE -> if (data.size >= 9) {
                        val ack = ByteArray(9)
                        ack[0] = WireProto.PKT_KEEPALIVE_ACK
                        System.arraycopy(data, 1, ack, 1, 8)
                        try { channel.send(DataChannel.Buffer(ByteBuffer.wrap(ack), true)) } catch (_: Throwable) {}
                        confirmWebRTCReady(gen, 0L)
                    }
                    WireProto.PKT_KEEPALIVE_ACK -> {
                        val rtt = if (data.size >= 9) (System.currentTimeMillis() - ByteBuffer.wrap(data, 1, 8).long).coerceAtLeast(0L) else 0L
                        confirmWebRTCReady(gen, rtt)
                    }
                }
            }
        })
    }

    private fun confirmWebRTCReady(gen: Long, rtt: Long) {
        var shouldNotify = false
        synchronized(lock) {
            if (raceGen.get() != gen) return
            val alreadyOk = diagWebRTC.status == "ok"
            val curRtt = if (rtt > 0) rtt else diagWebRTC.rttMs
            diagWebRTC = MethodDiag("ok", "WebRTC DataChannel 直连成功", curRtt)
            if (!alreadyOk && modePriority("webrtc") > modePriority(activeMode)) {
                activeMode = "webrtc"
                activeEndpoint = "WebRTC DataChannel (ICE直连)"
                state = "connected"
                failReason = ""
                rttMs = curRtt
                lastRxMs = System.currentTimeMillis()
                service.addLog("INFO", "已通过 [6. WebRTC直连] 连通 ${info.deviceName} (${info.virtualIp})")
            } else if (activeMode == "webrtc" && rtt > 0) {
                rttMs = rtt
            }
            shouldNotify = !alreadyOk
        }
        service.publishState()
        if (shouldNotify) raceNotify.trySend(Unit)
    }

    fun handleWebRTCSignal(sigType: String, sdp: String?, candObj: JSONObject?) {
        service.rtcExecutor.execute {
            try {
                when (sigType) {
                    "offer" -> {
                        if (sdp.isNullOrEmpty() || service.rtcFactory == null) return@execute
                        val gen = synchronized(lock) {
                            if (state == "connected" && modePriority(activeMode) > modePriority("webrtc")) return@execute
                            raceGen.get()
                        }
                        val peerConn = createWebRTCPCOnExecutor(gen) ?: return@execute
                        peerConn.setRemoteDescription(object : SimpleSdpObserver() {
                            override fun onSetSuccess() {
                                service.rtcExecutor.execute {
                                    try {
                                        flushPendingIce(peerConn)
                                        peerConn.createAnswer(object : SimpleSdpObserver() {
                                            override fun onCreateSuccess(ans: SessionDescription) {
                                                service.rtcExecutor.execute {
                                                    try {
                                                        peerConn.setLocalDescription(SimpleSdpObserver(), ans)
                                                        service.sendSignal(JSONObject().apply {
                                                            put("type", "webrtc_signal")
                                                            put("target_device_id", info.deviceId)
                                                            put("signal_type", "answer")
                                                            put("sdp", ans.description)
                                                        })
                                                    } catch (_: Throwable) {}
                                                }
                                            }
                                        }, MediaConstraints())
                                    } catch (_: Throwable) {}
                                }
                            }
                        }, SessionDescription(SessionDescription.Type.OFFER, sdp))
                    }
                    "answer" -> {
                        if (sdp.isNullOrEmpty()) return@execute
                        val peerConn = synchronized(lock) { pc } ?: return@execute
                        peerConn.setRemoteDescription(object : SimpleSdpObserver() {
                            override fun onSetSuccess() {
                                service.rtcExecutor.execute { try { flushPendingIce(peerConn) } catch (_: Throwable) {} }
                            }
                        }, SessionDescription(SessionDescription.Type.ANSWER, sdp))
                    }
                    "ice" -> {
                        if (candObj == null) return@execute
                        val candStr = candObj.optString("candidate", "")
                        if (candStr.isEmpty() || candStr.lowercase().contains(" typ relay")) return@execute
                        val ice = IceCandidate(candObj.optString("sdpMid", ""), candObj.optInt("sdpMLineIndex", 0), candStr)
                        val peerConn: PeerConnection?
                        synchronized(lock) {
                            if (pc == null || !remoteDescSet) {
                                pendingIce.add(ice)
                                return@execute
                            }
                            peerConn = pc
                        }
                        peerConn?.addIceCandidate(ice)
                    }
                }
            } catch (_: Throwable) {}
        }
    }

    private fun flushPendingIce(peerConn: PeerConnection) {
        val list: List<IceCandidate>
        synchronized(lock) {
            remoteDescSet = true
            list = pendingIce.toList()
            pendingIce.clear()
        }
        list.forEach { try { peerConn.addIceCandidate(it) } catch (_: Throwable) {} }
    }

    private fun scheduleCloseWebRTCLocked() {
        val oldDc = dc
        val oldPc = pc
        dc = null
        pc = null
        pendingIce.clear()
        remoteDescSet = false
        if (oldDc != null || oldPc != null) {
            service.rtcExecutor.execute {
                try { oldDc?.close() } catch (_: Throwable) {}
                try { oldPc?.close() } catch (_: Throwable) {}
            }
        }
    }

    private fun closeAuxTransportsLocked(keepMode: String) {
        if (keepMode != "webrtc") scheduleCloseWebRTCLocked()
        if (keepMode != "tcp_p2p") {
            val s = activeTcpSock
            activeTcpSock = null
            if (s != null) scope.launch(Dispatchers.IO) { try { s.close() } catch (_: Exception) {} }
        }
        if (keepMode != "sym_nat") {
            val c = activeSymChan
            activeSymChan = null
            if (c != null) scope.launch(Dispatchers.IO) { try { c.close() } catch (_: Exception) {} }
        }
    }

    private fun collectIPv4Targets(): List<InetSocketAddress> {
        val ep = synchronized(lock) { info.endpoints }
        val seen = LinkedHashSet<String>()
        val out = mutableListOf<InetSocketAddress>()
        fun add(s: String) {
            val tr = s.trim()
            if (tr.isNotEmpty() && seen.add(tr)) StunClient.parseEndpoint(tr)?.let { out.add(it) }
        }
        add(ep.ipv4Public)
        ep.ipv4Local.forEach { add(it) }
        return out
    }

    private fun mergeEndpoints(ep: Endpoints) {
        synchronized(lock) {
            val cur = info.endpoints
            info = info.copy(
                endpoints = Endpoints(
                    ipv6Endpoints = ep.ipv6Endpoints.ifEmpty { cur.ipv6Endpoints },
                    upnpEndpoint = ep.upnpEndpoint.ifEmpty { cur.upnpEndpoint },
                    ipv4Public = ep.ipv4Public.ifEmpty { cur.ipv4Public },
                    ipv4Local = ep.ipv4Local.ifEmpty { cur.ipv4Local },
                    natType = if (ep.natType != "unknown") ep.natType else cur.natType,
                    natPortDelta = if (ep.natType != "unknown") ep.natPortDelta else cur.natPortDelta,
                    tcpPublic = ep.tcpPublic.ifEmpty { cur.tcpPublic },
                    tcpLocal = ep.tcpLocal.ifEmpty { cur.tcpLocal }
                )
            )
        }
    }

    fun onPunchSync(ep: Endpoints) {
        mergeEndpoints(ep)
        scope.launch(Dispatchers.IO) {
            val targets = collectIPv4Targets()
            if (targets.isEmpty()) return@launch
            repeat(3) {
                val pkt = buildProbePing(WireProto.PATH_TAG_UDP_P2P)
                for (t in targets) service.sendUdp4(pkt, t)
                delay(40L)
            }
        }
    }

    private fun tagToMode(tag: Byte, isIPv6: Boolean): String {
        if (isIPv6 || tag == WireProto.PATH_TAG_IPV6) return "ipv6"
        return when (tag) {
            WireProto.PATH_TAG_UPNP -> "upnp"
            WireProto.PATH_TAG_SYM_NAT -> "sym_nat"
            else -> "udp_p2p"
        }
    }

    fun onUdpPacket(pktType: Byte, plain: ByteArray, from: InetSocketAddress, isIPv6: Boolean) {
        synchronized(lock) { lastRxMs = System.currentTimeMillis() }
        when (pktType) {
            WireProto.PKT_PROBE_PING -> {
                if (plain.size < 9) return
                val tag = plain[0]
                val pong = cipher.seal(WireProto.PKT_PROBE_PONG, plain, 0, 9)
                if (isIPv6) service.sendUdp6(pong, from) else service.sendUdp4(pong, from)
                val targetMode = tagToMode(tag, isIPv6)
                val curMode = synchronized(lock) { activeMode }
                if (modePriority(targetMode) > modePriority(curMode)) {
                    val rev = buildProbePing(tag)
                    if (isIPv6) service.sendUdp6(rev, from) else service.sendUdp4(rev, from)
                }
            }
            WireProto.PKT_PROBE_PONG -> {
                if (plain.size < 9) return
                val tag = plain[0]
                val ts = ByteBuffer.wrap(plain, 1, 8).long
                val rtt = (System.currentTimeMillis() - ts).coerceAtLeast(0L)
                val mode = tagToMode(tag, isIPv6)
                val epStr = StunClient.formatEndpoint(from)

                synchronized(lock) {
                    when (mode) {
                        "ipv6" -> diagIPv6 = MethodDiag("ok", "IPv6 直连成功 ($epStr)", rtt)
                        "upnp" -> diagUPnP = MethodDiag("ok", "UPnP/NAT-PMP 映射直连成功 ($epStr)", rtt)
                        "sym_nat" -> diagSymNAT = MethodDiag("ok", "对称 NAT 预测/生日打洞成功 ($epStr)", rtt)
                        else -> diagUDPP2P = MethodDiag("ok", "UDP P2P 打洞成功 ($epStr)", rtt)
                    }
                    if (modePriority(mode) > modePriority(activeMode)) {
                        activeMode = mode
                        activeUdpAddr = from
                        activeEndpoint = epStr
                        state = "connected"
                        failReason = ""
                        rttMs = rtt
                        service.addLog("INFO", "已通过 [${modeLabel(mode)}] 连通 ${info.deviceName} (${info.virtualIp}) (${rtt}ms)")
                    } else if (activeMode == mode) {
                        activeUdpAddr = from
                        activeEndpoint = epStr
                        rttMs = rtt
                    }
                }
                service.publishState()
                raceNotify.trySend(Unit)
            }
            WireProto.PKT_KEEPALIVE -> {
                if (plain.size >= 8) {
                    val ack = cipher.seal(WireProto.PKT_KEEPALIVE_ACK, plain, 0, 8)
                    if (isIPv6) service.sendUdp6(ack, from) else service.sendUdp4(ack, from)
                    adoptAuthenticatedUdpLink(from, isIPv6)
                }
            }
            WireProto.PKT_KEEPALIVE_ACK -> {
                if (plain.size >= 8) {
                    val rtt = (System.currentTimeMillis() - ByteBuffer.wrap(plain, 0, 8).long).coerceAtLeast(0L)
                    synchronized(lock) { rttMs = rtt }
                    service.publishState()
                }
            }
            WireProto.PKT_DATA -> {
                adoptAuthenticatedUdpLink(from, isIPv6)
                handleDecryptedIPPacket(plain, 0, plain.size)
            }
        }
    }

    private fun adoptAuthenticatedUdpLink(from: InetSocketAddress, isIPv6: Boolean) {
        val inMode = if (isIPv6) "ipv6" else "udp_p2p"
        val epStr = StunClient.formatEndpoint(from)
        var notify = false
        synchronized(lock) {
            if (state != "connected" || modePriority(inMode) > modePriority(activeMode)) {
                activeMode = inMode
                activeUdpAddr = from
                activeEndpoint = epStr
                state = "connected"
                failReason = ""
                if (isIPv6) diagIPv6 = MethodDiag("ok", "IPv6 直连成功 ($epStr)", rttMs)
                else diagUDPP2P = MethodDiag("ok", "UDP P2P 直连成功 ($epStr)", rttMs)
                notify = true
                service.addLog("INFO", "收到对端加密流量，已同步 [${modeLabel(inMode)}] 双向链路 ${info.deviceName}")
            } else if ((isIPv6 && activeMode == "ipv6") || (!isIPv6 && activeMode in listOf("upnp", "udp_p2p", "sym_nat"))) {
                activeUdpAddr = from
                activeEndpoint = epStr
            }
        }
        if (notify) {
            service.publishState()
            raceNotify.trySend(Unit)
        }
    }

    private fun handleDecryptedIPPacket(buf: ByteArray, offset: Int, len: Int) {
        if (len < 20 || ((buf[offset].toInt() ushr 4) and 0x0F) != 4) return
        val srcIp = "${buf[offset + 12].toInt() and 0xFF}.${buf[offset + 13].toInt() and 0xFF}." +
            "${buf[offset + 14].toInt() and 0xFF}.${buf[offset + 15].toInt() and 0xFF}"
        synchronized(lock) {
            if (srcIp != info.virtualIp) return
            rxBytes += len
        }
        service.writeToTun(buf, offset, len)
    }

    fun sendIPPacket(pkt: ByteArray, len: Int) {
        val mode: String; val addr: InetSocketAddress?; val symChan: DatagramChannel?; val tcpSock: Socket?; val channel: DataChannel?
        synchronized(lock) {
            if (state != "connected") return
            mode = activeMode; addr = activeUdpAddr; symChan = activeSymChan; tcpSock = activeTcpSock; channel = dc
        }
        val ok = when (mode) {
            "ipv6" -> if (addr != null) service.sendUdp6(cipher.seal(WireProto.PKT_DATA, pkt, 0, len), addr) else false
            "upnp", "udp_p2p" -> if (addr != null) service.sendUdp4(cipher.seal(WireProto.PKT_DATA, pkt, 0, len), addr) else false
            "sym_nat" -> {
                val wire = cipher.seal(WireProto.PKT_DATA, pkt, 0, len)
                if (symChan != null && symChan.isOpen && addr != null) {
                    try { symChan.send(ByteBuffer.wrap(wire), addr) > 0 } catch (_: Exception) { false }
                } else if (addr != null) service.sendUdp4(wire, addr) else false
            }
            "tcp_p2p" -> if (tcpSock != null) {
                val wire = cipher.seal(WireProto.PKT_DATA, pkt, 0, len)
                synchronized(tcpWriteLock) { TcpP2P.writeFramed(tcpSock, wire) }
            } else false
            "webrtc" -> if (channel != null && channel.state() == DataChannel.State.OPEN) {
                val wire = ByteArray(1 + len)
                wire[0] = WireProto.PKT_DATA
                System.arraycopy(pkt, 0, wire, 1, len)
                try { channel.send(DataChannel.Buffer(ByteBuffer.wrap(wire), true)) } catch (_: Throwable) { false }
            } else false
            else -> false
        }
        if (ok) synchronized(lock) { txBytes += len }
    }

    fun sendKeepaliveIfConnected() {
        val st: String; val mode: String; val addr: InetSocketAddress?; val symChan: DatagramChannel?; val tcpSock: Socket?; val channel: DataChannel?; val lastRx: Long; val name: String
        synchronized(lock) {
            st = state; mode = activeMode; addr = activeUdpAddr; symChan = activeSymChan; tcpSock = activeTcpSock; channel = dc; lastRx = lastRxMs; name = info.deviceName
        }
        if (st != "connected") return
        if (lastRx > 0 && System.currentTimeMillis() - lastRx > 20000L) {
            service.addLog("WARN", "节点 $name 直连保活超时（20s 无响应），重新发起 6 路直连竞速")
            scope.launch(Dispatchers.IO) { startDirectRace("保活超时重连") }
            return
        }
        val ts = ByteArray(8)
        ByteBuffer.wrap(ts).putLong(System.currentTimeMillis())
        when (mode) {
            "ipv6" -> if (addr != null) service.sendUdp6(cipher.seal(WireProto.PKT_KEEPALIVE, ts), addr)
            "upnp", "udp_p2p" -> if (addr != null) service.sendUdp4(cipher.seal(WireProto.PKT_KEEPALIVE, ts), addr)
            "sym_nat" -> {
                val wire = cipher.seal(WireProto.PKT_KEEPALIVE, ts)
                if (symChan != null && symChan.isOpen && addr != null) {
                    try { symChan.send(ByteBuffer.wrap(wire), addr) } catch (_: Exception) {}
                } else if (addr != null) service.sendUdp4(wire, addr)
            }
            "tcp_p2p" -> if (tcpSock != null) {
                synchronized(tcpWriteLock) { TcpP2P.writeFramed(tcpSock, cipher.seal(WireProto.PKT_KEEPALIVE, ts)) }
            }
            "webrtc" -> if (channel != null && channel.state() == DataChannel.State.OPEN) {
                val wire = ByteArray(9)
                wire[0] = WireProto.PKT_KEEPALIVE
                System.arraycopy(ts, 0, wire, 1, 8)
                try { channel.send(DataChannel.Buffer(ByteBuffer.wrap(wire), true)) } catch (_: Throwable) {}
            }
        }
    }

    private fun setDiag(gen: Long, method: String, d: MethodDiag) {
        synchronized(lock) {
            if (raceGen.get() != gen) return
            when (method) {
                "ipv6" -> diagIPv6 = d
                "upnp" -> diagUPnP = d
                "udp_p2p" -> diagUDPP2P = d
                "sym_nat" -> diagSymNAT = d
                "tcp_p2p" -> diagTCPP2P = d
                "webrtc" -> diagWebRTC = d
            }
        }
        service.publishState()
        raceNotify.trySend(Unit)
    }

    private fun higherMethodsDoneLocked(mode: String): Boolean {
        val prio = modePriority(mode)
        val checks = listOf(
            "ipv6" to diagIPv6.status,
            "upnp" to diagUPnP.status,
            "udp_p2p" to diagUDPP2P.status,
            "sym_nat" to diagSymNAT.status,
            "tcp_p2p" to diagTCPP2P.status
        )
        return checks.none { (m, st) -> modePriority(m) > prio && !isTerminalFail(st) }
    }

    private suspend fun arbitrateRace(gen: Long) {
        val deadlineMs = System.currentTimeMillis() + 14000L
        var graceEndMs = 0L

        while (true) {
            val now = System.currentTimeMillis()
            val remain = deadlineMs - now
            val waitMs = if (graceEndMs > 0) minOf(remain, graceEndMs - now) else remain
            if (waitMs <= 0) {
                finalizeOnTimeout(gen)
                return
            }
            val triggered = withTimeoutOrNull(waitMs) { raceNotify.receive() } != null
            if (!triggered) {
                finalizeOnTimeout(gen)
                return
            }

            val done = synchronized(lock) {
                if (raceGen.get() != gen) return
                if (activeMode.isNotEmpty()) {
                    if (higherMethodsDoneLocked(activeMode)) {
                        closeAuxTransportsLocked(activeMode)
                        true
                    } else {
                        if (graceEndMs == 0L) graceEndMs = System.currentTimeMillis() + 2500L
                        false
                    }
                } else if (isTerminalFail(diagIPv6.status) &&
                    isTerminalFail(diagUPnP.status) &&
                    isTerminalFail(diagUDPP2P.status) &&
                    isTerminalFail(diagSymNAT.status) &&
                    isTerminalFail(diagTCPP2P.status) &&
                    isTerminalFail(diagWebRTC.status)
                ) {
                    declareFailedLocked()
                    true
                } else false
            }
            if (done) {
                service.publishState()
                return
            }
        }
    }

    private fun finalizeOnTimeout(gen: Long) {
        synchronized(lock) {
            if (raceGen.get() != gen) return
            if (activeMode.isNotEmpty()) {
                closeAuxTransportsLocked(activeMode)
                return
            }
            if (diagIPv6.status == "probing") diagIPv6 = MethodDiag("failed", "IPv6 探测超时")
            if (diagUPnP.status == "probing") diagUPnP = MethodDiag("failed", "UPnP/NAT-PMP 直连超时")
            if (diagUDPP2P.status == "probing") diagUDPP2P = MethodDiag("failed", "UDP P2P 打洞超时")
            if (diagSymNAT.status == "probing") diagSymNAT = MethodDiag("failed", "对称 NAT 预测/生日攻击超时")
            if (diagTCPP2P.status == "probing") diagTCPP2P = MethodDiag("failed", "TCP P2P 打洞超时")
            if (diagWebRTC.status == "probing") diagWebRTC = MethodDiag("failed", "WebRTC ICE 直连超时")
            declareFailedLocked()
        }
        service.publishState()
    }

    private fun declareFailedLocked() {
        closeAuxTransportsLocked("")
        state = "failed"
        activeMode = ""
        activeUdpAddr = null
        activeEndpoint = ""
        failReason = "6路直连均失败（已禁用中继）| IPv6:${diagIPv6.detail} | UPnP:${diagUPnP.detail} | UDP:${diagUDPP2P.detail} | 对称NAT:${diagSymNAT.detail} | TCP:${diagTCPP2P.detail} | WebRTC:${diagWebRTC.detail}"
        service.addLog("ERROR", "节点 ${info.deviceName} (${info.virtualIp}) 宣告连接失败")
    }
}

open class SimpleSdpObserver : SdpObserver {
    override fun onCreateSuccess(sdp: SessionDescription) {}
    override fun onSetSuccess() {}
    override fun onCreateFailure(error: String?) {}
    override fun onSetFailure(error: String?) {}
}
