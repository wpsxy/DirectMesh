package main

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/rand"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/pion/webrtc/v4"
)

type MethodDiag struct {
	Status string `json:"status"` // idle, probing, ok, failed, skipped
	Detail string `json:"detail"`
	RTTMs  int64  `json:"rtt_ms"`
}

type PeerDiag struct {
	IPv6   MethodDiag `json:"ipv6"`
	UPnP   MethodDiag `json:"upnp"`
	UDPP2P MethodDiag `json:"udp_p2p"`
	SymNAT MethodDiag `json:"sym_nat"`
	TCPP2P MethodDiag `json:"tcp_p2p"`
	WebRTC MethodDiag `json:"webrtc"`
}

type PeerSnapshot struct {
	DeviceID       string    `json:"device_id"`
	DeviceName     string    `json:"device_name"`
	Platform       string    `json:"platform"`
	VirtualIP      string    `json:"virtual_ip"`
	Online         bool      `json:"online"`
	State          string    `json:"state"`       // offline, connecting, connected, failed
	ActiveMode     string    `json:"active_mode"` // "", ipv6, upnp, udp_p2p, sym_nat, tcp_p2p, webrtc
	ActiveEndpoint string    `json:"active_endpoint"`
	RTTMs          int64     `json:"rtt_ms"`
	FailReason     string    `json:"fail_reason"`
	TxBytes        uint64    `json:"tx_bytes"`
	RxBytes        uint64    `json:"rx_bytes"`
	Diag           PeerDiag  `json:"diag"`
	Endpoints      Endpoints `json:"endpoints"`
}

type PeerSession struct {
	engine *Engine

	mu             sync.RWMutex
	info           PeerInfo
	cipher         *PeerCipher
	state          string
	activeMode     string
	activeUDPAddr  *net.UDPAddr
	activeSymConn  *net.UDPConn // dedicated birthday socket if sym_nat won on ephemeral socket
	activeTCPConn  net.Conn     // active direct TCP P2P connection
	tcpWriteMu     sync.Mutex
	activeEndpoint string
	rttMs          int64
	failReason     string
	txBytes        uint64
	rxBytes        uint64
	lastRxTime     time.Time
	diag           PeerDiag

	raceGen    uint64
	raceCancel context.CancelFunc
	raceNotify chan struct{}

	// WebRTC state
	pc           *webrtc.PeerConnection
	dc           *webrtc.DataChannel
	pendingICE   []webrtc.ICECandidateInit
	webrtcOpen   bool
	webrtcPingTs int64
}

func modePriority(mode string) int {
	switch mode {
	case "ipv6":
		return 6
	case "upnp":
		return 5
	case "udp_p2p":
		return 4
	case "sym_nat":
		return 3
	case "tcp_p2p":
		return 2
	case "webrtc":
		return 1
	default:
		return 0
	}
}

func NewPeerSession(engine *Engine, info PeerInfo) (*PeerSession, error) {
	c, err := NewPeerCipher(engine.keyPair.Priv, info.PublicKey, engine.cfg.DeviceID, info.DeviceID)
	if err != nil {
		return nil, err
	}
	return &PeerSession{
		engine:     engine,
		info:       info,
		cipher:     c,
		state:      "offline",
		raceNotify: make(chan struct{}, 32),
		diag: PeerDiag{
			IPv6:   MethodDiag{Status: "idle"},
			UPnP:   MethodDiag{Status: "idle"},
			UDPP2P: MethodDiag{Status: "idle"},
			SymNAT: MethodDiag{Status: "idle"},
			TCPP2P: MethodDiag{Status: "idle"},
			WebRTC: MethodDiag{Status: "idle"},
		},
	}, nil
}

func (p *PeerSession) UpdateInfo(info PeerInfo) bool {
	p.mu.Lock()
	wasOnline := p.info.Online
	oldEP, _ := json.Marshal(p.info.Endpoints)
	newEP, _ := json.Marshal(info.Endpoints)
	epChanged := string(oldEP) != string(newEP)
	p.info = info
	if info.PublicKey != "" && p.cipher == nil {
		if c, err := NewPeerCipher(p.engine.keyPair.Priv, info.PublicKey, p.engine.cfg.DeviceID, info.DeviceID); err == nil {
			p.cipher = c
		}
	}
	state := p.state
	p.mu.Unlock()

	if !info.Online {
		p.SetOffline()
		return false
	}
	if !wasOnline || state == "offline" || (state == "failed" && epChanged) {
		return true
	}
	return false
}

func (p *PeerSession) SetOffline() {
	p.mu.Lock()
	if p.raceCancel != nil {
		p.raceCancel()
		p.raceCancel = nil
	}
	p.raceGen++
	p.closeAuxTransportsLocked("")
	p.state = "offline"
	p.activeMode = ""
	p.activeUDPAddr = nil
	p.activeEndpoint = ""
	p.failReason = ""
	p.rttMs = 0
	p.diag = PeerDiag{
		IPv6:   MethodDiag{Status: "idle"},
		UPnP:   MethodDiag{Status: "idle"},
		UDPP2P: MethodDiag{Status: "idle"},
		SymNAT: MethodDiag{Status: "idle"},
		TCPP2P: MethodDiag{Status: "idle"},
		WebRTC: MethodDiag{Status: "idle"},
	}
	p.mu.Unlock()
}

func (p *PeerSession) Close() {
	p.SetOffline()
}

func (p *PeerSession) Snapshot() PeerSnapshot {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return PeerSnapshot{
		DeviceID:       p.info.DeviceID,
		DeviceName:     p.info.DeviceName,
		Platform:       p.info.Platform,
		VirtualIP:      p.info.VirtualIP,
		Online:         p.info.Online,
		State:          p.state,
		ActiveMode:     p.activeMode,
		ActiveEndpoint: p.activeEndpoint,
		RTTMs:          p.rttMs,
		FailReason:     p.failReason,
		TxBytes:        p.txBytes,
		RxBytes:        p.rxBytes,
		Diag:           p.diag,
		Endpoints:      p.info.Endpoints,
	}
}

func (p *PeerSession) notifyRace() {
	select {
	case p.raceNotify <- struct{}{}:
	default:
	}
}

// StartDirectRace launches all 6 pure-direct methods concurrently:
// 1. IPv6 > 2. UPnP/NAT-PMP > 3. UDP P2P > 4. SymNAT Prediction/Birthday > 5. TCP P2P > 6. WebRTC (no TURN).
// If all 6 fail within 14s, explicitly declares FAILED (zero relay).
func (p *PeerSession) StartDirectRace(reason string) {
	p.mu.Lock()
	if !p.info.Online {
		p.mu.Unlock()
		return
	}
	if p.raceCancel != nil {
		p.raceCancel()
	}
	p.closeAuxTransportsLocked("")
	p.raceGen++
	gen := p.raceGen
	ctx, cancel := context.WithCancel(context.Background())
	p.raceCancel = cancel

	p.state = "connecting"
	p.activeMode = ""
	p.activeUDPAddr = nil
	p.activeEndpoint = ""
	p.failReason = ""
	p.rttMs = 0
	p.diag = PeerDiag{
		IPv6:   MethodDiag{Status: "probing", Detail: "正在探测 IPv6 直连..."},
		UPnP:   MethodDiag{Status: "probing", Detail: "正在探测 UPnP/NAT-PMP 映射直连..."},
		UDPP2P: MethodDiag{Status: "probing", Detail: "正在进行 UDP P2P 标准打洞..."},
		SymNAT: MethodDiag{Status: "probing", Detail: "正在进行对称 NAT 端口预测与生日攻击打洞..."},
		TCPP2P: MethodDiag{Status: "probing", Detail: "正在进行 TCP P2P 同时打开打洞..."},
		WebRTC: MethodDiag{Status: "probing", Detail: "正在建立 WebRTC 直连（禁用中继）..."},
	}
	peerName := p.info.DeviceName
	peerVIP := p.info.VirtualIP
	p.mu.Unlock()

	p.engine.AddLog("INFO", fmt.Sprintf("开始对 %s (%s) 6路并发直连竞速 [%s]：IPv6 / UPnP / UDP P2P / 对称NAT / TCP P2P / WebRTC", peerName, peerVIP, reason))

	go p.probeIPv6(ctx, gen)
	go p.probeUPnP(ctx, gen)
	go p.probeUDPP2P(ctx, gen)
	go p.probeSymNAT(ctx, gen)
	go p.probeTCPP2P(ctx, gen)
	go p.probeWebRTC(ctx, gen)
	go p.arbitrateRace(ctx, cancel, gen)
}

