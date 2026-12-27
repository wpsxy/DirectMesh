package com.directmesh.app

import android.app.Notification
import android.app.NotificationChannel
import android.app.NotificationManager
import android.app.PendingIntent
import android.content.Context
import android.content.Intent
import android.net.VpnService
import android.os.Build
import android.os.ParcelFileDescriptor
import android.system.OsConstants
import androidx.core.app.NotificationCompat
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.Job
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.cancel
import kotlinx.coroutines.delay
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.launch
import okhttp3.MediaType.Companion.toMediaType
import okhttp3.OkHttpClient
import okhttp3.Request
import okhttp3.RequestBody.Companion.toRequestBody
import okhttp3.Response
import okhttp3.WebSocket
import okhttp3.WebSocketListener
import org.json.JSONArray
import org.json.JSONObject
import org.webrtc.PeerConnectionFactory
import java.io.FileInputStream
import java.io.FileOutputStream
import java.net.DatagramPacket
import java.net.DatagramSocket
import java.net.Inet6Address
import java.net.InetAddress
import java.net.InetSocketAddress
import java.net.ServerSocket
import java.net.Socket
import java.security.SecureRandom
import java.text.SimpleDateFormat
import java.util.Date
import java.util.Locale
import java.util.concurrent.ConcurrentHashMap
import java.util.concurrent.ExecutorService
import java.util.concurrent.Executors
import java.util.concurrent.TimeUnit
import java.util.concurrent.atomic.AtomicBoolean

class DirectMeshVpnService : VpnService() {

