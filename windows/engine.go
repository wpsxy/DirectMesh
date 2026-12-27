package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

type Config struct {
	ServerURL  string         `json:"server_url"`
	DeviceID   string         `json:"device_id"`
	DeviceName string         `json:"device_name"`
	PrivateKey string         `json:"private_key"`
	PublicKey  string         `json:"public_key"`
	Username   string         `json:"username"`
	Token      string         `json:"token"`
	VirtualIP  string         `json:"virtual_ip"`
	SplitMode  string         `json:"split_mode,omitempty"` // "all" | "whitelist" | "blacklist"
	SplitApps  []SplitAppRule `json:"split_apps,omitempty"`
}

type Endpoints struct {
	IPv6Endpoints []string `json:"ipv6_endpoints"`
	UPnPEndpoint  string   `json:"upnp_endpoint"`
	IPv4Public    string   `json:"ipv4_public"`
	IPv4Local     []string `json:"ipv4_local"`
	NATType       string   `json:"nat_type"`
	NATPortDelta  int      `json:"nat_port_delta"`
	TCPPublic     string   `json:"tcp_public"`
	TCPLocal      []string `json:"tcp_local"`
}

type PeerInfo struct {
	DeviceID   string    `json:"device_id"`
	DeviceName string    `json:"device_name"`
	Platform   string    `json:"platform"`
	PublicKey  string    `json:"public_key"`
	VirtualIP  string    `json:"virtual_ip"`
	Online     bool      `json:"online"`
	Endpoints  Endpoints `json:"endpoints"`
}

type LogEntry struct {
	Time  string `json:"time"`
	Level string `json:"level"`
	Msg   string `json:"msg"`
}

type EngineStatus struct {
	LoggedIn    bool           `json:"logged_in"`
	Connected   bool           `json:"connected"`
	ServiceMode bool           `json:"service_mode"`
	WSConnected bool           `json:"ws_connected"`
	TunActive   bool           `json:"tun_active"`
	TunError    string         `json:"tun_error"`
	ServerURL   string         `json:"server_url"`
	Username    string         `json:"username"`
	DeviceID    string         `json:"device_id"`
	DeviceName  string         `json:"device_name"`
	VirtualIP   string         `json:"virtual_ip"`
	STUNServer  string         `json:"stun_server"`
	UPnPProto   string         `json:"upnp_proto"`
	SplitMode   string         `json:"split_mode"`
	SplitApps   []SplitAppRule `json:"split_apps"`
	Endpoints   Endpoints      `json:"endpoints"`
	Peers       []PeerSnapshot `json:"peers"`
	Logs        []LogEntry     `json:"logs"`
}

type Engine struct {
	cfgPath string
	cfg     Config
	keyPair *KeyPair

	mu           sync.RWMutex
	running      bool
	serviceMode  bool
	wsConnected  bool
	tunActive    bool
	tunError     string
	stunV4       string
	stunV4Alt    string
	stunV6       string
	tcpReflector string
	upnpProto    string
	endpoints    Endpoints

	runCancel context.CancelFunc
	wsConn    *websocket.Conn
	wsWriteMu sync.Mutex

	tun         *WinTunDevice
	udp4        *net.UDPConn
	udp6        *net.UDPConn
	tcpListener net.Listener
	tcpPort     int

	stunV4Ch    chan *net.UDPAddr
	stunV4AltCh chan *net.UDPAddr
	stunV6Ch    chan *net.UDPAddr

	peersByID map[string]*PeerSession
	peersByIP map[string]*PeerSession
	splitCtrl *SplitTunnelController

	logsMu sync.Mutex
	logs   []LogEntry
}

func NewEngine(cfgPath string) (*Engine, error) {
	e := &Engine{
		cfgPath:      cfgPath,
		stunV4:       DefaultStunV4,
		stunV4Alt:    DefaultStunV4Alt,
		stunV6:       DefaultStunV6,
		tcpReflector: DefaultTCPReflector,
		stunV4Ch:     make(chan *net.UDPAddr, 8),
		stunV4AltCh:  make(chan *net.UDPAddr, 8),
		stunV6Ch:     make(chan *net.UDPAddr, 8),
		peersByID:    make(map[string]*PeerSession),
		peersByIP:    make(map[string]*PeerSession),
		splitCtrl:    NewSplitTunnelController(),
	}
	if err := e.loadOrInitConfig(); err != nil {
		return nil, err
	}
	e.splitCtrl.Configure(e.cfg.SplitMode, e.cfg.SplitApps, e.cfg.VirtualIP)
	e.AddLog("INFO", fmt.Sprintf("DirectMesh (%s) 客户端已初始化 (设备ID: %s...)", runtime.GOOS, e.cfg.DeviceID[:10]))
	return e, nil
}