// --- 1. IPv6 Direct ---

func (p *PeerSession) probeIPv6(ctx context.Context, gen uint64) {
	localV6 := p.engine.localEndpoints().IPv6Endpoints
	p.mu.RLock()
	peerV6 := append([]string(nil), p.info.Endpoints.IPv6Endpoints...)
	p.mu.RUnlock()

	if p.engine.udp6 == nil || len(localV6) == 0 || len(peerV6) == 0 {
		msg := "本机或对端无可用公网 IPv6"
		if len(localV6) == 0 && len(peerV6) > 0 {
			msg = "本机无公网 IPv6 地址"
		} else if len(localV6) > 0 && len(peerV6) == 0 {
			msg = "对端无公网 IPv6 地址"
		}
		p.setDiag(gen, "ipv6", MethodDiag{Status: "skipped", Detail: msg})
		return
	}

	var targets []*net.UDPAddr
	for _, ep := range peerV6 {
		if a, err := net.ResolveUDPAddr("udp6", ep); err == nil {
			targets = append(targets, a)
		}
	}
	if len(targets) == 0 {
		p.setDiag(gen, "ipv6", MethodDiag{Status: "failed", Detail: "对端 IPv6 地址解析失败"})
		return
	}

	deadline := time.NewTimer(6 * time.Second)
	ticker := time.NewTicker(300 * time.Millisecond)
	defer deadline.Stop()
	defer ticker.Stop()

	sendBurst := func() {
		pkt := p.buildProbePing(PathTagIPv6)
		for _, t := range targets {
			_, _ = p.engine.udp6.WriteToUDP(pkt, t)
		}
	}

	sendBurst()
	for {
		select {
		case <-ctx.Done():
			return
		case <-deadline.C:
			if p.getDiagStatus("ipv6") == "probing" {
				p.setDiag(gen, "ipv6", MethodDiag{Status: "failed", Detail: "IPv6 直连探测超时"})
			}
			return
		case <-ticker.C:
			if p.getDiagStatus("ipv6") != "probing" {
				return
			}
			sendBurst()
		}
	}
}

// --- 2. UPnP / NAT-PMP Direct ---

func (p *PeerSession) probeUPnP(ctx context.Context, gen uint64) {
	localUPnP := p.engine.localEndpoints().UPnPEndpoint
	p.mu.RLock()
	peerUPnP := p.info.Endpoints.UPnPEndpoint
	p.mu.RUnlock()

	if p.engine.udp4 == nil || (peerUPnP == "" && localUPnP == "") {
		p.setDiag(gen, "upnp", MethodDiag{Status: "skipped", Detail: "双端网关均未开启 UPnP/NAT-PMP"})
		return
	}

	if peerUPnP == "" {
		// Wait briefly for peer to hit our local UPnP mapped port
		select {
		case <-ctx.Done():
			return
		case <-time.After(5 * time.Second):
			if p.getDiagStatus("upnp") == "probing" {
				p.setDiag(gen, "upnp", MethodDiag{Status: "failed", Detail: "本机已映射 UPnP 但未收到对端探测"})
			}
			return
		}
	}

	target, err := net.ResolveUDPAddr("udp4", peerUPnP)
	if err != nil {
		p.setDiag(gen, "upnp", MethodDiag{Status: "failed", Detail: "对端 UPnP 端点无效"})
		return
	}

	deadline := time.NewTimer(6 * time.Second)
	ticker := time.NewTicker(250 * time.Millisecond)
	defer deadline.Stop()
	defer ticker.Stop()

	_, _ = p.engine.udp4.WriteToUDP(p.buildProbePing(PathTagUPnP), target)
	for {
		select {
		case <-ctx.Done():
			return
		case <-deadline.C:
			if p.getDiagStatus("upnp") == "probing" {
				p.setDiag(gen, "upnp", MethodDiag{Status: "failed", Detail: "UPnP/NAT-PMP 映射直连超时"})
			}
			return
		case <-ticker.C:
			if p.getDiagStatus("upnp") != "probing" {
				return
			}
			_, _ = p.engine.udp4.WriteToUDP(p.buildProbePing(PathTagUPnP), target)
		}
	}
}

// --- 3. Standard UDP P2P Hole Punching ---

func (p *PeerSession) probeUDPP2P(ctx context.Context, gen uint64) {
	if p.engine.udp4 == nil {
		p.setDiag(gen, "udp_p2p", MethodDiag{Status: "failed", Detail: "本地 IPv4 UDP 套接字未就绪"})
		return
	}

	p.engine.SendSignal(map[string]any{
		"type":             "punch_request",
		"target_device_id": p.info.DeviceID,
	})

	deadline := time.NewTimer(10 * time.Second)
	ticker := time.NewTicker(250 * time.Millisecond)
	defer deadline.Stop()
	defer ticker.Stop()

	sendBurst := func() {
		targets := p.collectIPv4Targets()
		if len(targets) == 0 {
			return
		}
		pkt := p.buildProbePing(PathTagUDPP2P)
		for _, t := range targets {
			_, _ = p.engine.udp4.WriteToUDP(pkt, t)
		}
	}

	sendBurst()
	for {
		select {
		case <-ctx.Done():
			return
		case <-deadline.C:
			if p.getDiagStatus("udp_p2p") == "probing" {
				p.setDiag(gen, "udp_p2p", MethodDiag{Status: "failed", Detail: "标准 UDP P2P 打洞超时"})
			}
			return
		case <-ticker.C:
			if p.getDiagStatus("udp_p2p") != "probing" {
				return
			}
			sendBurst()
		}
	}
}

// --- 4. Symmetric NAT Port Prediction + Birthday Attack ---