    companion object {
        const val ACTION_START = "com.directmesh.app.START"
        const val ACTION_STOP = "com.directmesh.app.STOP"
        const val ACTION_RETRY_PEER = "com.directmesh.app.RETRY_PEER"
        const val ACTION_RELOAD_SPLIT = "com.directmesh.app.RELOAD_SPLIT"
        const val EXTRA_PEER_ID = "peer_id"

        fun getSplitConfig(ctx: Context): Pair<String, Set<String>> {
            val prefs = ctx.getSharedPreferences("directmesh_prefs", Context.MODE_PRIVATE)
            val mode = prefs.getString("split_mode", "all") ?: "all"
            val apps = prefs.getStringSet("split_apps", emptySet())?.toSet() ?: emptySet()
            return Pair(mode, apps)
        }

        fun saveSplitConfig(ctx: Context, mode: String, packages: Set<String>) {
            val norm = when (mode) {
                "whitelist", "blacklist" -> mode
                else -> "all"
            }
            val prefs = ctx.getSharedPreferences("directmesh_prefs", Context.MODE_PRIVATE)
            prefs.edit()
                .putString("split_mode", norm)
                .putStringSet("split_apps", packages.toSet())
                .apply()
        }
        private const val CHANNEL_ID = "directmesh_vpn"
        private const val NOTIF_ID = 1001
        private val DEFAULT_SERVER_URL: String = BuildConfig.DEFAULT_SERVER_URL

        private val _uiState = MutableStateFlow(MeshUiState())
        val uiState: StateFlow<MeshUiState> = _uiState

        @Volatile
        var instance: DirectMeshVpnService? = null
            private set

        fun loadPrefsState(ctx: Context) {
            val prefs = ctx.getSharedPreferences("directmesh_prefs", Context.MODE_PRIVATE)
            val cur = _uiState.value
            _uiState.value = cur.copy(
                loggedIn = !prefs.getString("token", "").isNullOrEmpty(),
                serverUrl = "内置官方节点",
                username = prefs.getString("username", "") ?: "",
                deviceName = prefs.getString("device_name", Build.MODEL ?: "Android") ?: "Android",
                virtualIp = prefs.getString("virtual_ip", "") ?: ""
            )
        }

        fun ensureIdentity(ctx: Context): Triple<String, MeshKeyPair, String> {
            val prefs = ctx.getSharedPreferences("directmesh_prefs", Context.MODE_PRIVATE)
            var devId = prefs.getString("device_id", "") ?: ""
            if (devId.length != 32) {
                val b = ByteArray(16)
                SecureRandom().nextBytes(b)
                devId = PeerCipher.bytesToHex(b)
                prefs.edit().putString("device_id", devId).apply()
            }
            val privB64 = prefs.getString("private_key", "") ?: ""
            val kp = if (privB64.isNotEmpty()) {
                try { MeshKeyPair.fromPrivateBase64(privB64) } catch (_: Exception) { MeshKeyPair.generate() }
            } else {
                MeshKeyPair.generate()
            }
            if (privB64.isEmpty()) {
                prefs.edit().putString("private_key", kp.privBase64).apply()
            }
            val devName = prefs.getString("device_name", Build.MODEL ?: "Android") ?: "Android"
            return Triple(devId, kp, devName)
        }

        fun authAndBind(
            ctx: Context,
            action: String,
            serverUrlRaw: String,
            username: String,
            password: String,
            deviceName: String
        ): Result<String> {
            return try {
                var serverUrl = serverUrlRaw.trim().trimEnd('/')
                if (serverUrl.isEmpty() || serverUrl == "内置官方节点") {
                    serverUrl = DEFAULT_SERVER_URL
                }
                if (!serverUrl.startsWith("http://") && !serverUrl.startsWith("https://")) {
                    serverUrl = "http://$serverUrl"
                }
                val client = OkHttpClient.Builder()
                    .connectTimeout(10, TimeUnit.SECONDS)
                    .readTimeout(15, TimeUnit.SECONDS)
                    .build()
                val jsonType = "application/json; charset=utf-8".toMediaType()
                val authBody = JSONObject().apply {
                    put("username", username.trim())
                    put("password", password)
                }.toString().toRequestBody(jsonType)

                val ep = if (action == "register") "/api/register" else "/api/login"
                val authResp = client.newCall(Request.Builder().url(serverUrl + ep).post(authBody).build()).execute()
                val authText = authResp.body?.string() ?: ""
                val authJson = try { JSONObject(authText) } catch (_: Exception) { JSONObject() }
                if (!authResp.isSuccessful) {
                    return Result.failure(Exception(authJson.optString("error", "认证失败 HTTP ${authResp.code}")))
                }
                val token = authJson.getString("token")
                val confirmedUser = authJson.getJSONObject("user").getString("username")

                val prefs = ctx.getSharedPreferences("directmesh_prefs", Context.MODE_PRIVATE)
                val prevUser = prefs.getString("username", "") ?: ""
                if (prevUser.isNotEmpty() && !prevUser.equals(confirmedUser, ignoreCase = true)) {
                    val b = ByteArray(16)
                    SecureRandom().nextBytes(b)
                    prefs.edit().putString("device_id", PeerCipher.bytesToHex(b)).apply()
                }

                var (devId, kp, defaultName) = ensureIdentity(ctx)
                val finalName = deviceName.trim().ifEmpty { defaultName }

                fun doBind(id: String): Pair<Boolean, JSONObject> {
                    val bindBody = JSONObject().apply {
                        put("device_id", id)
                        put("device_name", finalName)
                        put("platform", "android")
                        put("public_key", kp.pubBase64)
                    }.toString().toRequestBody(jsonType)
                    val bindResp = client.newCall(
                        Request.Builder()
                            .url("$serverUrl/api/device/bind")
                            .addHeader("Authorization", "Bearer $token")
                            .post(bindBody)
                            .build()
                    ).execute()
                    val bindText = bindResp.body?.string() ?: ""
                    val bindJson = try { JSONObject(bindText) } catch (_: Exception) { JSONObject() }
                    return Pair(bindResp.isSuccessful, bindJson)
                }

                var (ok, bindJson) = doBind(devId)
                if (!ok && bindJson.optString("error").contains("已绑定到其他账号")) {
                    val b = ByteArray(16)
                    SecureRandom().nextBytes(b)
                    devId = PeerCipher.bytesToHex(b)
                    prefs.edit().putString("device_id", devId).apply()
                    val retry = doBind(devId)
                    ok = retry.first
                    bindJson = retry.second
                }
                if (!ok) {
                    return Result.failure(Exception(bindJson.optString("error", "绑定设备失败")))
                }

                val vip = bindJson.getJSONObject("device").getString("virtual_ip")
                prefs.edit()
                    .putString("server_url", serverUrl)
                    .putString("username", confirmedUser)
                    .putString("token", token)
                    .putString("device_name", finalName)
                    .putString("virtual_ip", vip)
                    .putString("stun_v4", bindJson.optString("stun_server", ""))
                    .putString("stun_v4_alt", bindJson.optString("stun_server2", ""))
                    .putString("stun_v6", bindJson.optString("stun_ipv6", ""))
                    .putString("tcp_reflector", bindJson.optString("tcp_reflector", ""))
                    .apply()
                loadPrefsState(ctx)
                Result.success(vip)
            } catch (e: Exception) {
                Result.failure(Exception("连接控制服务失败，请检查网络连接"))
            }
        }

        fun logout(ctx: Context) {
            val prefs = ctx.getSharedPreferences("directmesh_prefs", Context.MODE_PRIVATE)
            val oldServer = prefs.getString("server_url", "") ?: ""
            val oldToken = prefs.getString("token", "") ?: ""
            val oldDevId = prefs.getString("device_id", "") ?: ""

            val b = ByteArray(16)
            SecureRandom().nextBytes(b)
            val newDevId = PeerCipher.bytesToHex(b)

            prefs.edit()
                .remove("token")
                .remove("username")
                .remove("virtual_ip")
                .putString("device_id", newDevId)
                .apply()
            loadPrefsState(ctx)

            if (oldServer.isNotEmpty() && oldToken.isNotEmpty() && oldDevId.isNotEmpty()) {
                Thread {
                    try {
                        val c = OkHttpClient.Builder().connectTimeout(3, TimeUnit.SECONDS).build()
                        val req = Request.Builder()
                            .url("$oldServer/api/devices/$oldDevId")
                            .addHeader("Authorization", "Bearer $oldToken")
                            .delete()
                            .build()
                        c.newCall(req).execute().close()
                    } catch (_: Exception) {}
                }.start()
            }
        }
    }

