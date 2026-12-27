using System.Text.Json.Serialization;

namespace DirectMeshGui;

public class EndpointsDto
{
    [JsonPropertyName("ipv6_endpoints")] public List<string>? IPv6Endpoints { get; set; }
    [JsonPropertyName("upnp_endpoint")] public string UPnPEndpoint { get; set; } = "";
    [JsonPropertyName("ipv4_public")] public string IPv4Public { get; set; } = "";
    [JsonPropertyName("ipv4_local")] public List<string>? IPv4Local { get; set; }
    [JsonPropertyName("nat_type")] public string NATType { get; set; } = "unknown";
    [JsonPropertyName("nat_port_delta")] public int NATPortDelta { get; set; }
    [JsonPropertyName("tcp_public")] public string TCPPublic { get; set; } = "";
    [JsonPropertyName("tcp_local")] public List<string>? TCPLocal { get; set; }
}

public class MethodDiagDto
{
    [JsonPropertyName("status")] public string Status { get; set; } = "idle";
    [JsonPropertyName("detail")] public string Detail { get; set; } = "";
    [JsonPropertyName("rtt_ms")] public long RTTMs { get; set; }
}

public class PeerDiagDto
{
    [JsonPropertyName("ipv6")] public MethodDiagDto IPv6 { get; set; } = new();
    [JsonPropertyName("upnp")] public MethodDiagDto UPnP { get; set; } = new();
    [JsonPropertyName("udp_p2p")] public MethodDiagDto UDPP2P { get; set; } = new();
    [JsonPropertyName("sym_nat")] public MethodDiagDto SymNAT { get; set; } = new();
    [JsonPropertyName("tcp_p2p")] public MethodDiagDto TCPP2P { get; set; } = new();
    [JsonPropertyName("webrtc")] public MethodDiagDto WebRTC { get; set; } = new();
}

public class PeerDto
{
    [JsonPropertyName("device_id")] public string DeviceID { get; set; } = "";
    [JsonPropertyName("device_name")] public string DeviceName { get; set; } = "";
    [JsonPropertyName("platform")] public string Platform { get; set; } = "";
    [JsonPropertyName("virtual_ip")] public string VirtualIP { get; set; } = "";
    [JsonPropertyName("online")] public bool Online { get; set; }
    [JsonPropertyName("state")] public string State { get; set; } = "offline";
    [JsonPropertyName("active_mode")] public string ActiveMode { get; set; } = "";
    [JsonPropertyName("active_endpoint")] public string ActiveEndpoint { get; set; } = "";
    [JsonPropertyName("rtt_ms")] public long RTTMs { get; set; }
    [JsonPropertyName("fail_reason")] public string FailReason { get; set; } = "";
    [JsonPropertyName("tx_bytes")] public ulong TxBytes { get; set; }
    [JsonPropertyName("rx_bytes")] public ulong RxBytes { get; set; }
    [JsonPropertyName("diag")] public PeerDiagDto Diag { get; set; } = new();
}

public class LogEntryDto
{
    [JsonPropertyName("time")] public string Time { get; set; } = "";
    [JsonPropertyName("level")] public string Level { get; set; } = "";
    [JsonPropertyName("msg")] public string Msg { get; set; } = "";
}

public class SplitAppRuleDto
{
    [JsonPropertyName("name")] public string Name { get; set; } = "";
    [JsonPropertyName("path")] public string Path { get; set; } = "";
}

public class RunningAppsResponseDto
{
    [JsonPropertyName("apps")] public List<SplitAppRuleDto> Apps { get; set; } = new();
}

public class EngineStatusDto
{
    [JsonPropertyName("logged_in")] public bool LoggedIn { get; set; }
    [JsonPropertyName("connected")] public bool Connected { get; set; }
    [JsonPropertyName("service_mode")] public bool ServiceMode { get; set; }
    [JsonPropertyName("ws_connected")] public bool WSConnected { get; set; }
    [JsonPropertyName("tun_active")] public bool TunActive { get; set; }
    [JsonPropertyName("tun_error")] public string TunError { get; set; } = "";
    [JsonPropertyName("server_url")] public string ServerURL { get; set; } = "";
    [JsonPropertyName("username")] public string Username { get; set; } = "";
    [JsonPropertyName("device_id")] public string DeviceID { get; set; } = "";
    [JsonPropertyName("device_name")] public string DeviceName { get; set; } = "";
    [JsonPropertyName("virtual_ip")] public string VirtualIP { get; set; } = "";
    [JsonPropertyName("stun_server")] public string STUNServer { get; set; } = "";
    [JsonPropertyName("upnp_proto")] public string UPnPProto { get; set; } = "";
    [JsonPropertyName("split_mode")] public string SplitMode { get; set; } = "all";
    [JsonPropertyName("split_apps")] public List<SplitAppRuleDto> SplitApps { get; set; } = new();
    [JsonPropertyName("endpoints")] public EndpointsDto Endpoints { get; set; } = new();
    [JsonPropertyName("peers")] public List<PeerDto> Peers { get; set; } = new();
    [JsonPropertyName("logs")] public List<LogEntryDto> Logs { get; set; } = new();
}

public class ErrorDto
{
    [JsonPropertyName("error")] public string? Error { get; set; }
}

public class PingResultDto
{
    [JsonPropertyName("ok")] public bool Ok { get; set; }
    [JsonPropertyName("output")] public string Output { get; set; } = "";
}