func (p *PeerSession) probeSymNAT(ctx context.Context, gen uint64) {
	if p.engine.udp4 == nil {
		p.setDiag(gen, "sym_nat", MethodDiag{Status: "failed", Detail: "本地 IPv4 UDP 未就绪"})
		return
	}
	p.mu.RLock()
	pub := p.info.Endpoints.IPv4Public
	peerDelta := p.info.Endpoints.NATPortDelta
	peerNAT := p.info.Endpoints.NATType
	p.mu.RUnlock()

	if pub == "" {
		// Give endpoint discovery a brief moment
		select {
		case <-ctx.Done():
			return
		case <-time.After(1200 * time.Millisecond):
		}
		p.mu.RLock()
		pub = p.info.Endpoints.IPv4Public
		peerDelta = p.info.Endpoints.NATPortDelta
		peerNAT = p.info.Endpoints.NATType
		p.mu.RUnlock()
	}

	baseAddr, err := net.ResolveUDPAddr("udp4", pub)
	if err != nil || baseAddr == nil || baseAddr.IP == nil {
		p.setDiag(gen, "sym_nat", MethodDiag{Status: "skipped", Detail: "缺少对端公网 IPv4 端点"})
		return
	}

	// Coordinate simultaneous birthday/prediction burst
	p.engine.SendSignal(map[string]any{
		"type":             "sym_punch_request",
		"target_device_id": p.info.DeviceID,
	})

	// Build predicted ports (delta stride + nearby window + birthday random targets)
	predictedPorts := buildPredictedPorts(baseAddr.Port, peerDelta, peerNAT)

	// Open a 48-socket birthday pool on ephemeral local ports
	const poolSize = 48
	pool := make([]*net.UDPConn, 0, poolSize)
	for i := 0; i < poolSize; i++ {
		c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4zero, Port: 0})
		if err != nil {
			break
		}
		pool = append(pool, c)
	}

	winCh := make(chan *net.UDPConn, 1)
	var winner *net.UDPConn
	var winMu sync.Mutex

	// Start reader goroutines on birthday sockets
	for _, c := range pool {
		go func(sock *net.UDPConn) {
			buf := make([]byte, 2048)
			for {
				n, from, err := sock.ReadFromUDP(buf)
				if err != nil {
					return
				}
				if n < WireHeaderLen+16 {
					continue
				}
				senderID := hex.EncodeToString(buf[1:17])
				if senderID != p.info.DeviceID {
					continue
				}
				pktType, plain, err := p.cipher.Open(buf[:n])
				if err != nil {
					continue
				}
				if pktType == PktProbePing && len(plain) >= 9 {
					// Reply PONG from the exact birthday socket that received PING
					pong := p.cipher.Seal(PktProbePong, plain[:9])
					_, _ = sock.WriteToUDP(pong, from)
					// Send reverse PING to verify bidirectional
					_, _ = sock.WriteToUDP(p.buildProbePing(PathTagSymNAT), from)
					continue
				}
				if pktType == PktProbePong && len(plain) >= 9 {
					winMu.Lock()
					if winner == nil {
						winner = sock
						winMu.Unlock()
						select {
						case winCh <- sock:
						default:
						}
						// Promote this dedicated birthday socket as sym_nat transport
						sentTs := int64(binary.BigEndian.Uint64(plain[1:9]))
						rtt := time.Now().UnixMilli() - sentTs
						if rtt < 0 {
							rtt = 0
						}
						p.promoteSymSocket(gen, sock, from, rtt)
						// Keep reading data/keepalive on this winning socket until closed!
						p.symSocketReadLoop(sock, gen)
						return
					}
					winMu.Unlock()
					return
				}
			}
		}(c)
	}

	defer func() {
		winMu.Lock()
		w := winner
		winMu.Unlock()
		for _, c := range pool {
			if c != w {
				_ = c.Close()
			}
		}
	}()

	// Spray waves for up to 10 seconds
	deadline := time.NewTimer(10 * time.Second)
	ticker := time.NewTicker(450 * time.Millisecond)
	defer deadline.Stop()
	defer ticker.Stop()

	spray := func() {
		// Wave A: Main UDP socket sprays predicted ports on peer
		pkt := p.buildProbePing(PathTagSymNAT)
		for _, port := range predictedPorts {
			_, _ = p.engine.udp4.WriteToUDP(pkt, &net.UDPAddr{IP: baseAddr.IP, Port: port})
		}
		// Wave B: Each birthday socket probes peer basePort + top 3 predicted ports
		top := predictedPorts
		if len(top) > 4 {
			top = top[:4]
		}
		for _, sock := range pool {
			p2 := p.buildProbePing(PathTagSymNAT)
			_, _ = sock.WriteToUDP(p2, baseAddr)
			for _, port := range top {
				_, _ = sock.WriteToUDP(p2, &net.UDPAddr{IP: baseAddr.IP, Port: port})
			}
		}
	}

	spray()
	for {
		select {
		case <-ctx.Done():
			return
		case <-winCh:
			return
		case <-deadline.C:
			if p.getDiagStatus("sym_nat") == "probing" {
				p.setDiag(gen, "sym_nat", MethodDiag{Status: "failed", Detail: "端口预测与生日攻击未命中（可能为双端严格随机对称 NAT）"})
			}
			return
		case <-ticker.C:
			if p.getDiagStatus("sym_nat") != "probing" {
				return
			}
			spray()
		}
	}
}

func buildPredictedPorts(basePort, delta int, peerNAT string) []int {
	seen := make(map[int]bool)
	var ports []int
	add := func(pt int) {
		if pt >= 1024 && pt <= 65535 && !seen[pt] {
			seen[pt] = true
			ports = append(ports, pt)
		}
	}
	// 1. Stride prediction if dual-STUN observed a linear delta
	if delta != 0 && delta >= -32 && delta <= 32 {
		for k := 1; k <= 24; k++ {
			add(basePort + k*delta)
		}
	}
	// 2. Nearby port window around basePort (handles common +1/+2 NAT allocation)
	for off := 1; off <= 14; off++ {
		add(basePort + off)
		add(basePort - off)
	}
	// 3. Birthday random ports across ephemeral range
	rng := rand.New(rand.NewSource(time.Now().UnixNano()))
	extra := 32
	if peerNAT == "symmetric" {
		extra = 56
	}
	for i := 0; i < extra; i++ {
		add(10000 + rng.Intn(55000))
	}
	return ports
}

func (p *PeerSession) promoteSymSocket(gen uint64, sock *net.UDPConn, from *net.UDPAddr, rtt int64) {
	epStr := from.String()
	p.mu.Lock()
	if p.raceGen != gen {
		p.mu.Unlock()
		_ = sock.Close()
		return
	}
	p.diag.SymNAT = MethodDiag{Status: "ok", Detail: "对称 NAT 预测/生日打洞成功 (" + epStr + ")", RTTMs: rtt}
	if modePriority("sym_nat") > modePriority(p.activeMode) {
		p.activeMode = "sym_nat"
		p.activeUDPAddr = cloneUDPAddr(from)
		if p.activeSymConn != nil && p.activeSymConn != sock {
			_ = p.activeSymConn.Close()
		}
		p.activeSymConn = sock
		p.activeEndpoint = epStr
		p.state = "connected"
		p.failReason = ""
		p.rttMs = rtt
		p.lastRxTime = time.Now()
		p.engine.AddLog("INFO", fmt.Sprintf("已通过 [对称NAT生日/预测打洞] 连通 %s (%s) -> %s (RTT %dms)", p.info.DeviceName, p.info.VirtualIP, epStr, rtt))
	} else {
		// Higher priority already won; close this dedicated socket
		_ = sock.Close()
	}
	p.mu.Unlock()
	p.notifyRace()
}

func (p *PeerSession) symSocketReadLoop(sock *net.UDPConn, gen uint64) {
	buf := make([]byte, 2048)
	for {
		n, from, err := sock.ReadFromUDP(buf)
		if err != nil {
			return
		}
		if n < WireHeaderLen+16 {
			continue
		}
		if hex.EncodeToString(buf[1:17]) != p.info.DeviceID {
			continue
		}
		pktType, plain, err := p.cipher.Open(buf[:n])
		if err != nil {
			continue
		}
		p.mu.Lock()
		p.lastRxTime = time.Now()
		p.mu.Unlock()
		switch pktType {
		case PktData:
			p.handleDecryptedIPPacket(plain)
		case PktKeepalive:
			if len(plain) >= 8 {
				_, _ = sock.WriteToUDP(p.cipher.Seal(PktKeepaliveAck, plain[:8]), from)
			}
		case PktKeepaliveAck:
			if len(plain) >= 8 {
				rtt := time.Now().UnixMilli() - int64(binary.BigEndian.Uint64(plain[:8]))
				if rtt >= 0 {
					p.mu.Lock()
					p.rttMs = rtt
					p.mu.Unlock()
				}
			}
		}
	}
}

func (p *PeerSession) OnSymPunchSync(ep Endpoints) {
	p.mergeEndpoints(ep)
	if p.engine.udp4 == nil || ep.IPv4Public == "" {
		return
	}
	baseAddr, err := net.ResolveUDPAddr("udp4", ep.IPv4Public)
	if err != nil {
		return
	}
	ports := buildPredictedPorts(baseAddr.Port, ep.NATPortDelta, ep.NATType)
	pkt := p.buildProbePing(PathTagSymNAT)
	_, _ = p.engine.udp4.WriteToUDP(pkt, baseAddr)
	for _, pt := range ports {
		_, _ = p.engine.udp4.WriteToUDP(pkt, &net.UDPAddr{IP: baseAddr.IP, Port: pt})
	}
}