    private val scope = CoroutineScope(SupervisorJob() + Dispatchers.IO)
    // Dedicated single-thread executor for ALL WebRTC JNI calls (eliminates main-thread freeze & callback SIGABRT!)
    val rtcExecutor: ExecutorService = Executors.newSingleThreadExecutor { r ->
        Thread(r, "dm-webrtc").apply { isDaemon = true }
    }
    private val httpClient = OkHttpClient.Builder()
        .pingInterval(25, TimeUnit.SECONDS)
        .connectTimeout(10, TimeUnit.SECONDS)
        .build()

    lateinit var deviceId: String
        private set
    lateinit var keyPair: MeshKeyPair
        private set

    @Volatile var stunV4: String = ""
    @Volatile var stunV4Alt: String = ""
    @Volatile var stunV6: String = ""
    @Volatile var tcpReflector: String = ""
    @Volatile var rtcFactory: PeerConnectionFactory? = null
        private set
    @Volatile var tcpLocalPort: Int = 0
        private set

    private var serverUrl: String = DEFAULT_SERVER_URL
    private var token: String = ""
    private var virtualIp: String = ""
    private var deviceName: String = ""
    private var username: String = ""
    @Volatile private var upnpProto: String = ""

    @Volatile private var running = false
    @Volatile private var wsConnected = false
    private var ws: WebSocket? = null
    private var tunPfd: ParcelFileDescriptor? = null
    private var tunOut: FileOutputStream? = null
    private val tunWriteLock = Any()

    private var udp4: DatagramSocket? = null
    private var udp6: DatagramSocket? = null
    private var tcpServer: ServerSocket? = null
    @Volatile private var localEndpoints = Endpoints()
    @Volatile private var lastStunV4: InetSocketAddress? = null
    @Volatile private var lastStunV4Alt: InetSocketAddress? = null
    @Volatile private var lastStunV6: InetSocketAddress? = null

    private val peersById = ConcurrentHashMap<String, PeerSession>()
    private val peersByIp = ConcurrentHashMap<String, PeerSession>()
    private val logsLock = Any()
    private val logs = ArrayDeque<String>(100)
    private var workerJob: Job? = null

    // State publish throttling (prevents UI/Notification flooding & ANR)
    private val publishPending = AtomicBoolean(false)
    @Volatile private var lastNotifText: String = ""
    @Volatile private var lastNotifMs: Long = 0L

    override fun onCreate() {
        super.onCreate()
        instance = this
        ensureNotificationChannel()
        // Initialize WebRTC off the UI main thread!
        rtcExecutor.execute { initWebRTC() }
    }

    private fun initWebRTC() {
        try {
            val initOpts = PeerConnectionFactory.InitializationOptions.builder(applicationContext)
                .createInitializationOptions()
            PeerConnectionFactory.initialize(initOpts)
            rtcFactory = PeerConnectionFactory.builder().createPeerConnectionFactory()
        } catch (t: Throwable) {
            addLog("WARN", "WebRTC 初始化跳过: ${t.message}")
        }
    }

    override fun onStartCommand(intent: Intent?, flags: Int, startId: Int): Int {
        when (intent?.action) {
            ACTION_STOP -> {
                scope.launch(Dispatchers.IO) {
                    stopMesh()
                    stopSelf()
                }
                return START_NOT_STICKY
            }
            ACTION_RETRY_PEER -> {
                val pid = intent.getStringExtra(EXTRA_PEER_ID)
                if (!pid.isNullOrEmpty()) {
                    scope.launch(Dispatchers.IO) {
                        peersById[pid]?.startDirectRace("用户手动重试 6 路直连")
                    }
                }
                return START_STICKY
            }
            ACTION_RELOAD_SPLIT -> {
                scope.launch(Dispatchers.IO) {
                    if (running) {
                        addLog("INFO", "应用分流规则已更新，正在平滑重建 VPN 通道...")
                        stopMesh()
                        kotlinx.coroutines.delay(250)
                        startMesh()
                    }
                }
                return START_STICKY
            }
            else -> {
                // Must call startForeground quickly on main thread, then do ALL heavy work on IO thread!
                try {
                    startForeground(NOTIF_ID, buildNotification("正在启动 DirectMesh..."))
                } catch (_: Exception) {}
                scope.launch(Dispatchers.IO) { startMesh() }
                return START_STICKY
            }
        }
    }