// 以下默认地址支持在编译期通过 -ldflags 注入，或在运行期通过环境变量 DIRECTMESH_SERVER_URL 覆盖；
// 登录绑定设备后，客户端会自动从控制服务器下发中获取 STUN 与 TCP 反射节点地址。
var (
	DefaultControlServerURL = "http://your-directmesh-server:60100"
	DefaultStunV4           = ""
	DefaultStunV4Alt        = ""
	DefaultStunV6           = ""
	DefaultTCPReflector     = ""
)

func effectiveControlServerURL() string {
	if v := strings.TrimSpace(os.Getenv("DIRECTMESH_SERVER_URL")); v != "" {
		return strings.TrimRight(v, "/")
	}
	return strings.TrimRight(DefaultControlServerURL, "/")
}

func (e *Engine) loadOrInitConfig() error {
	_ = os.MkdirAll(filepath.Dir(e.cfgPath), 0750)
	if raw, err := os.ReadFile(e.cfgPath); err == nil && len(raw) > 0 {
		_ = json.Unmarshal(raw, &e.cfg)
	}
	if e.cfg.ServerURL == "" {
		e.cfg.ServerURL = effectiveControlServerURL()
	}
	e.cfg.SplitMode = NormalizeSplitMode(e.cfg.SplitMode)
	if len(e.cfg.DeviceID) != 32 {
		b := make([]byte, 16)
		_, _ = rand.Read(b)
		e.cfg.DeviceID = hex.EncodeToString(b)
	}
	if e.cfg.DeviceName == "" {
		host, err := os.Hostname()
		if err != nil || host == "" {
			if runtime.GOOS == "linux" {
				host = "Linux-Host"
			} else {
				host = "Windows-PC"
			}
		}
		e.cfg.DeviceName = host
	}
	if e.cfg.PrivateKey != "" {
		if kp, err := LoadKeyPair(e.cfg.PrivateKey); err == nil {
			e.keyPair = kp
			e.cfg.PublicKey = kp.PubBase64()
		}
	}
	if e.keyPair == nil {
		kp, err := GenerateKeyPair()
		if err != nil {
			return err
		}
		e.keyPair = kp
		e.cfg.PrivateKey = kp.PrivBase64()
		e.cfg.PublicKey = kp.PubBase64()
	}
	return e.saveConfig()
}

