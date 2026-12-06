package com.directmesh.app

import android.content.Intent
import android.graphics.Color
import android.net.VpnService
import android.os.Build
import android.os.Bundle
import android.view.LayoutInflater
import android.view.View
import android.view.ViewGroup
import android.widget.Button
import android.widget.EditText
import android.widget.LinearLayout
import android.widget.TextView
import android.widget.Toast
import androidx.activity.result.contract.ActivityResultContracts
import androidx.appcompat.app.AppCompatActivity
import androidx.lifecycle.lifecycleScope
import androidx.recyclerview.widget.LinearLayoutManager
import androidx.recyclerview.widget.RecyclerView
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.flow.collectLatest
import kotlinx.coroutines.launch
import kotlinx.coroutines.withContext

class MainActivity : AppCompatActivity() {

    private lateinit var authPanel: LinearLayout
    private lateinit var mainPanel: LinearLayout
    private lateinit var etServer: EditText
    private lateinit var etDeviceName: EditText
    private lateinit var etUsername: EditText
    private lateinit var etPassword: EditText
    private lateinit var tvAuthErr: TextView

    private lateinit var tvVip: TextView
    private lateinit var tvAccount: TextView
    private lateinit var tvStatus: TextView
    private lateinit var tvEndpoints: TextView
    private lateinit var btnToggleVpn: Button
    private lateinit var btnLogout: Button
    private lateinit var rvPeers: RecyclerView
    private lateinit var tvEmptyPeers: TextView
    private lateinit var tvLogs: TextView

    private val peerAdapter = PeerAdapter { peerId ->
        val i = Intent(this, DirectMeshVpnService::class.java).apply {
            action = DirectMeshVpnService.ACTION_RETRY_PEER
            putExtra(DirectMeshVpnService.EXTRA_PEER_ID, peerId)
        }
        startService(i)
    }

    private val vpnPermLauncher = registerForActivityResult(
        ActivityResultContracts.StartActivityForResult()
    ) { res ->
        if (res.resultCode == RESULT_OK) {
            launchVpnService()
        } else {
            Toast.makeText(this, "需要授予 VPN 权限才能创建 10.1.16.x 虚拟网卡", Toast.LENGTH_LONG).show()
        }
    }

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        setContentView(R.layout.activity_main)

        DirectMeshVpnService.loadPrefsState(this)

        authPanel = findViewById(R.id.authPanel)
        mainPanel = findViewById(R.id.mainPanel)
        etServer = findViewById(R.id.etServer)
        etDeviceName = findViewById(R.id.etDeviceName)
        etUsername = findViewById(R.id.etUsername)
        etPassword = findViewById(R.id.etPassword)
        tvAuthErr = findViewById(R.id.tvAuthErr)

        tvVip = findViewById(R.id.tvVip)
        tvAccount = findViewById(R.id.tvAccount)
        tvStatus = findViewById(R.id.tvStatus)
        tvEndpoints = findViewById(R.id.tvEndpoints)
        btnToggleVpn = findViewById(R.id.btnToggleVpn)
        btnLogout = findViewById(R.id.btnLogout)
        rvPeers = findViewById(R.id.rvPeers)
        tvEmptyPeers = findViewById(R.id.tvEmptyPeers)
        tvLogs = findViewById(R.id.tvLogs)

        rvPeers.layoutManager = LinearLayoutManager(this)
        rvPeers.adapter = peerAdapter

        etDeviceName.setText(Build.MODEL ?: "Android")

        findViewById<Button>(R.id.btnLogin).setOnClickListener { doAuth("login") }
        findViewById<Button>(R.id.btnRegister).setOnClickListener { doAuth("register") }
        findViewById<Button>(R.id.btnAbout).setOnClickListener { showAboutDialog() }

        btnToggleVpn.setOnClickListener {
            if (DirectMeshVpnService.uiState.value.vpnRunning) {
                val stopIntent = Intent(this, DirectMeshVpnService::class.java).apply {
                    action = DirectMeshVpnService.ACTION_STOP
                }
                startService(stopIntent)
            } else {
                requestStartVpn()
            }
        }

        btnLogout.setOnClickListener {
            val stopIntent = Intent(this, DirectMeshVpnService::class.java).apply {
                action = DirectMeshVpnService.ACTION_STOP
            }
            startService(stopIntent)
            DirectMeshVpnService.logout(this)
        }