    override fun onRevoke() {
        scope.launch(Dispatchers.IO) { stopMesh() }
        super.onRevoke()
    }

    override fun onDestroy() {
        val f = rtcFactory
        rtcFactory = null
        rtcExecutor.execute {
            try { f?.dispose() } catch (_: Throwable) {}
        }
        Thread {
            stopMesh()
            scope.cancel()
            rtcExecutor.shutdown()
        }.start()
        instance = null
        super.onDestroy()
    }

    private fun startMesh() {
        if (running) return
        val prefs = getSharedPreferences("directmesh_prefs", Context.MODE_PRIVATE)
        token = prefs.getString("token", "") ?: ""
        serverUrl = prefs.getString("server_url", DEFAULT_SERVER_URL) ?: DEFAULT_SERVER_URL
        virtualIp = prefs.getString("virtual_ip", "") ?: ""
        username = prefs.getString("username", "") ?: ""
        stunV4 = prefs.getString("stun_v4", "") ?: ""
        stunV4Alt = prefs.getString("stun_v4_alt", "") ?: ""
        stunV6 = prefs.getString("stun_v6", "") ?: ""
        tcpReflector = prefs.getString("tcp_reflector", "") ?: ""

        val (id, kp, name) = ensureIdentity(this)
        deviceId = id
        keyPair = kp
        deviceName = name

        if (token.isEmpty() || virtualIp.isEmpty()) {
            addLog("ERROR", "未登录或未分配虚拟 IP，无法启动 VPN")
            stopSelf()
            return
        }

        // 1. Establish Android TUN interface (IPv4 10.1.16.0/24 + Per-App Split Tunneling)
        try {
            val builder = Builder()
                .setSession("DirectMesh")
                .addAddress(virtualIp, 24)
                .addRoute("10.1.16.0", 24)
                .setMtu(1280)
            if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.Q) {
                try { builder.setMetered(false) } catch (_: Exception) {}
            }
            try { builder.allowFamily(OsConstants.AF_INET6) } catch (_: Exception) {}

            val (splitMode, splitApps) = getSplitConfig(this)
            when (splitMode) {
                "whitelist" -> {
                    var added = 0
                    for (pkg in splitApps) {
                        if (pkg == packageName) continue
                        try {
                            builder.addAllowedApplication(pkg)
                            added++
                        } catch (_: Exception) {}
                    }
                    if (added == 0) {
                        // Empty whitelist: keep all other apps strictly direct by only attaching self
                        try { builder.addAllowedApplication(packageName) } catch (_: Exception) {}
                        addLog("INFO", "应用分流[白名单]：列表为空，当前所有第三方应用均强制直连")
                    } else {
                        addLog("INFO", "应用分流[白名单]：仅 $added 个选定应用走 DirectMesh，其余所有应用完全直连")
                    }
                }
                "blacklist" -> {
                    try { builder.addDisallowedApplication(packageName) } catch (_: Exception) {}
                    var excluded = 0
                    for (pkg in splitApps) {
                        if (pkg == packageName) continue
                        try {
                            builder.addDisallowedApplication(pkg)
                            excluded++
                        } catch (_: Exception) {}
                    }
                    addLog("INFO", "应用分流[直连排除]：已排除 $excluded 个应用强制直连，其余可访问 10.1.16.x")
                }
                else -> {
                    try { builder.addDisallowedApplication(packageName) } catch (_: Exception) {}
                }
            }

            tunPfd = builder.establish()
            if (tunPfd == null) {
                addLog("ERROR", "系统拒绝建立 VPN 虚拟网卡")
                stopSelf()
                return
            }
            tunOut = FileOutputStream(tunPfd!!.fileDescriptor)
            addLog("INFO", "Android VPN 虚拟网卡已启动，IP: $virtualIp/24 (MTU 1280)")
        } catch (e: Exception) {
            addLog("ERROR", "启动 VpnService 失败: ${e.message}")
            stopSelf()
            return
        }

        // 2. Open UDP IPv4, UDP IPv6 (wildcard :: via raw 16 zero bytes, zero DNS!), and reusable TCP sockets
        try {
            udp4 = DatagramSocket(0, InetAddress.getByAddress(byteArrayOf(0, 0, 0, 0))).also { protect(it) }
        } catch (e: Exception) {
            addLog("ERROR", "打开 IPv4 UDP 失败: ${e.message}")
        }
        try {
            udp6 = DatagramSocket(InetSocketAddress(InetAddress.getByAddress(ByteArray(16)), 0)).also { protect(it) }
        } catch (e: Exception) {
            addLog("WARN", "本机未启用 IPv6 UDP: ${e.message}")
        }
        try {
            tcpServer = TcpP2P.listenReusable()
            tcpLocalPort = tcpServer!!.localPort
        } catch (e: Exception) {
            addLog("WARN", "TCP P2P 监听失败: ${e.message}")
        }