// --- 5. TCP P2P Simultaneous Open (RFC 5382) ---

func (p *PeerSession) probeTCPP2P(ctx context.Context, gen uint64) {
	if p.engine.tcpPort == 0 {
		p.setDiag(gen, "tcp_p2p", MethodDiag{Status: "skipped", Detail: "本地 TCP P2P 监听未就绪"})
		return
	}

	p.engine.SendSignal(map[string]any{
		"type":             "tcp_punch_request",
		"target_device_id": p.info.DeviceID,
	})

	// 3 simultaneous-open dial waves
	for wave := 0; wave < 3; wave++ {
		if ctx.Err() != nil || p.getDiagStatus("tcp_p2p") != "probing" {
			return
		}
		targets := p.collectTCPTargets()
		if len(targets) > 0 {
			var wg sync.WaitGroup
			for _, addr := range targets {
				wg.Add(1)
				go func(target string) {
					defer wg.Done()
					conn, err := DialReusableTCP(ctx, p.engine.tcpPort, target, 2500*time.Millisecond)
					if err != nil {
						return
					}
					p.handleEstablishedTCP(conn, gen)
				}(addr)
			}
			wg.Wait()
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(1200 * time.Millisecond):
		}
	}

	// Wait remaining window for inbound Accept
	select {
	case <-ctx.Done():
		return
	case <-time.After(3 * time.Second):
	}
	if p.getDiagStatus("tcp_p2p") == "probing" {
		p.setDiag(gen, "tcp_p2p", MethodDiag{Status: "failed", Detail: "TCP P2P 同时打开打洞超时"})
	}
}

func (p *PeerSession) collectTCPTargets() []string {
	p.mu.RLock()
	ep := p.info.Endpoints
	p.mu.RUnlock()
	seen := make(map[string]bool)
	var list []string
	add := func(s string) {
		s = strings.TrimSpace(s)
		if s != "" && !seen[s] {
			seen[s] = true
			list = append(list, s)
		}
	}
	add(ep.TCPPublic)
	for _, loc := range ep.TCPLocal {
		add(loc)
	}
	return list
}

func (p *PeerSession) OnTCPPunchSync(ep Endpoints, delayMs int) {
	p.mergeEndpoints(ep)
	if p.engine.tcpPort == 0 {
		return
	}
	p.mu.RLock()
	gen := p.raceGen
	if p.state == "connected" && modePriority(p.activeMode) >= modePriority("tcp_p2p") {
		p.mu.RUnlock()
		return
	}
	p.mu.RUnlock()

	if delayMs > 0 && delayMs < 500 {
		time.Sleep(time.Duration(delayMs) * time.Millisecond)
	}
	for _, target := range p.collectTCPTargets() {
		go func(addr string) {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			conn, err := DialReusableTCP(ctx, p.engine.tcpPort, addr, 2500*time.Millisecond)
			if err != nil {
				return
			}
			p.handleEstablishedTCP(conn, gen)
		}(target)
	}
}

func (p *PeerSession) handleEstablishedTCP(conn net.Conn, gen uint64) {
	if err := WriteFramedTCP(conn, p.buildProbePing(PathTagTCP)); err != nil {
		_ = conn.Close()
		return
	}
	p.tcpReadLoop(conn, gen)
}

// AdoptInboundTCP handles an inbound TCP connection accepted by Engine.tcpAcceptLoop after
// its first authenticated frame identified this peer.
func (p *PeerSession) AdoptInboundTCP(conn net.Conn, firstType byte, firstPlain []byte) {
	p.mu.RLock()
	gen := p.raceGen
	p.mu.RUnlock()

	if firstType == PktProbePing && len(firstPlain) >= 9 {
		_ = WriteFramedTCP(conn, p.cipher.Seal(PktProbePong, firstPlain[:9]))
		_ = WriteFramedTCP(conn, p.buildProbePing(PathTagTCP))
	} else if firstType == PktProbePong && len(firstPlain) >= 9 {
		sentTs := int64(binary.BigEndian.Uint64(firstPlain[1:9]))
		rtt := time.Now().UnixMilli() - sentTs
		if rtt < 0 {
			rtt = 0
		}
		p.promoteTCPConn(gen, conn, rtt)
	}
	p.tcpReadLoop(conn, gen)
}

func (p *PeerSession) tcpReadLoop(conn net.Conn, gen uint64) {
	defer func() {
		_ = conn.Close()
		p.mu.Lock()
		wasActive := p.activeTCPConn == conn && p.activeMode == "tcp_p2p"
		if p.activeTCPConn == conn {
			p.activeTCPConn = nil
		}
		p.mu.Unlock()
		if wasActive {
			p.engine.AddLog("WARN", fmt.Sprintf("与 %s 的 TCP P2P 直连断开，将重新发起 6 路直连竞速", p.info.DeviceName))
			go p.StartDirectRace("TCP P2P 断开重连")
		}
	}()

	reader := bufio.NewReaderSize(conn, 8192)
	for {
		_ = conn.SetReadDeadline(time.Now().Add(25 * time.Second))
		raw, err := ReadFramedTCP(reader)
		if err != nil {
			return
		}
		if len(raw) < WireHeaderLen+16 {
			continue
		}
		if hex.EncodeToString(raw[1:17]) != p.info.DeviceID {
			continue
		}
		pktType, plain, err := p.cipher.Open(raw)
		if err != nil {
			continue
		}
		p.mu.Lock()
		p.lastRxTime = time.Now()
		p.mu.Unlock()

		switch pktType {
		case PktProbePing:
			if len(plain) >= 9 {
				p.tcpWriteMu.Lock()
				_ = WriteFramedTCP(conn, p.cipher.Seal(PktProbePong, plain[:9]))
				p.tcpWriteMu.Unlock()
			}
		case PktProbePong:
			if len(plain) >= 9 {
				sentTs := int64(binary.BigEndian.Uint64(plain[1:9]))
				rtt := time.Now().UnixMilli() - sentTs
				if rtt < 0 {
					rtt = 0
				}
				p.promoteTCPConn(gen, conn, rtt)
			}
		case PktKeepalive:
			if len(plain) >= 8 {
				p.tcpWriteMu.Lock()
				_ = WriteFramedTCP(conn, p.cipher.Seal(PktKeepaliveAck, plain[:8]))
				p.tcpWriteMu.Unlock()
			}
		case PktKeepaliveAck:
			if len(plain) >= 8 {
				rtt := time.Now().UnixMilli() - int64(binary.BigEndian.Uint64(plain[:8]))
				if rtt >= 0 {
					p.mu.Lock()
					p.rttMs = rtt
					p.mu.Unlock()
				}
			}
		case PktData:
			p.handleDecryptedIPPacket(plain)
		}
	}
}

func (p *PeerSession) promoteTCPConn(gen uint64, conn net.Conn, rtt int64) {
	epStr := conn.RemoteAddr().String()
	p.mu.Lock()
	if p.raceGen != gen {
		p.mu.Unlock()
		_ = conn.Close()
		return
	}
	p.diag.TCPP2P = MethodDiag{Status: "ok", Detail: "TCP P2P 直连成功 (" + epStr + ")", RTTMs: rtt}
	if modePriority("tcp_p2p") > modePriority(p.activeMode) {
		if p.activeTCPConn != nil && p.activeTCPConn != conn {
			_ = p.activeTCPConn.Close()
		}
		p.activeMode = "tcp_p2p"
		p.activeTCPConn = conn
		p.activeEndpoint = epStr
		p.state = "connected"
		p.failReason = ""
		p.rttMs = rtt
		p.lastRxTime = time.Now()
		p.engine.AddLog("INFO", fmt.Sprintf("已通过 [TCP P2P直连] 连通 %s (%s) -> %s (RTT %dms)", p.info.DeviceName, p.info.VirtualIP, epStr, rtt))
	} else if p.activeMode == "tcp_p2p" && p.activeTCPConn != conn {
		_ = conn.Close()
	} else if p.activeMode != "tcp_p2p" {
		_ = conn.Close()
	}
	p.mu.Unlock()
	p.notifyRace()
}