        lifecycleScope.launch {
            DirectMeshVpnService.uiState.collectLatest { render(it) }
        }
    }

    private fun doAuth(action: String) {
        tvAuthErr.text = ""
        val devName = etDeviceName.text.toString().trim()
        val user = etUsername.text.toString().trim()
        val pass = etPassword.text.toString()
        if (user.isEmpty() || pass.isEmpty()) {
            tvAuthErr.text = "请输入账号和密码"
            return
        }
        val bLogin = findViewById<Button>(R.id.btnLogin)
        val bReg = findViewById<Button>(R.id.btnRegister)
        bLogin.isEnabled = false
        bReg.isEnabled = false
        lifecycleScope.launch {
            try {
                val res = withContext(Dispatchers.IO) {
                    DirectMeshVpnService.authAndBind(this@MainActivity, action, "", user, pass, devName)
                }
                res.onSuccess { vip ->
                    Toast.makeText(this@MainActivity, "绑定成功，分配虚拟 IP: $vip", Toast.LENGTH_SHORT).show()
                    requestStartVpn()
                }.onFailure { err ->
                    tvAuthErr.text = err.message ?: "认证失败"
                }
            } finally {
                bLogin.isEnabled = true
                bReg.isEnabled = true
            }
        }
    }

    private fun showAboutDialog() {
        val msg = "★ 本软件完全免费 可以自由复制传播，版权归原作者所有\n\n" +
            "【一、软件简介】\n" +
            "DirectMesh 是一款跨平台（Windows / Linux / Android）点对点虚拟组网工具，自动为同账号设备分配 10.1.16.1–10.1.16.254 虚拟私网 IP，采用 X25519 + ChaCha20-Poly1305 端到端加密。\n" +
            "坚持纯直连、零中继原则，内置 6 路并发直连竞速：IPv6 > UPnP/NAT-PMP > UDP P2P > 对称 NAT 预测与生日攻击 > TCP P2P > WebRTC 直连（禁中继）。6 路全失败则明确宣告连接失败。\n\n" +
            "【二、使用说明】\n" +
            "1. 首次使用点击“注册账号”或使用已有账号登录绑定。\n" +
            "2. 同意系统 VPN 授权后，本机将自动分配 10.1.16.x 虚拟 IP。\n" +
            "3. 同账号的 Windows / Linux / Android 设备会自动竞速建立直连，连通后可直接通过 10.1.16.x 互访。\n\n" +
            "【三、联系邮箱】\n" +
            "wpsxy800@gmail.com"

        androidx.appcompat.app.AlertDialog.Builder(this)
            .setTitle("DirectMesh 简介与使用说明")
            .setMessage(msg)
            .setPositiveButton("我知道了", null)
            .show()
    }

    private fun requestStartVpn() {
        val prep = VpnService.prepare(this)
        if (prep != null) {
            vpnPermLauncher.launch(prep)
        } else {
            launchVpnService()
        }
    }

    private fun launchVpnService() {
        val i = Intent(this, DirectMeshVpnService::class.java).apply {
            action = DirectMeshVpnService.ACTION_START
        }
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.O) {
            startForegroundService(i)
        } else {
            startService(i)
        }
    }

    private fun render(s: MeshUiState) {
        if (!s.loggedIn) {
            authPanel.visibility = View.VISIBLE
            mainPanel.visibility = View.GONE
            if (etServer.text.isNullOrBlank()) etServer.setText(s.serverUrl)
        } else {
            authPanel.visibility = View.GONE
            mainPanel.visibility = View.VISIBLE
            tvVip.text = s.virtualIp.ifEmpty { "-" }
            tvAccount.text = "${s.username} / ${s.deviceName}"
            tvStatus.text = if (s.vpnRunning) {
                if (s.wsConnected) "VPN 运行中 · 信令在线" else "VPN 运行中 · 信令重连中"
            } else {
                "VPN 未启动"
            }
            tvStatus.setTextColor(if (s.vpnRunning && s.wsConnected) Color.parseColor("#4ADE80") else Color.parseColor("#FBBF24"))
            btnToggleVpn.text = if (s.vpnRunning) "断开组网" else "启动组网"
            btnToggleVpn.setBackgroundColor(Color.parseColor(if (s.vpnRunning) "#DC2626" else "#22C55E"))

            val pub4 = s.endpoints.ipv4Public.ifEmpty { "探测中..." }
            val natTag = when (s.endpoints.natType) {
                "cone" -> "锥形NAT"
                "symmetric" -> "对称NAT(Δ${s.endpoints.natPortDelta})"
                else -> "NAT探测中"
            }
            val upnp = if (s.endpoints.upnpEndpoint.isNotEmpty()) "${s.endpoints.upnpEndpoint} (${s.upnpProto.ifEmpty { "UPnP" }})" else "未映射"
            val tcp = s.endpoints.tcpPublic.ifEmpty { "探测中" }
            val pub6 = if (s.endpoints.ipv6Endpoints.isNotEmpty()) s.endpoints.ipv6Endpoints.joinToString(", ") else "无"
            tvEndpoints.text = "IPv4: $pub4 [$natTag]\nUPnP/NAT-PMP: $upnp · TCP: $tcp\n公网 IPv6: $pub6"

            peerAdapter.submit(s.peers)
            tvEmptyPeers.visibility = if (s.peers.isEmpty()) View.VISIBLE else View.GONE
        }
        tvLogs.text = s.logs.takeLast(25).joinToString("\n")
    }
}

