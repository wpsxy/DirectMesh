package com.directmesh.app

import android.content.Intent
import android.content.pm.ApplicationInfo
import android.graphics.Color
import android.net.VpnService
import android.os.Build
import android.os.Bundle
import android.text.Editable
import android.text.TextWatcher
import android.view.LayoutInflater
import android.view.View
import android.view.ViewGroup
import android.widget.Button
import android.widget.CheckBox
import android.widget.EditText
import android.widget.LinearLayout
import android.widget.RadioButton
import android.widget.RadioGroup
import android.widget.ScrollView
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
    private lateinit var btnSplitApps: Button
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
        btnSplitApps = findViewById(R.id.btnSplitApps)
        rvPeers = findViewById(R.id.rvPeers)
        tvEmptyPeers = findViewById(R.id.tvEmptyPeers)
        tvLogs = findViewById(R.id.tvLogs)

        rvPeers.layoutManager = LinearLayoutManager(this)
        rvPeers.adapter = peerAdapter

        etDeviceName.setText(Build.MODEL ?: "Android")

        findViewById<Button>(R.id.btnLogin).setOnClickListener { doAuth("login") }
        findViewById<Button>(R.id.btnRegister).setOnClickListener { doAuth("register") }
        findViewById<Button>(R.id.btnAbout).setOnClickListener { showAboutDialog() }
        btnSplitApps.setOnClickListener { showSplitAppsDialog() }
        refreshSplitButtonText()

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

    private fun refreshSplitButtonText() {
        val (mode, apps) = DirectMeshVpnService.getSplitConfig(this)
        btnSplitApps.text = when (mode) {
            "whitelist" -> "分流(白·${apps.size})"
            "blacklist" -> "分流(排·${apps.size})"
            else -> "应用分流"
        }
    }

    private data class InstalledAppEntry(
        val label: String,
        val pkg: String,
        val isSystem: Boolean
    )

    private fun showSplitAppsDialog() {
        val (curMode, curApps) = DirectMeshVpnService.getSplitConfig(this)
        val selected = curApps.toMutableSet()

        val dp = resources.displayMetrics.density
        val pad = (14 * dp).toInt()

        val container = LinearLayout(this).apply {
            orientation = LinearLayout.VERTICAL
            setPadding(pad, pad, pad, pad)
        }

        val rg = RadioGroup(this)
        val rbAll = RadioButton(this).apply {
            id = View.generateViewId()
            text = "智能默认（仅 10.1.16.x 走 DM，其他直连）"
            isChecked = curMode == "all"
        }
        val rbWhite = RadioButton(this).apply {
            id = View.generateViewId()
            text = "白名单（仅勾选的应用走 DM，其他全部直连）"
            isChecked = curMode == "whitelist"
        }
        val rbBlack = RadioButton(this).apply {
            id = View.generateViewId()
            text = "黑名单（勾选的应用强制直连绕过 DM）"
            isChecked = curMode == "blacklist"
        }
        rg.addView(rbAll)
        rg.addView(rbWhite)
        rg.addView(rbBlack)
        container.addView(rg)

        val etSearch = EditText(this).apply {
            hint = "搜索应用名称或包名..."
            setSingleLine(true)
        }
        container.addView(etSearch)

        val cbShowSystem = CheckBox(this).apply {
            text = "显示系统内置应用"
            isChecked = false
        }
        container.addView(cbShowSystem)

        val tvHint = TextView(this).apply {
            text = "正在加载已安装应用..."
            textSize = 12f
            setPadding(0, (4 * dp).toInt(), 0, (6 * dp).toInt())
        }
        container.addView(tvHint)

        val listBox = LinearLayout(this).apply {
            orientation = LinearLayout.VERTICAL
        }
        val scroll = ScrollView(this).apply {
            layoutParams = LinearLayout.LayoutParams(
                LinearLayout.LayoutParams.MATCH_PARENT,
                (300 * dp).toInt()
            )
            addView(listBox)
        }
        container.addView(scroll)

        var allApps: List<InstalledAppEntry> = emptyList()

        fun renderAppList() {
            val q = etSearch.text.toString().trim().lowercase()
            val showSys = cbShowSystem.isChecked
            val filtered = allApps.filter { app ->
                (showSys || !app.isSystem || selected.contains(app.pkg)) &&
                    (q.isEmpty() || app.label.lowercase().contains(q) || app.pkg.lowercase().contains(q))
            }.sortedWith(compareByDescending<InstalledAppEntry> { selected.contains(it.pkg) }.thenBy { it.label.lowercase() })

            tvHint.text = "已勾选 ${selected.size} 个应用（当前显示 ${filtered.size} 个）"
            listBox.removeAllViews()
            for (app in filtered) {
                val cb = CheckBox(this).apply {
                    text = "${app.label}\n${app.pkg}"
                    textSize = 13f
                    isChecked = selected.contains(app.pkg)
                    setOnCheckedChangeListener { _, checked ->
                        if (checked) selected.add(app.pkg) else selected.remove(app.pkg)
                        tvHint.text = "已勾选 ${selected.size} 个应用（当前显示 ${filtered.size} 个）"
                    }
                }
                listBox.addView(cb)
            }
        }

        etSearch.addTextChangedListener(object : TextWatcher {
            override fun beforeTextChanged(s: CharSequence?, start: Int, count: Int, after: Int) {}
            override fun onTextChanged(s: CharSequence?, start: Int, before: Int, count: Int) { renderAppList() }
            override fun afterTextChanged(s: Editable?) {}
        })
        cbShowSystem.setOnCheckedChangeListener { _, _ -> renderAppList() }

        val dlg = androidx.appcompat.app.AlertDialog.Builder(this)
            .setTitle("应用分流控制")
            .setView(container)
            .setNegativeButton("取消", null)
            .setNeutralButton("清空勾选", null)
            .setPositiveButton("保存并立即生效") { _, _ ->
                val newMode = when {
                    rbWhite.isChecked -> "whitelist"
                    rbBlack.isChecked -> "blacklist"
                    else -> "all"
                }
                DirectMeshVpnService.saveSplitConfig(this, newMode, selected)
                refreshSplitButtonText()
                if (DirectMeshVpnService.uiState.value.vpnRunning) {
                    val reload = Intent(this, DirectMeshVpnService::class.java).apply {
                        action = DirectMeshVpnService.ACTION_RELOAD_SPLIT
                    }
                    startService(reload)
                    Toast.makeText(this, "应用分流规则已保存并重新生效", Toast.LENGTH_SHORT).show()
                } else {
                    Toast.makeText(this, "应用分流规则已保存，启动组网后生效", Toast.LENGTH_SHORT).show()
                }
            }
            .create()

        dlg.setOnShowListener {
            dlg.getButton(androidx.appcompat.app.AlertDialog.BUTTON_NEUTRAL)?.setOnClickListener {
                selected.clear()
                renderAppList()
            }
        }
        dlg.show()

        lifecycleScope.launch(Dispatchers.IO) {
            val pm = packageManager
            val loaded = pm.getInstalledApplications(0)
                .filter { it.packageName != packageName }
                .map { info ->
                    val isSys = (info.flags and ApplicationInfo.FLAG_SYSTEM) != 0 &&
                        (info.flags and ApplicationInfo.FLAG_UPDATED_SYSTEM_APP) == 0
                    val label = try { pm.getApplicationLabel(info).toString() } catch (_: Exception) { info.packageName }
                    InstalledAppEntry(label, info.packageName, isSys)
                }
            withContext(Dispatchers.Main) {
                allApps = loaded
                renderAppList()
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
            "3. 同账号的 Windows / Linux / Android 设备会自动竞速建立直连，连通后可直接通过 10.1.16.x 互访。\n" +
            "4. 点击顶部“应用分流”可自由选择白名单（仅指定应用走 DM，其他全直连）或黑名单（指定应用强制直连）。\n\n" +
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