// --- 6. WebRTC Direct (STUN-only, strictly zero TURN relay) ---

func (p *PeerSession) probeWebRTC(ctx context.Context, gen uint64) {
	isOfferer := p.engine.cfg.DeviceID < p.info.DeviceID
	if !isOfferer {
		select {
		case <-ctx.Done():
			return
		case <-time.After(13 * time.Second):
			if p.getDiagStatus("webrtc") == "probing" {
				p.setDiag(gen, "webrtc", MethodDiag{Status: "failed", Detail: "WebRTC 等待对端信令/ICE 直连超时"})
			}
			return
		}
	}

	pc, err := p.createWebRTCPC(gen)
	if err != nil {
		p.setDiag(gen, "webrtc", MethodDiag{Status: "failed", Detail: "WebRTC 初始化失败: " + err.Error()})
		return
	}

	ordered := false
	maxRetrans := uint16(0)
	dc, err := pc.CreateDataChannel("directmesh-tun", &webrtc.DataChannelInit{
		Ordered:        &ordered,
		MaxRetransmits: &maxRetrans,
	})
	if err != nil {
		p.setDiag(gen, "webrtc", MethodDiag{Status: "failed", Detail: "创建 DataChannel 失败: " + err.Error()})
		return
	}
	p.attachDataChannel(dc, gen)

	offer, err := pc.CreateOffer(nil)
	if err != nil {
		p.setDiag(gen, "webrtc", MethodDiag{Status: "failed", Detail: "创建 Offer 失败: " + err.Error()})
		return
	}
	if err := pc.SetLocalDescription(offer); err != nil {
		p.setDiag(gen, "webrtc", MethodDiag{Status: "failed", Detail: "设置 LocalDescription 失败: " + err.Error()})
		return
	}

	p.engine.SendSignal(map[string]any{
		"type":             "webrtc_signal",
		"target_device_id": p.info.DeviceID,
		"signal_type":      "offer",
		"sdp":              offer.SDP,
	})

	select {
	case <-ctx.Done():
	case <-time.After(13 * time.Second):
		if p.getDiagStatus("webrtc") == "probing" {
			p.setDiag(gen, "webrtc", MethodDiag{Status: "failed", Detail: "WebRTC ICE 直连超时（已禁用 TURN 中继）"})
		}
	}
}

func (p *PeerSession) createWebRTCPC(gen uint64) (*webrtc.PeerConnection, error) {
	urls := []string{"stun:" + p.engine.stunV4}
	if p.engine.stunV4Alt != "" {
		urls = append(urls, "stun:"+p.engine.stunV4Alt)
	}
	cfg := webrtc.Configuration{
		ICEServers:         []webrtc.ICEServer{{URLs: urls}},
		ICETransportPolicy: webrtc.ICETransportPolicyAll,
	}
	pc, err := webrtc.NewPeerConnection(cfg)
	if err != nil {
		return nil, err
	}

	p.mu.Lock()
	if p.raceGen != gen {
		p.mu.Unlock()
		_ = pc.Close()
		return nil, fmt.Errorf("stale race")
	}
	p.closeWebRTCLocked()
	p.pc = pc
	p.pendingICE = nil
	p.mu.Unlock()

	pc.OnICECandidate(func(c *webrtc.ICECandidate) {
		if c == nil || c.Typ == webrtc.ICECandidateTypeRelay {
			return
		}
		init := c.ToJSON()
		if strings.Contains(strings.ToLower(init.Candidate), " typ relay") {
			return
		}
		p.engine.SendSignal(map[string]any{
			"type":             "webrtc_signal",
			"target_device_id": p.info.DeviceID,
			"signal_type":      "ice",
			"candidate":        init,
		})
	})

	pc.OnICEConnectionStateChange(func(st webrtc.ICEConnectionState) {
		if st == webrtc.ICEConnectionStateFailed {
			p.setDiag(gen, "webrtc", MethodDiag{Status: "failed", Detail: "WebRTC ICE 直连失败"})
		} else if st == webrtc.ICEConnectionStateDisconnected || st == webrtc.ICEConnectionStateClosed {
			p.mu.Lock()
			isActive := p.activeMode == "webrtc" && p.raceGen == gen
			p.mu.Unlock()
			if isActive {
				p.engine.AddLog("WARN", fmt.Sprintf("与 %s 的 WebRTC 直连断开，将重新发起 6 路直连竞速", p.info.DeviceName))
				go p.StartDirectRace("WebRTC 断开重连")
			}
		}
	})

	pc.OnDataChannel(func(dc *webrtc.DataChannel) {
		if dc.Label() == "directmesh-tun" {
			p.attachDataChannel(dc, gen)
		}
	})

	return pc, nil
}

func (p *PeerSession) attachDataChannel(dc *webrtc.DataChannel, gen uint64) {
	p.mu.Lock()
	if p.raceGen != gen {
		p.mu.Unlock()
		_ = dc.Close()
		return
	}
	p.dc = dc
	p.mu.Unlock()

	dc.OnOpen(func() {
		p.mu.Lock()
		p.webrtcOpen = true
		now := time.Now().UnixMilli()
		p.webrtcPingTs = now
		p.mu.Unlock()

		ping := make([]byte, 9)
		ping[0] = PktKeepalive
		binary.BigEndian.PutUint64(ping[1:9], uint64(now))
		_ = dc.Send(ping)
	})

	dc.OnMessage(func(msg webrtc.DataChannelMessage) {
		data := msg.Data
		if len(data) < 1 {
			return
		}
		p.mu.Lock()
		p.lastRxTime = time.Now()
		p.mu.Unlock()

		switch data[0] {
		case PktData:
			if len(data) > 1 {
				p.handleDecryptedIPPacket(data[1:])
			}
		case PktKeepalive:
			if len(data) >= 9 {
				ack := make([]byte, 9)
				ack[0] = PktKeepaliveAck
				copy(ack[1:9], data[1:9])
				_ = dc.Send(ack)
				p.confirmWebRTCReady(gen, 0)
			}
		case PktKeepaliveAck:
			var rtt int64
			if len(data) >= 9 {
				rtt = time.Now().UnixMilli() - int64(binary.BigEndian.Uint64(data[1:9]))
				if rtt < 0 {
					rtt = 0
				}
			}
			p.confirmWebRTCReady(gen, rtt)
		}
	})
}

func (p *PeerSession) confirmWebRTCReady(gen uint64, rtt int64) {
	p.mu.Lock()
	if p.raceGen != gen {
		p.mu.Unlock()
		return
	}
	pc := p.pc
	endpoint := "WebRTC DataChannel (ICE直连)"
	if pc != nil && pc.SCTP() != nil && pc.SCTP().Transport() != nil && pc.SCTP().Transport().ICETransport() != nil {
		if pair, err := pc.SCTP().Transport().ICETransport().GetSelectedCandidatePair(); err == nil && pair != nil {
			if pair.Local.Typ == webrtc.ICECandidateTypeRelay || pair.Remote.Typ == webrtc.ICECandidateTypeRelay {
				p.diag.WebRTC = MethodDiag{Status: "failed", Detail: "检测到非直连中继候选，已拒绝"}
				p.closeWebRTCLocked()
				p.mu.Unlock()
				p.notifyRace()
				return
			}
			endpoint = fmt.Sprintf("%s:%d (%s)", pair.Remote.Address, pair.Remote.Port, pair.Remote.Typ.String())
		}
	}
	if rtt > 0 {
		p.diag.WebRTC.RTTMs = rtt
		if p.activeMode == "webrtc" {
			p.rttMs = rtt
		}
	}
	alreadyOk := p.diag.WebRTC.Status == "ok"
	p.diag.WebRTC.Status = "ok"
	p.diag.WebRTC.Detail = "WebRTC 直连成功 (" + endpoint + ")"
	if !alreadyOk && modePriority("webrtc") > modePriority(p.activeMode) {
		p.activeMode = "webrtc"
		p.activeEndpoint = endpoint
		p.state = "connected"
		p.failReason = ""
		p.rttMs = p.diag.WebRTC.RTTMs
		p.lastRxTime = time.Now()
		p.engine.AddLog("INFO", fmt.Sprintf("已通过 [WebRTC直连] 连通 %s (%s) -> %s", p.info.DeviceName, p.info.VirtualIP, endpoint))
	}
	p.mu.Unlock()
	if !alreadyOk {
		p.notifyRace()
	}
}