func (e *Engine) saveConfig() error {
	raw, err := json.MarshalIndent(e.cfg, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(e.cfgPath, raw, 0600)
}

func (e *Engine) AddLog(level, msg string) {
	entry := LogEntry{
		Time:  time.Now().Format("15:04:05"),
		Level: level,
		Msg:   msg,
	}
	fmt.Printf("[%s] [%s] %s\n", entry.Time, entry.Level, entry.Msg)
	e.logsMu.Lock()
	e.logs = append(e.logs, entry)
	if len(e.logs) > 200 {
		e.logs = e.logs[len(e.logs)-200:]
	}
	e.logsMu.Unlock()
}

func (e *Engine) Auth(action, serverURL, username, password, deviceName string) error {
	serverURL = strings.TrimRight(strings.TrimSpace(serverURL), "/")
	if serverURL == "" || serverURL == "内置官方节点" {
		serverURL = effectiveControlServerURL()
	}
	if !strings.HasPrefix(serverURL, "http://") && !strings.HasPrefix(serverURL, "https://") {
		serverURL = "http://" + serverURL
	}
	endpoint := "/api/login"
	if action == "register" {
		endpoint = "/api/register"
	}

	body, _ := json.Marshal(map[string]string{
		"username": username,
		"password": password,
	})
	resp, err := http.Post(serverURL+endpoint, "application/json", bytes.NewReader(body))
	if err != nil {
		return errors.New("连接控制服务失败，请检查网络连接")
	}
	defer resp.Body.Close()
	respRaw, _ := io.ReadAll(resp.Body)
	var authRes struct {
		Token string `json:"token"`
		User  struct {
			Username string `json:"username"`
		} `json:"user"`
		Error string `json:"error"`
	}
	_ = json.Unmarshal(respRaw, &authRes)
	if resp.StatusCode >= 300 {
		if authRes.Error != "" {
			return errors.New(authRes.Error)
		}
		return fmt.Errorf("认证失败 HTTP %d", resp.StatusCode)
	}

	e.mu.Lock()
	accountChanged := e.cfg.Username != "" && !strings.EqualFold(e.cfg.Username, authRes.User.Username)
	if accountChanged {
		b := make([]byte, 16)
		_, _ = rand.Read(b)
		e.cfg.DeviceID = hex.EncodeToString(b)
		e.cfg.VirtualIP = ""
	}
	e.cfg.ServerURL = serverURL
	e.cfg.Username = authRes.User.Username
	e.cfg.Token = authRes.Token
	if strings.TrimSpace(deviceName) != "" {
		e.cfg.DeviceName = strings.TrimSpace(deviceName)
	}
	e.mu.Unlock()

	if err := e.bindDevice(); err != nil {
		if strings.Contains(err.Error(), "已绑定到其他账号") {
			e.mu.Lock()
			b := make([]byte, 16)
			_, _ = rand.Read(b)
			e.cfg.DeviceID = hex.EncodeToString(b)
			e.cfg.VirtualIP = ""
			e.mu.Unlock()
			if retryErr := e.bindDevice(); retryErr != nil {
				return retryErr
			}
		} else {
			return err
		}
	}
	_ = e.saveConfig()
	e.AddLog("INFO", fmt.Sprintf("账号 %s 登录并绑定设备成功，分配虚拟 IP: %s", e.cfg.Username, e.cfg.VirtualIP))
	return nil
}

func (e *Engine) bindDevice() error {
	payload, _ := json.Marshal(map[string]string{
		"device_id":   e.cfg.DeviceID,
		"device_name": e.cfg.DeviceName,
		"platform":    runtime.GOOS,
		"public_key":  e.cfg.PublicKey,
	})
	req, _ := http.NewRequest(http.MethodPost, e.cfg.ServerURL+"/api/device/bind", bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+e.cfg.Token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return errors.New("绑定设备请求失败，请检查网络连接")
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var bindRes struct {
		Device struct {
			VirtualIP string `json:"virtual_ip"`
		} `json:"device"`
		STUNServer   string `json:"stun_server"`
		STUNServer2  string `json:"stun_server2"`
		STUNIPv6     string `json:"stun_ipv6"`
		TCPReflector string `json:"tcp_reflector"`
		Error        string `json:"error"`
	}
	_ = json.Unmarshal(raw, &bindRes)
	if resp.StatusCode >= 300 {
		if bindRes.Error != "" {
			return errors.New(bindRes.Error)
		}
		return fmt.Errorf("绑定设备失败 HTTP %d", resp.StatusCode)
	}
	e.mu.Lock()
	e.cfg.VirtualIP = bindRes.Device.VirtualIP
	if bindRes.STUNServer != "" {
		e.stunV4 = bindRes.STUNServer
	}
	if bindRes.STUNServer2 != "" {
		e.stunV4Alt = bindRes.STUNServer2
	}
	if bindRes.STUNIPv6 != "" {
		e.stunV6 = bindRes.STUNIPv6
	}
	if bindRes.TCPReflector != "" {
		e.tcpReflector = bindRes.TCPReflector
	}
	e.mu.Unlock()
	return nil
}

func (e *Engine) Logout() {
	e.Disconnect()

	e.mu.Lock()
	oldServer := e.cfg.ServerURL
	oldToken := e.cfg.Token
	oldDevID := e.cfg.DeviceID

	e.cfg.Token = ""
	e.cfg.Username = ""
	e.cfg.VirtualIP = ""
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	e.cfg.DeviceID = hex.EncodeToString(b)
	e.mu.Unlock()
	_ = e.saveConfig()

	if oldServer != "" && oldToken != "" && oldDevID != "" {
		go func() {
			client := &http.Client{Timeout: 3 * time.Second}
			req, err := http.NewRequest(http.MethodDelete, oldServer+"/api/devices/"+oldDevID, nil)
			if err != nil {
				return
			}
			req.Header.Set("Authorization", "Bearer "+oldToken)
			if resp, err := client.Do(req); err == nil {
				_ = resp.Body.Close()
			}
		}()
	}

	e.AddLog("INFO", "已退出登录并解绑旧会话，可切换其他账号重新登录")
}

func (e *Engine) Connect() error {
	e.mu.Lock()
	if e.running {
		e.mu.Unlock()
		return nil
	}
	if e.cfg.Token == "" {
		e.mu.Unlock()
		return errors.New("请先登录账号")
	}
	e.mu.Unlock()

	if err := e.bindDevice(); err != nil {
		return err
	}
	_ = e.saveConfig()

	ctx, cancel := context.WithCancel(context.Background())

	udp4, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4zero, Port: 0})
	if err != nil {
		cancel()
		return fmt.Errorf("监听 IPv4 UDP 失败: %w", err)
	}
	udp6, err6 := net.ListenUDP("udp6", &net.UDPAddr{IP: net.IPv6zero, Port: 0})
	if err6 != nil {
		e.AddLog("WARN", fmt.Sprintf("本机未启用 IPv6 UDP 监听: %v", err6))
	}

	tcpLn, tcpPort, tcpErr := ListenReusableTCP(0)
	if tcpErr != nil {
		e.AddLog("WARN", fmt.Sprintf("TCP P2P 复用端口监听失败: %v", tcpErr))
	}

	tunDev, tunErr := OpenWinTun(e.cfg.VirtualIP)

	e.mu.Lock()
	e.running = true
	e.runCancel = cancel
	e.udp4 = udp4
	e.udp6 = udp6
	e.tcpListener = tcpLn
	e.tcpPort = tcpPort
	e.tun = tunDev
	if tunErr != nil {
		e.tunActive = false
		e.tunError = tunErr.Error()
		e.AddLog("WARN", "虚拟网卡启动失败（仍可测试 P2P 探测，但无法转发系统流量）："+tunErr.Error())
	} else {
		e.tunActive = true
		e.tunError = ""
		e.AddLog("INFO", fmt.Sprintf("虚拟网卡 [%s] 已启动，虚拟 IP: %s/24 (MTU %d)", TunAdapterName, e.cfg.VirtualIP, TunMTU))
	}
	e.mu.Unlock()

	go e.udpReadLoop(ctx, udp4, false)
	if udp6 != nil {
		go e.udpReadLoop(ctx, udp6, true)
	}
	if tcpLn != nil {
		go e.tcpAcceptLoop(ctx, tcpLn)
	}
	if tunDev != nil {
		go e.tunReadLoop(ctx, tunDev)
	}
	go e.endpointDiscoveryLoop(ctx)
	go e.wsLoop(ctx)
	go e.keepaliveLoop(ctx)

	e.mu.RLock()
	sm, sa, vip := e.cfg.SplitMode, e.cfg.SplitApps, e.cfg.VirtualIP
	e.mu.RUnlock()
	e.splitCtrl.Configure(sm, sa, vip)

	return nil
}

