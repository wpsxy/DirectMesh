package com.directmesh.app

data class Endpoints(
    val ipv6Endpoints: List<String> = emptyList(),
    val upnpEndpoint: String = "",
    val ipv4Public: String = "",
    val ipv4Local: List<String> = emptyList(),
    val natType: String = "unknown",
    val natPortDelta: Int = 0,
    val tcpPublic: String = "",
    val tcpLocal: List<String> = emptyList()
)

data class PeerInfo(
    val deviceId: String,
    val deviceName: String,
    val platform: String,
    val publicKey: String,
    val virtualIp: String,
    val online: Boolean,
    val endpoints: Endpoints
)

data class MethodDiag(
    val status: String = "idle", // idle, probing, ok, failed, skipped
    val detail: String = "",
    val rttMs: Long = 0
)

data class PeerSnapshot(
    val deviceId: String,
    val deviceName: String,
    val platform: String,
    val virtualIp: String,
    val online: Boolean,
    val state: String,       // offline, connecting, connected, failed
    val activeMode: String,  // "", ipv6, upnp, udp_p2p, sym_nat, tcp_p2p, webrtc
    val activeEndpoint: String,
    val rttMs: Long,
    val failReason: String,
    val txBytes: Long,
    val rxBytes: Long,
    val diagIPv6: MethodDiag,
    val diagUPnP: MethodDiag,
    val diagUDPP2P: MethodDiag,
    val diagSymNAT: MethodDiag,
    val diagTCPP2P: MethodDiag,
    val diagWebRTC: MethodDiag
)

data class MeshUiState(
    val loggedIn: Boolean = false,
    val vpnRunning: Boolean = false,
    val wsConnected: Boolean = false,
    val serverUrl: String = "",
    val username: String = "",
    val deviceName: String = "",
    val virtualIp: String = "",
    val upnpProto: String = "",
    val endpoints: Endpoints = Endpoints(),
    val peers: List<PeerSnapshot> = emptyList(),
    val logs: List<String> = emptyList()
)