        running = true
        publishStateNow()

        // Dedicated daemon threads for blocking I/O (NEVER starve Dispatchers.IO!)
        Thread({ tunReadLoop() }, "dm-tun-rx").apply { isDaemon = true; start() }
        udp4?.let { sock -> Thread({ udpReadLoop(sock, false) }, "dm-udp4-rx").apply { isDaemon = true; start() } }
        udp6?.let { sock -> Thread({ udpReadLoop(sock, true) }, "dm-udp6-rx").apply { isDaemon = true; start() } }
        tcpServer?.let { srv -> Thread({ tcpAcceptLoop(srv) }, "dm-tcp-accept").apply { isDaemon = true; start() } }

        workerJob = scope.launch(Dispatchers.IO) {
            launch { endpointDiscoveryLoop() }
            launch { wsLoop() }
            launch { keepaliveLoop() }
        }
    }

    private fun stopMesh() {
        if (!running && tunPfd == null) return
        running = false
        wsConnected = false
        workerJob?.cancel()
        workerJob = null
        try { ws?.close(1000, "stopped") } catch (_: Exception) {}
        ws = null
        peersById.values.forEach { it.close() }
        peersById.clear()
        peersByIp.clear()
        try { udp4?.close() } catch (_: Exception) {}
        try { udp6?.close() } catch (_: Exception) {}
        try { tcpServer?.close() } catch (_: Exception) {}
        udp4 = null; udp6 = null; tcpServer = null; tcpLocalPort = 0
        try { tunPfd?.close() } catch (_: Exception) {}
        tunPfd = null; tunOut = null
        addLog("INFO", "已停止 DirectMesh VPN")
        publishStateNow()
    }

    fun protectSocket(s: DatagramSocket) { try { protect(s) } catch (_: Exception) {} }
    fun protectTcp(s: Socket) { try { protect(s) } catch (_: Exception) {} }

    private fun tunReadLoop() {
        val pfd = tunPfd ?: return
        val input = FileInputStream(pfd.fileDescriptor)
        val buf = ByteArray(2048)
        while (running) {
            val n = try { input.read(buf) } catch (_: Exception) { -1 }
            if (n <= 0) {
                if (!running) break
                try { Thread.sleep(10) } catch (_: Exception) { break }
                continue
            }
            if (n < 20 || ((buf[0].toInt() ushr 4) and 0x0F) != 4) continue
            val dstIp = "${buf[16].toInt() and 0xFF}.${buf[17].toInt() and 0xFF}." +
                "${buf[18].toInt() and 0xFF}.${buf[19].toInt() and 0xFF}"
            peersByIp[dstIp]?.sendIPPacket(buf, n)
        }
    }

    fun writeToTun(buf: ByteArray, offset: Int, len: Int) {
        synchronized(tunWriteLock) {
            try { tunOut?.write(buf, offset, len) } catch (_: Exception) {}
        }
    }

    private fun tcpAcceptLoop(srv: ServerSocket) {
        while (running && !srv.isClosed) {
            val sock = try { srv.accept() } catch (_: Exception) {
                if (!running) break
                continue
            }
            scope.launch(Dispatchers.IO) {
                try {
                    sock.tcpNoDelay = true
                    sock.soTimeout = 5000
                    val din = TcpP2P.wrapInput(sock)
                    val raw = TcpP2P.readFramed(din)
                    if (raw == null || raw.size < WireProto.HEADER_LEN + WireProto.AEAD_TAG_LEN) {
                        sock.close()
                        return@launch
                    }
                    val senderId = PeerCipher.bytesToHex(raw, 1, 16)
                    val peer = peersById[senderId]
                    if (peer == null) {
                        sock.close()
                        return@launch
                    }
                    val opened = peer.cipher.open(raw, raw.size)
                    if (opened == null) {
                        sock.close()
                        return@launch
                    }
                    peer.adoptInboundTcp(sock, opened.first, opened.second)
                } catch (_: Exception) {
                    try { sock.close() } catch (_: Exception) {}
                }
            }
        }
    }

    private fun udpReadLoop(sock: DatagramSocket, isIPv6: Boolean) {
        val buf = ByteArray(2048)
        val pkt = DatagramPacket(buf, buf.size)
        val altPort = stunV4Alt.substringAfterLast(':').toIntOrNull() ?: 60102
        while (running && !sock.isClosed) {
            try { sock.receive(pkt) } catch (_: Exception) {
                if (!running || sock.isClosed) break
                continue
            }
            val n = pkt.length
            val from = InetSocketAddress(pkt.address, pkt.port)
            val fromIsV6 = pkt.address is Inet6Address
            if (StunClient.isStunResponse(buf, n)) {
                val mapped = StunClient.parseResponse(buf, n)
                if (mapped != null) {
                    if (isIPv6 || mapped.address is Inet6Address) {
                        lastStunV6 = mapped
                    } else if (pkt.port == altPort) {
                        lastStunV4Alt = mapped
                    } else {
                        lastStunV4 = mapped
                    }
                }
                continue
            }
            if (n < WireProto.HEADER_LEN + WireProto.AEAD_TAG_LEN) continue
            val senderId = PeerCipher.bytesToHex(buf, 1, 16)
            val peer = peersById[senderId] ?: continue
            val opened = peer.cipher.open(buf, n) ?: continue
            peer.onUdpPacket(opened.first, opened.second, from, fromIsV6)
        }
    }

    fun hasUdp6(): Boolean = udp6 != null && !udp6!!.isClosed

    fun sendUdp4(data: ByteArray, addr: InetSocketAddress): Boolean {
        val s = udp4 ?: return false
        return try { s.send(DatagramPacket(data, data.size, addr)); true } catch (_: Exception) { false }
    }

    fun sendUdp6(data: ByteArray, addr: InetSocketAddress): Boolean {
        val s = udp6 ?: return false
        return try { s.send(DatagramPacket(data, data.size, addr)); true } catch (_: Exception) { false }
    }

    fun currentEndpoints(): Endpoints = localEndpoints

    private suspend fun discoverEndpointsOnce() {
        var pub4 = ""
        var local4 = emptyList<String>()
        var natType = "unknown"
        var natDelta = 0
        var upnpEp = ""

        udp4?.let { s4 ->
            local4 = StunClient.collectLocalIPv4(this, s4.localPort)
            StunClient.parseEndpoint(stunV4)?.let { stunAddr1 ->
                lastStunV4 = null
                sendUdp4(StunClient.buildRequest(), stunAddr1)
                var waited = 0
                while (lastStunV4 == null && waited < 2000 && running) { delay(100); waited += 100 }
                val m1 = lastStunV4
                if (m1 != null) {
                    pub4 = StunClient.formatEndpoint(m1)
                    StunClient.parseEndpoint(stunV4Alt)?.let { stunAddr2 ->
                        lastStunV4Alt = null
                        sendUdp4(StunClient.buildRequest(), stunAddr2)
                        var w2 = 0
                        while (lastStunV4Alt == null && w2 < 1600 && running) { delay(100); w2 += 100 }
                        val m2 = lastStunV4Alt
                        if (m2 != null) {
                            if (m1.port == m2.port) {
                                natType = "cone"
                                natDelta = 0
                            } else {
                                natType = "symmetric"
                                natDelta = m2.port - m1.port
                            }
                        }
                    }
                }
            }

            UpnpClient.mapPort(s4.localPort) { protectSocket(it) }?.let { (ep, proto) ->
                upnpEp = ep
                upnpProto = proto
            }
        }

        val v6List = LinkedHashSet<String>()
        udp6?.let { s6 ->
            // 1. Collect immediately via Android ConnectivityManager + NetworkInterface (fast, 100% reliable on Wi-Fi & 5G!)
            v6List.addAll(StunClient.collectLocalGlobalIPv6(this, s6.localPort))
            // 2. Also query IPv6 STUN reflector in case device has NAT66 or extra global address
            if (stunV6.isNotEmpty()) {
                StunClient.parseEndpoint(stunV6)?.let { stunAddr6 ->
                    lastStunV6 = null
                    sendUdp6(StunClient.buildRequest(), stunAddr6)
                    var waited = 0
                    while (lastStunV6 == null && waited < 1500 && running) { delay(100); waited += 100 }
                    lastStunV6?.let {
                        if (StunClient.isGlobalUnicastIPv6(it.address)) {
                            v6List.add(StunClient.formatEndpoint(it))
                        }
                    }
                }
            }
        }

        var tcpPub = ""
        var tcpLoc = emptyList<String>()
        if (tcpLocalPort > 0) {
            tcpLoc = StunClient.collectLocalIPv4(this, tcpLocalPort)
            tcpPub = TcpP2P.discoverPublicTcp(tcpLocalPort, tcpReflector) { protectTcp(it) }
        }

        val ep = Endpoints(
            ipv6Endpoints = v6List.toList(),
            upnpEndpoint = upnpEp,
            ipv4Public = pub4,
            ipv4Local = local4,
            natType = natType,
            natPortDelta = natDelta,
            tcpPublic = tcpPub,
            tcpLocal = tcpLoc
        )
        val changed = ep != localEndpoints
        localEndpoints = ep
        if (changed) {
            addLog("INFO", "端点探测: NAT=$natType(Δ$natDelta) | IPv4=$pub4 | IPv6=${ep.ipv6Endpoints.size}个 ${ep.ipv6Endpoints.firstOrNull() ?: "无"}")
            sendEndpoints()
            publishState()
        }
    }

    private fun sendEndpoints() {
        val ep = localEndpoints
        sendSignal(JSONObject().apply {
            put("type", "update_endpoints")
            put("ipv6_endpoints", JSONArray(ep.ipv6Endpoints))
            put("upnp_endpoint", ep.upnpEndpoint)
            put("ipv4_public", ep.ipv4Public)
            put("ipv4_local", JSONArray(ep.ipv4Local))
            put("nat_type", ep.natType)
            put("nat_port_delta", ep.natPortDelta)
            put("tcp_public", ep.tcpPublic)
            put("tcp_local", JSONArray(ep.tcpLocal))
        })
    }

    private suspend fun endpointDiscoveryLoop() {
        discoverEndpointsOnce()
        while (running) {
            delay(25000L)
            if (running) discoverEndpointsOnce()
        }
    }

    private suspend fun wsLoop() {
        while (running) {
            val wsUrl = serverUrl
                .replaceFirst("https://", "wss://")
                .replaceFirst("http://", "ws://") + "/ws?token=$token&device_id=$deviceId"
            val done = kotlinx.coroutines.CompletableDeferred<Unit>()
            val req = Request.Builder().url(wsUrl).build()
            ws = httpClient.newWebSocket(req, object : WebSocketListener() {
                override fun onOpen(webSocket: WebSocket, response: Response) {
                    wsConnected = true
                    addLog("INFO", "已连接内置信令控制服务（STUN 地址已隐藏，零中继）")
                    sendEndpoints()
                    publishState()
                }
                override fun onMessage(webSocket: WebSocket, text: String) {
                    scope.launch(Dispatchers.IO) { handleWsMessage(text) }
                }
                override fun onFailure(webSocket: WebSocket, t: Throwable, response: Response?) {
                    wsConnected = false
                    addLog("WARN", "信令服务连接中断，3秒后自动重连...")
                    publishState()
                    done.complete(Unit)
                }
                override fun onClosed(webSocket: WebSocket, code: Int, reason: String) {
                    wsConnected = false
                    publishState()
                    done.complete(Unit)
                }
            })
            done.await()
            if (running) delay(3000L)
        }
    }

    fun sendSignal(obj: JSONObject) {
        try { ws?.send(obj.toString()) } catch (_: Exception) {}
    }

    private fun handleWsMessage(text: String) {
        val obj = try { JSONObject(text) } catch (_: Exception) { return }
        when (obj.optString("type")) {
            "welcome" -> {
                obj.optString("stun_server").takeIf { it.isNotEmpty() }?.let { stunV4 = it }
                obj.optString("stun_server2").takeIf { it.isNotEmpty() }?.let { stunV4Alt = it }
                obj.optString("stun_ipv6").takeIf { it.isNotEmpty() }?.let { stunV6 = it }
                obj.optString("tcp_reflector").takeIf { it.isNotEmpty() }?.let { tcpReflector = it }
                scope.launch(Dispatchers.IO) { discoverEndpointsOnce() }
                syncPeers(obj.optJSONArray("peers"))
            }
            "peer_update" -> syncPeers(obj.optJSONArray("peers"))
            "punch_sync" -> {
                val fromId = obj.optString("from_device_id")
                peersById[fromId]?.onPunchSync(parseEndpoints(obj.optJSONObject("peer_endpoints")))
            }
            "sym_punch_sync" -> {
                val fromId = obj.optString("from_device_id")
                peersById[fromId]?.onSymPunchSync(parseEndpoints(obj.optJSONObject("peer_endpoints")))
            }
            "tcp_punch_sync" -> {
                val fromId = obj.optString("from_device_id")
                peersById[fromId]?.onTcpPunchSync(parseEndpoints(obj.optJSONObject("peer_endpoints")), obj.optInt("delay_ms", 120))
            }
            "webrtc_signal" -> {
                val fromId = obj.optString("from_device_id")
                peersById[fromId]?.handleWebRTCSignal(obj.optString("signal_type"), obj.optString("sdp", ""), obj.optJSONObject("candidate"))
            }
        }
    }

    private fun parseEndpoints(obj: JSONObject?): Endpoints {
        if (obj == null) return Endpoints()
        fun strList(arr: JSONArray?): List<String> {
            if (arr == null) return emptyList()
            return (0 until arr.length()).mapNotNull { arr.optString(it).takeIf { s -> s.isNotEmpty() } }
        }
        return Endpoints(
            ipv6Endpoints = strList(obj.optJSONArray("ipv6_endpoints")),
            upnpEndpoint = obj.optString("upnp_endpoint", ""),
            ipv4Public = obj.optString("ipv4_public", ""),
            ipv4Local = strList(obj.optJSONArray("ipv4_local")),
            natType = obj.optString("nat_type", "unknown"),
            natPortDelta = obj.optInt("nat_port_delta", 0),
            tcpPublic = obj.optString("tcp_public", ""),
            tcpLocal = strList(obj.optJSONArray("tcp_local"))
        )
    }

    private fun syncPeers(arr: JSONArray?) {
        val seen = HashSet<String>()
        val toRace = mutableListOf<PeerSession>()
        if (arr != null) {
            for (i in 0 until arr.length()) {
                val o = arr.optJSONObject(i) ?: continue
                val info = PeerInfo(
                    deviceId = o.getString("device_id"),
                    deviceName = o.optString("device_name", "Node"),
                    platform = o.optString("platform", "unknown"),
                    publicKey = o.optString("public_key", ""),
                    virtualIp = o.optString("virtual_ip", ""),
                    online = o.optBoolean("online", false),
                    endpoints = parseEndpoints(o.optJSONObject("endpoints"))
                )
                seen.add(info.deviceId)
                val existing = peersById[info.deviceId]
                if (existing == null) {
                    try {
                        val ps = PeerSession(this, scope, info)
                        peersById[info.deviceId] = ps
                        peersByIp[info.virtualIp] = ps
                        if (info.online) toRace.add(ps)
                    } catch (_: Exception) {}
                } else {
                    peersByIp[info.virtualIp] = existing
                    if (existing.updateInfo(info)) toRace.add(existing)
                }
            }
        }
        for ((id, ps) in peersById.entries.toList()) {
            if (!seen.contains(id)) {
                ps.close()
                peersById.remove(id)
                peersByIp.remove(ps.virtualIp)
            }
        }
        publishState()
        toRace.forEach { it.startDirectRace("对端上线/端点更新") }
    }

    private suspend fun keepaliveLoop() {
        while (running) {
            delay(5000L)
            peersById.values.forEach { it.sendKeepaliveIfConnected() }
        }
    }

    fun addLog(level: String, msg: String) {
        val ts = SimpleDateFormat("HH:mm:ss", Locale.getDefault()).format(Date())
        val line = "[$ts] [$level] $msg"
        synchronized(logsLock) {
            if (logs.size >= 80) logs.removeFirst()
            logs.addLast(line)
        }
        publishState()
    }

    // Throttled state publisher (max ~3 updates/sec to prevent UI & NotificationManager ANR!)
    fun publishState() {
        if (publishPending.compareAndSet(false, true)) {
            scope.launch(Dispatchers.Default) {
                delay(350L)
                publishPending.set(false)
                publishStateNow()
            }
        }
    }

    private fun publishStateNow() {
        val peerList = peersById.values.map { it.snapshot() }.sortedBy { it.virtualIp }
        val logList = synchronized(logsLock) { logs.toList() }
        val connectedCount = peerList.count { it.state == "connected" }

        if (running) {
            val text = "已分配 $virtualIp · 已直连 $connectedCount 个节点"
            val now = System.currentTimeMillis()
            if (text != lastNotifText && now - lastNotifMs > 1500L) {
                lastNotifText = text
                lastNotifMs = now
                try {
                    val nm = getSystemService(NotificationManager::class.java)
                    nm?.notify(NOTIF_ID, buildNotification(text))
                } catch (_: Throwable) {}
            }
        }

        _uiState.value = MeshUiState(
            loggedIn = token.isNotEmpty() || !getSharedPreferences("directmesh_prefs", MODE_PRIVATE).getString("token", "").isNullOrEmpty(),
            vpnRunning = running,
            wsConnected = wsConnected,
            serverUrl = "内置官方节点",
            username = username,
            deviceName = deviceName,
            virtualIp = virtualIp,
            upnpProto = upnpProto,
            endpoints = localEndpoints,
            peers = peerList,
            logs = logList
        )
    }

    private fun ensureNotificationChannel() {
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.O) {
            val ch = NotificationChannel(CHANNEL_ID, "DirectMesh VPN", NotificationManager.IMPORTANCE_LOW)
            getSystemService(NotificationManager::class.java)?.createNotificationChannel(ch)
        }
    }

    private fun buildNotification(text: String): Notification {
        val pi = PendingIntent.getActivity(
            this, 0, Intent(this, MainActivity::class.java),
            PendingIntent.FLAG_IMMUTABLE or PendingIntent.FLAG_UPDATE_CURRENT
        )
        return NotificationCompat.Builder(this, CHANNEL_ID)
            .setSmallIcon(R.drawable.ic_vpn_notif)
            .setContentTitle("DirectMesh 6路纯直连组网")
            .setContentText(text)
            .setOngoing(true)
            .setContentIntent(pi)
            .build()
    }
}