func (e *Engine) SetSplitTunnel(mode string, apps []SplitAppRule) error {
	mode = NormalizeSplitMode(mode)
	e.mu.Lock()
	e.cfg.SplitMode = mode
	e.cfg.SplitApps = append([]SplitAppRule(nil), apps...)
	vip := e.cfg.VirtualIP
	e.mu.Unlock()

	e.splitCtrl.Configure(mode, apps, vip)
	if err := e.saveConfig(); err != nil {
		return err
	}
	modeLabel := map[string]string{
		"all":       "智能默认（仅 10.1.16.x 走 DM，其他全部直连）",
		"whitelist": fmt.Sprintf("白名单模式（仅 %d 个选定应用走 DM，其余直连）", len(apps)),
		"blacklist": fmt.Sprintf("黑名单模式（%d 个选定应用强制直连，其余可走 DM）", len(apps)),
	}[mode]
	e.AddLog("INFO", "应用分流策略已更新并生效："+modeLabel)
	return nil
}

func (e *Engine) Disconnect() {
	e.mu.Lock()
	if !e.running {
		e.mu.Unlock()
		return
	}
	e.running = false
	if e.runCancel != nil {
		e.runCancel()
		e.runCancel = nil
	}
	if e.wsConn != nil {
		_ = e.wsConn.Close()
		e.wsConn = nil
	}
	e.wsConnected = false
	if e.udp4 != nil {
		_ = e.udp4.Close()
		e.udp4 = nil
	}
	if e.udp6 != nil {
		_ = e.udp6.Close()
		e.udp6 = nil
	}
	if e.tcpListener != nil {
		_ = e.tcpListener.Close()
		e.tcpListener = nil
	}
	e.tcpPort = 0
	if e.tun != nil {
		e.tun.Close()
		e.tun = nil
	}
	e.tunActive = false
	for _, p := range e.peersByID {
		p.Close()
	}
	e.peersByID = make(map[string]*PeerSession)
	e.peersByIP = make(map[string]*PeerSession)
	e.mu.Unlock()
	CleanupSplitFirewallRules()
	e.AddLog("INFO", "已断开 DirectMesh 虚拟组网")
}