class PeerAdapter(private val onRetry: (String) -> Unit) : RecyclerView.Adapter<PeerAdapter.VH>() {
    private var items: List<PeerSnapshot> = emptyList()

    fun submit(list: List<PeerSnapshot>) {
        if (items == list) return
        items = list
        notifyDataSetChanged()
    }

    class VH(v: View) : RecyclerView.ViewHolder(v) {
        val tvTitle: TextView = v.findViewById(R.id.tvPeerTitle)
        val tvBadge: TextView = v.findViewById(R.id.tvPeerBadge)
        val tvDiag: TextView = v.findViewById(R.id.tvPeerDiag)
        val tvFail: TextView = v.findViewById(R.id.tvPeerFail)
        val btnRetry: Button = v.findViewById(R.id.btnRetry)
    }

    override fun onCreateViewHolder(parent: ViewGroup, viewType: Int): VH {
        val v = LayoutInflater.from(parent.context).inflate(R.layout.item_peer, parent, false)
        return VH(v)
    }

    override fun getItemCount(): Int = items.size

    override fun onBindViewHolder(h: VH, position: Int) {
        val p = items[position]
        h.tvTitle.text = "${p.deviceName} [${p.platform}] · ${p.virtualIp}"

        val (badgeText, badgeColor) = when {
            !p.online || p.state == "offline" -> "离线" to "#94A3B8"
            p.state == "connecting" -> "6路直连竞速中..." to "#FBBF24"
            p.state == "failed" -> "连接失败（6路直连均不可达）" to "#F87171"
            p.activeMode == "ipv6" -> "1. IPv6 直连 · ${p.rttMs}ms" to "#4ADE80"
            p.activeMode == "upnp" -> "2. UPnP/NAT-PMP 直连 · ${p.rttMs}ms" to "#34D399"
            p.activeMode == "udp_p2p" -> "3. UDP P2P 直连 · ${p.rttMs}ms" to "#38BDF8"
            p.activeMode == "sym_nat" -> "4. 对称NAT预测/生日 · ${p.rttMs}ms" to "#FB923C"
            p.activeMode == "tcp_p2p" -> "5. TCP P2P 直连 · ${p.rttMs}ms" to "#F472B6"
            p.activeMode == "webrtc" -> "6. WebRTC 直连 · ${p.rttMs}ms" to "#C4B5FD"
            else -> p.state to "#94A3B8"
        }
        h.tvBadge.text = badgeText
        h.tvBadge.setTextColor(Color.parseColor(badgeColor))

        if (p.online) {
            h.tvDiag.visibility = View.VISIBLE
            h.tvDiag.text = "1. IPv6 [${p.diagIPv6.status}]: ${p.diagIPv6.detail}\n" +
                "2. UPnP [${p.diagUPnP.status}]: ${p.diagUPnP.detail}\n" +
                "3. UDP P2P [${p.diagUDPP2P.status}]: ${p.diagUDPP2P.detail}\n" +
                "4. 对称NAT [${p.diagSymNAT.status}]: ${p.diagSymNAT.detail}\n" +
                "5. TCP P2P [${p.diagTCPP2P.status}]: ${p.diagTCPP2P.detail}\n" +
                "6. WebRTC [${p.diagWebRTC.status}]: ${p.diagWebRTC.detail}"
            h.btnRetry.visibility = View.VISIBLE
            h.btnRetry.setOnClickListener { onRetry(p.deviceId) }
        } else {
            h.tvDiag.visibility = View.GONE
            h.btnRetry.visibility = View.GONE
        }

        if (p.failReason.isNotEmpty()) {
            h.tvFail.visibility = View.VISIBLE
            h.tvFail.text = "✖ ${p.failReason}"
        } else {
            h.tvFail.visibility = View.GONE
        }
    }
}