func (p *PeerSession) HandleWebRTCSignal(sigType, sdp string, rawCand json.RawMessage) {
	switch sigType {
	case "offer":
		p.mu.Lock()
		if p.state == "connected" && modePriority(p.activeMode) > modePriority("webrtc") {
			p.mu.Unlock()
			return
		}
		gen := p.raceGen
		p.mu.Unlock()

		pc, err := p.createWebRTCPC(gen)
		if err != nil {
			return
		}
		if err := pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeOffer, SDP: sdp}); err != nil {
			p.setDiag(gen, "webrtc", MethodDiag{Status: "failed", Detail: "设置远端 Offer 失败: " + err.Error()})
			return
		}
		p.flushPendingICE(pc)
		ans, err := pc.CreateAnswer(nil)
		if err != nil {
			p.setDiag(gen, "webrtc", MethodDiag{Status: "failed", Detail: "创建 Answer 失败: " + err.Error()})
			return
		}
		if err := pc.SetLocalDescription(ans); err != nil {
			return
		}
		p.engine.SendSignal(map[string]any{
			"type":             "webrtc_signal",
			"target_device_id": p.info.DeviceID,
			"signal_type":      "answer",
			"sdp":              ans.SDP,
		})

	case "answer":
		p.mu.RLock()
		pc := p.pc
		p.mu.RUnlock()
		if pc == nil {
			return
		}
		if err := pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: sdp}); err == nil {
			p.flushPendingICE(pc)
		}

	case "ice":
		var cand webrtc.ICECandidateInit
		if err := json.Unmarshal(rawCand, &cand); err != nil {
			return
		}
		if strings.Contains(strings.ToLower(cand.Candidate), " typ relay") {
			return
		}
		p.mu.Lock()
		pc := p.pc
		if pc == nil || pc.RemoteDescription() == nil {
			p.pendingICE = append(p.pendingICE, cand)
			p.mu.Unlock()
			return
		}
		p.mu.Unlock()
		_ = pc.AddICECandidate(cand)
	}
}

func (p *PeerSession) flushPendingICE(pc *webrtc.PeerConnection) {
	p.mu.Lock()
	pending := p.pendingICE
	p.pendingICE = nil
	p.mu.Unlock()
	for _, c := range pending {
		_ = pc.AddICECandidate(c)
	}
}

func (p *PeerSession) closeWebRTCLocked() {
	if p.dc != nil {
		_ = p.dc.Close()
		p.dc = nil
	}
	if p.pc != nil {
		_ = p.pc.Close()
		p.pc = nil
	}
	p.webrtcOpen = false
	p.pendingICE = nil
}

func (p *PeerSession) closeAuxTransportsLocked(keepMode string) {
	if keepMode != "webrtc" {
		p.closeWebRTCLocked()
	}
	if keepMode != "tcp_p2p" && p.activeTCPConn != nil {
		_ = p.activeTCPConn.Close()
		p.activeTCPConn = nil
	}
	if keepMode != "sym_nat" && p.activeSymConn != nil {
		_ = p.activeSymConn.Close()
		p.activeSymConn = nil
	}
}

// --- Shared UDP / Packet Helpers ---

func (p *PeerSession) buildProbePing(pathTag byte) []byte {
	payload := make([]byte, 9)
	payload[0] = pathTag
	binary.BigEndian.PutUint64(payload[1:9], uint64(time.Now().UnixMilli()))
	return p.cipher.Seal(PktProbePing, payload)
}

func (p *PeerSession) collectIPv4Targets() []*net.UDPAddr {
	p.mu.RLock()
	ep := p.info.Endpoints
	p.mu.RUnlock()
	var list []*net.UDPAddr
	seen := make(map[string]bool)
	add := func(s string) {
		s = strings.TrimSpace(s)
		if s == "" || seen[s] {
			return
		}
		if a, err := net.ResolveUDPAddr("udp4", s); err == nil {
			seen[s] = true
			list = append(list, a)
		}
	}
	add(ep.IPv4Public)
	for _, loc := range ep.IPv4Local {
		add(loc)
	}
	return list
}

func (p *PeerSession) mergeEndpoints(ep Endpoints) {
	p.mu.Lock()
	if ep.IPv4Public != "" {
		p.info.Endpoints.IPv4Public = ep.IPv4Public
	}
	if len(ep.IPv4Local) > 0 {
		p.info.Endpoints.IPv4Local = ep.IPv4Local
	}
	if len(ep.IPv6Endpoints) > 0 {
		p.info.Endpoints.IPv6Endpoints = ep.IPv6Endpoints
	}
	if ep.UPnPEndpoint != "" {
		p.info.Endpoints.UPnPEndpoint = ep.UPnPEndpoint
	}
	if ep.NATType != "" {
		p.info.Endpoints.NATType = ep.NATType
		p.info.Endpoints.NATPortDelta = ep.NATPortDelta
	}
	if ep.TCPPublic != "" {
		p.info.Endpoints.TCPPublic = ep.TCPPublic
	}
	if len(ep.TCPLocal) > 0 {
		p.info.Endpoints.TCPLocal = ep.TCPLocal
	}
	p.mu.Unlock()
}

func (p *PeerSession) OnPunchSync(ep Endpoints) {
	p.mergeEndpoints(ep)
	if p.engine.udp4 == nil {
		return
	}
	targets := p.collectIPv4Targets()
	pkt := p.buildProbePing(PathTagUDPP2P)
	for i := 0; i < 3; i++ {
		for _, t := range targets {
			_, _ = p.engine.udp4.WriteToUDP(pkt, t)
		}
		time.Sleep(40 * time.Millisecond)
	}
}