func (e *Engine) tunReadLoop(ctx context.Context, tunDev *WinTunDevice) {
	for {
		select {
		case <-ctx.Done():
			return
		default:
		}
		pkt, err := tunDev.ReadPacket()
		if err != nil {
			select {
			case <-ctx.Done():
				return
			default:
				e.AddLog("WARN", fmt.Sprintf("TUN 读取异常，100ms 后重试: %v", err))
				time.Sleep(100 * time.Millisecond)
				continue
			}
		}
		if len(pkt) < 20 || (pkt[0]>>4) != 4 {
			continue
		}
		dstIP := net.IPv4(pkt[16], pkt[17], pkt[18], pkt[19]).String()
		if ok, app := e.splitCtrl.AllowOutboundPacket(pkt); !ok {
			if e.splitCtrl.ShouldLogDrop(app) {
				if app == "" {
					app = "未在白名单的应用"
				}
				e.AddLog("INFO", fmt.Sprintf("应用分流已拦截 [%s] 访问 %s（强制直连绕过 DM）", app, dstIP))
			}
			continue
		}
		e.mu.RLock()
		peer := e.peersByIP[dstIP]
		e.mu.RUnlock()
		if peer != nil {
			peer.SendIPPacket(pkt)
		}
	}
}

func (e *Engine) WriteToTUN(pkt []byte) {
	e.mu.RLock()
	tunDev := e.tun
	e.mu.RUnlock()
	if tunDev != nil {
		_ = tunDev.WritePacket(pkt)
	}
}

func (e *Engine) tcpAcceptLoop(ctx context.Context, ln net.Listener) {
	for {
		conn, err := ln.Accept()
		if err != nil {
			select {
			case <-ctx.Done():
				return
			default:
				continue
			}
		}
		go func(c net.Conn) {
			if tc, ok := c.(*net.TCPConn); ok {
				_ = tc.SetNoDelay(true)
			}
			_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
			raw, err := ReadFramedTCP(bufio.NewReaderSize(c, 4096))
			if err != nil || len(raw) < WireHeaderLen+16 {
				_ = c.Close()
				return
			}
			senderID := hex.EncodeToString(raw[1:17])
			e.mu.RLock()
			peer := e.peersByID[senderID]
			e.mu.RUnlock()
			if peer == nil || peer.cipher == nil {
				_ = c.Close()
				return
			}
			pktType, plain, err := peer.cipher.Open(raw)
			if err != nil {
				_ = c.Close()
				return
			}
			peer.AdoptInboundTCP(c, pktType, plain)
		}(conn)
	}
}

func (e *Engine) udpReadLoop(ctx context.Context, conn *net.UDPConn, isIPv6 bool) {
	buf := make([]byte, 2048)
	for {
		n, addr, err := conn.ReadFromUDP(buf)
		if err != nil {
			select {
			case <-ctx.Done():
				return
			default:
				continue
			}
		}
		raw := buf[:n]
		if IsSTUNResponse(raw) {
			if mapped, _, err := ParseSTUNResponse(raw); err == nil {
				if isIPv6 {
					select {
					case e.stunV6Ch <- mapped:
					default:
					}
				} else if strings.HasSuffix(e.stunV4Alt, fmt.Sprintf(":%d", addr.Port)) {
					select {
					case e.stunV4AltCh <- mapped:
					default:
					}
				} else {
					select {
					case e.stunV4Ch <- mapped:
					default:
					}
				}
			}
			continue
		}
		if n < WireHeaderLen+16 {
			continue
		}
		senderID := hex.EncodeToString(raw[1:17])
		e.mu.RLock()
		peer := e.peersByID[senderID]
		e.mu.RUnlock()
		if peer == nil || peer.cipher == nil {
			continue
		}
		pktType, plain, err := peer.cipher.Open(raw)
		if err != nil {
			continue
		}
		peer.OnUDPPacket(pktType, plain, addr, isIPv6)
	}
}

func (e *Engine) discoverEndpointsOnce() {
	ep := Endpoints{NATType: "unknown"}

	// 1. Dual-port STUN on udp4 (detects public IPv4 + Cone vs Symmetric NAT + port stride)
	if e.udp4 != nil {
		localPort := e.udp4.LocalAddr().(*net.UDPAddr).Port
		ep.IPv4Local = CollectLocalIPv4(localPort)

		var mapped1, mapped2 *net.UDPAddr
		if stunAddr1, err := net.ResolveUDPAddr("udp4", e.stunV4); err == nil {
			req1, _ := BuildSTUNRequest()
			_, _ = e.udp4.WriteToUDP(req1, stunAddr1)
			mapped1 = WaitSTUNOnChan(e.stunV4Ch, 2200*time.Millisecond)
		}
		if mapped1 != nil {
			ep.IPv4Public = mapped1.String()
			if e.stunV4Alt != "" {
				if stunAddr2, err := net.ResolveUDPAddr("udp4", e.stunV4Alt); err == nil {
					req2, _ := BuildSTUNRequest()
					_, _ = e.udp4.WriteToUDP(req2, stunAddr2)
					mapped2 = WaitSTUNOnChan(e.stunV4AltCh, 2000*time.Millisecond)
				}
			}
			if mapped2 != nil {
				if mapped1.Port == mapped2.Port {
					ep.NATType = "cone"
					ep.NATPortDelta = 0
				} else {
					ep.NATType = "symmetric"
					ep.NATPortDelta = mapped2.Port - mapped1.Port
				}
			}
		}

		// 2. UPnP / NAT-PMP automatic gateway port mapping
		if upnpEP, proto, err := MapPortUPnPOrNATPMP(localPort); err == nil && upnpEP != "" {
			ep.UPnPEndpoint = upnpEP
			e.mu.Lock()
			e.upnpProto = proto
			e.mu.Unlock()
		}
	}

	// 3. IPv6 global endpoints + IPv6 STUN
	if e.udp6 != nil {
		localPort6 := e.udp6.LocalAddr().(*net.UDPAddr).Port
		ep.IPv6Endpoints = CollectLocalGlobalIPv6(localPort6)
		if e.stunV6 != "" {
			if stunAddr6, err := net.ResolveUDPAddr("udp6", e.stunV6); err == nil {
				req, _ := BuildSTUNRequest()
				_, _ = e.udp6.WriteToUDP(req, stunAddr6)
				if mapped := WaitSTUNOnChan(e.stunV6Ch, 1800*time.Millisecond); mapped != nil {
					s := mapped.String()
					found := false
					for _, x := range ep.IPv6Endpoints {
						if x == s {
							found = true
							break
						}
					}
					if !found {
						ep.IPv6Endpoints = append([]string{s}, ep.IPv6Endpoints...)
					}
				}
			}
		}
	}

	// 4. TCP P2P endpoint reflection (RFC 5382) - reuse existing TCPPublic if already discovered to prevent 25s endpoint churn
	if e.tcpPort > 0 {
		ep.TCPLocal = CollectLocalIPv4(e.tcpPort)
		e.mu.RLock()
		prevTCP := e.endpoints.TCPPublic
		e.mu.RUnlock()
		if prevTCP != "" {
			ep.TCPPublic = prevTCP
		} else if tcpPub, err := DiscoverPublicTCP(e.tcpPort, e.tcpReflector); err == nil {
			ep.TCPPublic = tcpPub
		}
	}

	e.mu.Lock()
	oldJSON, _ := json.Marshal(e.endpoints)
	newJSON, _ := json.Marshal(ep)
	e.endpoints = ep
	upnpProto := e.upnpProto
	changed := string(oldJSON) != string(newJSON)
	e.mu.Unlock()

	if changed {
		upnpInfo := "无"
		if ep.UPnPEndpoint != "" {
			upnpInfo = fmt.Sprintf("%s (%s)", ep.UPnPEndpoint, upnpProto)
		}
		e.AddLog("INFO", fmt.Sprintf("端点探测完成: NAT=%s(Δ%d) | IPv4=%s | UPnP=%s | TCP=%s | IPv6=%v",
			ep.NATType, ep.NATPortDelta, ep.IPv4Public, upnpInfo, ep.TCPPublic, ep.IPv6Endpoints))
		e.sendEndpoints(ep)
	}
}