func (p *PeerSession) OnUDPPacket(pktType byte, plain []byte, from *net.UDPAddr, isIPv6 bool) {
	p.mu.Lock()
	p.lastRxTime = time.Now()
	gen := p.raceGen
	p.mu.Unlock()

	switch pktType {
	case PktProbePing:
		if len(plain) < 9 {
			return
		}
		tag := plain[0]
		pong := p.cipher.Seal(PktProbePong, plain[:9])
		if isIPv6 && p.engine.udp6 != nil {
			_, _ = p.engine.udp6.WriteToUDP(pong, from)
		} else if !isIPv6 && p.engine.udp4 != nil {
			_, _ = p.engine.udp4.WriteToUDP(pong, from)
		}
		targetMode := tagToMode(tag, isIPv6)
		p.mu.RLock()
		curMode := p.activeMode
		curAddr := ""
		if p.activeUDPAddr != nil {
			curAddr = p.activeUDPAddr.String()
		}
		p.mu.RUnlock()
		if modePriority(targetMode) > modePriority(curMode) || (targetMode == curMode && curAddr != from.String()) {
			rev := p.buildProbePing(tag)
			if isIPv6 && p.engine.udp6 != nil {
				_, _ = p.engine.udp6.WriteToUDP(rev, from)
			} else if !isIPv6 && p.engine.udp4 != nil {
				_, _ = p.engine.udp4.WriteToUDP(rev, from)
			}
		}

	case PktProbePong:
		if len(plain) < 9 {
			return
		}
		tag := plain[0]
		sentTs := int64(binary.BigEndian.Uint64(plain[1:9]))
		rtt := time.Now().UnixMilli() - sentTs
		if rtt < 0 {
			rtt = 0
		}
		mode := tagToMode(tag, isIPv6)
		epStr := from.String()

		p.mu.Lock()
		switch mode {
		case "ipv6":
			p.diag.IPv6 = MethodDiag{Status: "ok", Detail: "IPv6 直连成功 (" + epStr + ")", RTTMs: rtt}
		case "upnp":
			p.diag.UPnP = MethodDiag{Status: "ok", Detail: "UPnP/NAT-PMP 映射直连成功 (" + epStr + ")", RTTMs: rtt}
		case "sym_nat":
			p.diag.SymNAT = MethodDiag{Status: "ok", Detail: "对称 NAT 预测/生日打洞成功 (" + epStr + ")", RTTMs: rtt}
		default:
			p.diag.UDPP2P = MethodDiag{Status: "ok", Detail: "UDP P2P 打洞成功 (" + epStr + ")", RTTMs: rtt}
		}

		promoted := false
		if modePriority(mode) > modePriority(p.activeMode) {
			p.activeMode = mode
			p.activeUDPAddr = cloneUDPAddr(from)
			p.activeEndpoint = epStr
			p.state = "connected"
			p.failReason = ""
			p.rttMs = rtt
			promoted = true
			p.engine.AddLog("INFO", fmt.Sprintf("已通过 [%s] 连通 %s (%s) -> %s (RTT %dms)", modeLabel(mode), p.info.DeviceName, p.info.VirtualIP, epStr, rtt))
		} else if p.activeMode == mode {
			p.activeUDPAddr = cloneUDPAddr(from)
			p.activeEndpoint = epStr
			p.rttMs = rtt
		}
		p.mu.Unlock()
		if promoted || p.raceGen == gen {
			p.notifyRace()
		}

	case PktKeepalive:
		if len(plain) >= 8 {
			ack := p.cipher.Seal(PktKeepaliveAck, plain[:8])
			if isIPv6 && p.engine.udp6 != nil {
				_, _ = p.engine.udp6.WriteToUDP(ack, from)
			} else if !isIPv6 && p.engine.udp4 != nil {
				_, _ = p.engine.udp4.WriteToUDP(ack, from)
			}
			// Self-heal symmetric link state upon receiving authenticated keepalive
			p.adoptAuthenticatedUDPLink(from, isIPv6)
		}

	case PktKeepaliveAck:
		if len(plain) >= 8 {
			rtt := time.Now().UnixMilli() - int64(binary.BigEndian.Uint64(plain[:8]))
			if rtt >= 0 {
				p.mu.Lock()
				p.rttMs = rtt
				p.mu.Unlock()
			}
		}

	case PktData:
		// Self-heal symmetric link state upon receiving authenticated data packet
		p.adoptAuthenticatedUDPLink(from, isIPv6)
		p.handleDecryptedIPPacket(plain)
	}
}

// adoptAuthenticatedUDPLink ensures symmetric connectivity: if the peer has already established
// a direct link and sends us AEAD-authenticated Keepalive/Data packets, immediately promote or
// refresh our return path to that verified direct endpoint so return traffic is never dropped.
func (p *PeerSession) adoptAuthenticatedUDPLink(from *net.UDPAddr, isIPv6 bool) {
	inMode := "udp_p2p"
	if isIPv6 {
		inMode = "ipv6"
	}
	epStr := from.String()
	notify := false

	p.mu.Lock()
	if p.state != "connected" || modePriority(inMode) > modePriority(p.activeMode) {
		p.activeMode = inMode
		p.activeUDPAddr = cloneUDPAddr(from)
		p.activeEndpoint = epStr
		p.state = "connected"
		p.failReason = ""
		if isIPv6 {
			p.diag.IPv6 = MethodDiag{Status: "ok", Detail: "IPv6 直连成功 (" + epStr + ")", RTTMs: p.rttMs}
		} else {
			p.diag.UDPP2P = MethodDiag{Status: "ok", Detail: "UDP P2P 直连成功 (" + epStr + ")", RTTMs: p.rttMs}
		}
		notify = true
		p.engine.AddLog("INFO", fmt.Sprintf("收到对端加密流量，已自动同步 [%s] 双向链路 %s (%s) -> %s", modeLabel(inMode), p.info.DeviceName, p.info.VirtualIP, epStr))
	} else if (isIPv6 && p.activeMode == "ipv6") || (!isIPv6 && (p.activeMode == "udp_p2p" || p.activeMode == "upnp" || p.activeMode == "sym_nat")) {
		p.activeUDPAddr = cloneUDPAddr(from)
		p.activeEndpoint = epStr
	}
	p.mu.Unlock()

	if notify {
		p.notifyRace()
	}
}

func tagToMode(tag byte, isIPv6 bool) string {
	if isIPv6 || tag == PathTagIPv6 {
		return "ipv6"
	}
	switch tag {
	case PathTagUPnP:
		return "upnp"
	case PathTagSymNAT:
		return "sym_nat"
	default:
		return "udp_p2p"
	}
}

func modeLabel(mode string) string {
	switch mode {
	case "ipv6":
		return "1. IPv6直连"
	case "upnp":
		return "2. UPnP/NAT-PMP直连"
	case "udp_p2p":
		return "3. UDP P2P直连"
	case "sym_nat":
		return "4. 对称NAT预测/生日打洞"
	case "tcp_p2p":
		return "5. TCP P2P直连"
	case "webrtc":
		return "6. WebRTC直连"
	default:
		return mode
	}
}

func (p *PeerSession) handleDecryptedIPPacket(ipPkt []byte) {
	if len(ipPkt) < 20 || (ipPkt[0]>>4) != 4 {
		return
	}
	srcIP := net.IPv4(ipPkt[12], ipPkt[13], ipPkt[14], ipPkt[15]).String()
	p.mu.Lock()
	if srcIP != p.info.VirtualIP {
		p.mu.Unlock()
		return
	}
	p.rxBytes += uint64(len(ipPkt))
	p.mu.Unlock()
	p.engine.WriteToTUN(ipPkt)
}

// SendIPPacket sends an outbound IPv4 packet ONLY over an active direct link. Never relays!
func (p *PeerSession) SendIPPacket(ipPkt []byte) {
	p.mu.RLock()
	if p.state != "connected" {
		p.mu.RUnlock()
		return
	}
	mode := p.activeMode
	addr := p.activeUDPAddr
	symConn := p.activeSymConn
	tcpConn := p.activeTCPConn
	dc := p.dc
	p.mu.RUnlock()

	var err error
	switch mode {
	case "ipv6":
		if p.engine.udp6 != nil && addr != nil {
			_, err = p.engine.udp6.WriteToUDP(p.cipher.Seal(PktData, ipPkt), addr)
		}
	case "upnp", "udp_p2p":
		if p.engine.udp4 != nil && addr != nil {
			_, err = p.engine.udp4.WriteToUDP(p.cipher.Seal(PktData, ipPkt), addr)
		}
	case "sym_nat":
		sock := symConn
		if sock == nil {
			sock = p.engine.udp4
		}
		if sock != nil && addr != nil {
			_, err = sock.WriteToUDP(p.cipher.Seal(PktData, ipPkt), addr)
		}
	case "tcp_p2p":
		if tcpConn != nil {
			p.tcpWriteMu.Lock()
			err = WriteFramedTCP(tcpConn, p.cipher.Seal(PktData, ipPkt))
			p.tcpWriteMu.Unlock()
		}
	case "webrtc":
		if dc != nil && dc.ReadyState() == webrtc.DataChannelStateOpen {
			wire := make([]byte, 1+len(ipPkt))
			wire[0] = PktData
			copy(wire[1:], ipPkt)
			err = dc.Send(wire)
		}
	default:
		return
	}
	if err == nil {
		p.mu.Lock()
		p.txBytes += uint64(len(ipPkt))
		p.mu.Unlock()
	}
}