func (e *Engine) sendEndpoints(ep Endpoints) {
	e.SendSignal(map[string]any{
		"type":           "update_endpoints",
		"ipv6_endpoints": ep.IPv6Endpoints,
		"upnp_endpoint":  ep.UPnPEndpoint,
		"ipv4_public":    ep.IPv4Public,
		"ipv4_local":     ep.IPv4Local,
		"nat_type":       ep.NATType,
		"nat_port_delta": ep.NATPortDelta,
		"tcp_public":     ep.TCPPublic,
		"tcp_local":      ep.TCPLocal,
	})
}

func (e *Engine) localEndpoints() Endpoints {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.endpoints
}

func (e *Engine) endpointDiscoveryLoop(ctx context.Context) {
	e.discoverEndpointsOnce()
	ticker := time.NewTicker(25 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			e.discoverEndpointsOnce()
		}
	}
}

func (e *Engine) wsLoop(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		default:
		}
		if err := e.runWSOnce(ctx); err != nil {
			e.AddLog("WARN", "信令服务连接中断，3秒后自动重连...")
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(3 * time.Second):
		}
	}
}

func (e *Engine) runWSOnce(ctx context.Context) error {
	u, err := url.Parse(e.cfg.ServerURL)
	if err != nil {
		return err
	}
	if u.Scheme == "https" {
		u.Scheme = "wss"
	} else {
		u.Scheme = "ws"
	}
	u.Path = "/ws"
	q := u.Query()
	q.Set("token", e.cfg.Token)
	q.Set("device_id", e.cfg.DeviceID)
	u.RawQuery = q.Encode()

	conn, _, err := websocket.DefaultDialer.DialContext(ctx, u.String(), nil)
	if err != nil {
		return err
	}
	e.mu.Lock()
	e.wsConn = conn
	e.wsConnected = true
	e.mu.Unlock()
	e.AddLog("INFO", "已连接内置信令控制服务（STUN 地址已隐藏，零中继）")

	e.sendEndpoints(e.localEndpoints())

	defer func() {
		_ = conn.Close()
		e.mu.Lock()
		if e.wsConn == conn {
			e.wsConn = nil
			e.wsConnected = false
		}
		e.mu.Unlock()
	}()

	go func() {
		<-ctx.Done()
		_ = conn.Close()
	}()

	for {
		_, raw, err := conn.ReadMessage()
		if err != nil {
			return err
		}
		e.handleWSMessage(raw)
	}
}

func (e *Engine) SendSignal(v any) {
	e.mu.RLock()
	conn := e.wsConn
	e.mu.RUnlock()
	if conn == nil {
		return
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return
	}
	e.wsWriteMu.Lock()
	_ = conn.SetWriteDeadline(time.Now().Add(8 * time.Second))
	_ = conn.WriteMessage(websocket.TextMessage, raw)
	e.wsWriteMu.Unlock()
}