func (p *PeerSession) SendKeepaliveIfConnected() {
	p.mu.RLock()
	state := p.state
	mode := p.activeMode
	addr := p.activeUDPAddr
	symConn := p.activeSymConn
	tcpConn := p.activeTCPConn
	dc := p.dc
	lastRx := p.lastRxTime
	peerName := p.info.DeviceName
	p.mu.RUnlock()

	if state != "connected" {
		return
	}
	if !lastRx.IsZero() && time.Since(lastRx) > 20*time.Second {
		p.engine.AddLog("WARN", fmt.Sprintf("节点 %s 直连保活超时（20s 无响应），重新发起 6 路直连竞速", peerName))
		go p.StartDirectRace("保活超时重连")
		return
	}

	ts := make([]byte, 8)
	binary.BigEndian.PutUint64(ts, uint64(time.Now().UnixMilli()))
	switch mode {
	case "ipv6":
		if p.engine.udp6 != nil && addr != nil {
			_, _ = p.engine.udp6.WriteToUDP(p.cipher.Seal(PktKeepalive, ts), addr)
		}
	case "upnp", "udp_p2p":
		if p.engine.udp4 != nil && addr != nil {
			_, _ = p.engine.udp4.WriteToUDP(p.cipher.Seal(PktKeepalive, ts), addr)
		}
	case "sym_nat":
		sock := symConn
		if sock == nil {
			sock = p.engine.udp4
		}
		if sock != nil && addr != nil {
			_, _ = sock.WriteToUDP(p.cipher.Seal(PktKeepalive, ts), addr)
		}
	case "tcp_p2p":
		if tcpConn != nil {
			p.tcpWriteMu.Lock()
			_ = WriteFramedTCP(tcpConn, p.cipher.Seal(PktKeepalive, ts))
			p.tcpWriteMu.Unlock()
		}
	case "webrtc":
		if dc != nil && dc.ReadyState() == webrtc.DataChannelStateOpen {
			wire := make([]byte, 9)
			wire[0] = PktKeepalive
			copy(wire[1:], ts)
			_ = dc.Send(wire)
		}
	}
}

func (p *PeerSession) getDiagStatus(method string) string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	switch method {
	case "ipv6":
		return p.diag.IPv6.Status
	case "upnp":
		return p.diag.UPnP.Status
	case "udp_p2p":
		return p.diag.UDPP2P.Status
	case "sym_nat":
		return p.diag.SymNAT.Status
	case "tcp_p2p":
		return p.diag.TCPP2P.Status
	case "webrtc":
		return p.diag.WebRTC.Status
	default:
		return "idle"
	}
}

func (p *PeerSession) setDiag(gen uint64, method string, d MethodDiag) {
	p.mu.Lock()
	if p.raceGen != gen {
		p.mu.Unlock()
		return
	}
	switch method {
	case "ipv6":
		p.diag.IPv6 = d
	case "upnp":
		p.diag.UPnP = d
	case "udp_p2p":
		p.diag.UDPP2P = d
	case "sym_nat":
		p.diag.SymNAT = d
	case "tcp_p2p":
		p.diag.TCPP2P = d
	case "webrtc":
		p.diag.WebRTC = d
	}
	p.mu.Unlock()
	p.notifyRace()
}

func isTerminalFail(st string) bool {
	return st == "failed" || st == "skipped"
}

func (p *PeerSession) higherMethodsDoneLocked(activeMode string) bool {
	prio := modePriority(activeMode)
	checks := []struct {
		mode string
		st   string
	}{
		{"ipv6", p.diag.IPv6.Status},
		{"upnp", p.diag.UPnP.Status},
		{"udp_p2p", p.diag.UDPP2P.Status},
		{"sym_nat", p.diag.SymNAT.Status},
		{"tcp_p2p", p.diag.TCPP2P.Status},
	}
	for _, c := range checks {
		if modePriority(c.mode) > prio && !isTerminalFail(c.st) {
			return false
		}
	}
	return true
}

func (p *PeerSession) arbitrateRace(ctx context.Context, cancel context.CancelFunc, gen uint64) {
	defer cancel()
	overall := time.NewTimer(14 * time.Second)
	defer overall.Stop()

	var graceTimer *time.Timer
	var graceCh <-chan time.Time
	defer func() {
		if graceTimer != nil {
			graceTimer.Stop()
		}
	}()

	for {
		select {
		case <-ctx.Done():
			return

		case <-p.raceNotify:
			p.mu.Lock()
			if p.raceGen != gen {
				p.mu.Unlock()
				return
			}
			mode := p.activeMode
			if mode != "" {
				if p.higherMethodsDoneLocked(mode) {
					p.closeAuxTransportsLocked(mode)
					p.mu.Unlock()
					return
				}
				if graceTimer == nil {
					graceTimer = time.NewTimer(2500 * time.Millisecond)
					graceCh = graceTimer.C
				}
				p.mu.Unlock()
				continue
			}

			// All 6 methods failed/skipped -> declare FAILED immediately!
			if isTerminalFail(p.diag.IPv6.Status) &&
				isTerminalFail(p.diag.UPnP.Status) &&
				isTerminalFail(p.diag.UDPP2P.Status) &&
				isTerminalFail(p.diag.SymNAT.Status) &&
				isTerminalFail(p.diag.TCPP2P.Status) &&
				isTerminalFail(p.diag.WebRTC.Status) {
				p.declareFailedLocked()
				p.mu.Unlock()
				return
			}
			p.mu.Unlock()

		case <-graceCh:
			p.mu.Lock()
			if p.raceGen == gen && p.activeMode != "" {
				p.closeAuxTransportsLocked(p.activeMode)
			}
			p.mu.Unlock()
			return

		case <-overall.C:
			p.mu.Lock()
			if p.raceGen != gen {
				p.mu.Unlock()
				return
			}
			if p.activeMode != "" {
				p.closeAuxTransportsLocked(p.activeMode)
				p.mu.Unlock()
				return
			}
			if p.diag.IPv6.Status == "probing" {
				p.diag.IPv6 = MethodDiag{Status: "failed", Detail: "IPv6 探测超时"}
			}
			if p.diag.UPnP.Status == "probing" {
				p.diag.UPnP = MethodDiag{Status: "failed", Detail: "UPnP/NAT-PMP 直连超时"}
			}
			if p.diag.UDPP2P.Status == "probing" {
				p.diag.UDPP2P = MethodDiag{Status: "failed", Detail: "UDP P2P 打洞超时"}
			}
			if p.diag.SymNAT.Status == "probing" {
				p.diag.SymNAT = MethodDiag{Status: "failed", Detail: "对称 NAT 预测/生日攻击超时"}
			}
			if p.diag.TCPP2P.Status == "probing" {
				p.diag.TCPP2P = MethodDiag{Status: "failed", Detail: "TCP P2P 打洞超时"}
			}
			if p.diag.WebRTC.Status == "probing" {
				p.diag.WebRTC = MethodDiag{Status: "failed", Detail: "WebRTC ICE 直连超时"}
			}
			p.declareFailedLocked()
			p.mu.Unlock()
			return
		}
	}
}

func (p *PeerSession) declareFailedLocked() {
	p.closeAuxTransportsLocked("")
	p.state = "failed"
	p.activeMode = ""
	p.activeUDPAddr = nil
	p.activeEndpoint = ""
	p.failReason = fmt.Sprintf("6路直连均失败（已禁用中继）| IPv6: %s | UPnP: %s | UDP P2P: %s | 对称NAT: %s | TCP P2P: %s | WebRTC: %s",
		p.diag.IPv6.Detail, p.diag.UPnP.Detail, p.diag.UDPP2P.Detail, p.diag.SymNAT.Detail, p.diag.TCPP2P.Detail, p.diag.WebRTC.Detail)
	p.engine.AddLog("ERROR", fmt.Sprintf("节点 %s (%s) 宣告连接失败：%s", p.info.DeviceName, p.info.VirtualIP, p.failReason))
}

func cloneUDPAddr(a *net.UDPAddr) *net.UDPAddr {
	if a == nil {
		return nil
	}
	ip := make(net.IP, len(a.IP))
	copy(ip, a.IP)
	return &net.UDPAddr{IP: ip, Port: a.Port, Zone: a.Zone}
}