func (e *Engine) handleWSMessage(raw []byte) {
	var env struct {
		Type          string          `json:"type"`
		STUNServer    string          `json:"stun_server"`
		STUNServer2   string          `json:"stun_server2"`
		STUNIPv6      string          `json:"stun_ipv6"`
		TCPReflector  string          `json:"tcp_reflector"`
		Peers         []PeerInfo      `json:"peers"`
		FromDeviceID  string          `json:"from_device_id"`
		PeerEndpoints Endpoints       `json:"peer_endpoints"`
		DelayMs       int             `json:"delay_ms"`
		SignalType    string          `json:"signal_type"`
		SDP           string          `json:"sdp"`
		Candidate     json.RawMessage `json:"candidate"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return
	}
	switch env.Type {
	case "welcome":
		e.mu.Lock()
		if env.STUNServer != "" {
			e.stunV4 = env.STUNServer
		}
		if env.STUNServer2 != "" {
			e.stunV4Alt = env.STUNServer2
		}
		if env.STUNIPv6 != "" {
			e.stunV6 = env.STUNIPv6
		}
		if env.TCPReflector != "" {
			e.tcpReflector = env.TCPReflector
		}
		e.mu.Unlock()
		go e.discoverEndpointsOnce()
		e.syncPeers(env.Peers)

	case "peer_update":
		e.syncPeers(env.Peers)

	case "punch_sync":
		e.mu.RLock()
		peer := e.peersByID[env.FromDeviceID]
		e.mu.RUnlock()
		if peer != nil {
			go peer.OnPunchSync(env.PeerEndpoints)
		}

	case "sym_punch_sync":
		e.mu.RLock()
		peer := e.peersByID[env.FromDeviceID]
		e.mu.RUnlock()
		if peer != nil {
			go peer.OnSymPunchSync(env.PeerEndpoints)
		}

	case "tcp_punch_sync":
		e.mu.RLock()
		peer := e.peersByID[env.FromDeviceID]
		e.mu.RUnlock()
		if peer != nil {
			go peer.OnTCPPunchSync(env.PeerEndpoints, env.DelayMs)
		}

	case "webrtc_signal":
		e.mu.RLock()
		peer := e.peersByID[env.FromDeviceID]
		e.mu.RUnlock()
		if peer != nil {
			go peer.HandleWebRTCSignal(env.SignalType, env.SDP, env.Candidate)
		}
	}
}

func (e *Engine) syncPeers(list []PeerInfo) {
	seen := make(map[string]bool)
	var toRace []*PeerSession

	e.mu.Lock()
	for _, info := range list {
		seen[info.DeviceID] = true
		ps, ok := e.peersByID[info.DeviceID]
		if !ok {
			var err error
			ps, err = NewPeerSession(e, info)
			if err != nil {
				continue
			}
			e.peersByID[info.DeviceID] = ps
			e.peersByIP[info.VirtualIP] = ps
			if info.Online {
				toRace = append(toRace, ps)
			}
		} else {
			e.peersByIP[info.VirtualIP] = ps
			if ps.UpdateInfo(info) {
				toRace = append(toRace, ps)
			}
		}
	}
	for id, ps := range e.peersByID {
		if !seen[id] {
			ps.Close()
			delete(e.peersByID, id)
			delete(e.peersByIP, ps.info.VirtualIP)
		}
	}
	e.mu.Unlock()

	for _, ps := range toRace {
		go ps.StartDirectRace("对端上线/端点更新")
	}
}

func (e *Engine) RetryPeer(deviceID string) error {
	e.mu.RLock()
	ps := e.peersByID[deviceID]
	e.mu.RUnlock()
	if ps == nil {
		return errors.New("节点不存在")
	}
	go ps.StartDirectRace("用户手动重试 6 路直连")
	return nil
}

func (e *Engine) keepaliveLoop(ctx context.Context) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			e.mu.RLock()
			peers := make([]*PeerSession, 0, len(e.peersByID))
			for _, p := range e.peersByID {
				peers = append(peers, p)
			}
			e.mu.RUnlock()
			for _, p := range peers {
				p.SendKeepaliveIfConnected()
			}
		}
	}
}

func (e *Engine) Status() EngineStatus {
	e.mu.RLock()
	peers := make([]PeerSnapshot, 0, len(e.peersByID))
	for _, p := range e.peersByID {
		peers = append(peers, p.Snapshot())
	}
	st := EngineStatus{
		LoggedIn:    e.cfg.Token != "",
		Connected:   e.running,
		ServiceMode: e.serviceMode,
		WSConnected: e.wsConnected,
		TunActive:   e.tunActive,
		TunError:    e.tunError,
		ServerURL:   "内置官方节点",
		Username:    e.cfg.Username,
		DeviceID:    e.cfg.DeviceID,
		DeviceName:  e.cfg.DeviceName,
		VirtualIP:   e.cfg.VirtualIP,
		STUNServer:  "内置穿透服务（已隐藏）",
		UPnPProto:   e.upnpProto,
		SplitMode:   NormalizeSplitMode(e.cfg.SplitMode),
		SplitApps:   append([]SplitAppRule(nil), e.cfg.SplitApps...),
		Endpoints:   e.endpoints,
		Peers:       peers,
	}
	e.mu.RUnlock()

	sort.Slice(st.Peers, func(i, j int) bool {
		return st.Peers[i].VirtualIP < st.Peers[j].VirtualIP
	})

	e.logsMu.Lock()
	st.Logs = append([]LogEntry(nil), e.logs...)
	e.logsMu.Unlock()
	return st
}
