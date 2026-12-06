package main

import (
	"encoding/json"
	"log"
	"net/http"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

type Endpoints struct {
	IPv6Endpoints []string `json:"ipv6_endpoints"`
	UPnPEndpoint  string   `json:"upnp_endpoint"`
	IPv4Public    string   `json:"ipv4_public"`
	IPv4Local     []string `json:"ipv4_local"`
	NATType       string   `json:"nat_type"`       // cone, symmetric, unknown
	NATPortDelta  int      `json:"nat_port_delta"` // port2 - port1 across dual STUN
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
	LastSeen   time.Time `json:"last_seen"`
}

type ClientConn struct {
	DeviceID  string
	UserID    string
	Conn      *websocket.Conn
	SendCh    chan []byte
	Endpoints Endpoints
	mu        sync.RWMutex
	closed    bool
}

func (c *ClientConn) SendJSON(v any) {
	raw, err := json.Marshal(v)
	if err != nil {
		return
	}
	c.mu.RLock()
	if c.closed {
		c.mu.RUnlock()
		return
	}
	select {
	case c.SendCh <- raw:
	default:
		log.Printf("[WS] drop message to slow client %s", c.DeviceID)
	}
	c.mu.RUnlock()
}

func (c *ClientConn) Close() {
	c.mu.Lock()
	if !c.closed {
		c.closed = true
		close(c.SendCh)
		_ = c.Conn.Close()
	}
	c.mu.Unlock()
}

type Hub struct {
	mu           sync.RWMutex
	clients      map[string]*ClientConn // device_id -> live conn
	store        *Store
	stunV4       string
	stunV4Alt    string
	stunV6       string
	tcpReflector string
}

func NewHub(store *Store, stunV4, stunV4Alt, stunV6, tcpReflector string) *Hub {
	return &Hub{
		clients:      make(map[string]*ClientConn),
		store:        store,
		stunV4:       stunV4,
		stunV4Alt:    stunV4Alt,
		stunV6:       stunV6,
		tcpReflector: tcpReflector,
	}
}

var wsUpgrader = websocket.Upgrader{
	CheckOrigin: func(r *http.Request) bool { return true },
}

func (h *Hub) HandleWS(w http.ResponseWriter, r *http.Request) {
	token := r.URL.Query().Get("token")
	deviceID, err := normalizeDeviceID(r.URL.Query().Get("device_id"))
	if err != nil {
		http.Error(w, "invalid device_id", http.StatusBadRequest)
		return
	}
	sess, ok := h.store.ValidateToken(token)
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	dev, ok := h.store.GetDevice(deviceID)
	if !ok || dev.UserID != sess.UserID {
		http.Error(w, "device not bound to user", http.StatusForbidden)
		return
	}

	conn, err := wsUpgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}

	client := &ClientConn{
		DeviceID: deviceID,
		UserID:   sess.UserID,
		Conn:     conn,
		SendCh:   make(chan []byte, 128),
	}

	h.mu.Lock()
	if old, exists := h.clients[deviceID]; exists {
		old.Close()
	}
	h.clients[deviceID] = client
	h.mu.Unlock()

	h.store.TouchDevice(deviceID)
	log.Printf("[WS] connected user=%s device=%s (%s) vip=%s", sess.Username, dev.DeviceName, deviceID[:8], dev.VirtualIP)

	// Writer goroutine
	go func() {
		ticker := time.NewTicker(25 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case msg, ok := <-client.SendCh:
				if !ok {
					return
				}
				_ = conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
				if err := conn.WriteMessage(websocket.TextMessage, msg); err != nil {
					client.Close()
					return
				}
			case <-ticker.C:
				_ = conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
				if err := conn.WriteMessage(websocket.PingMessage, nil); err != nil {
					client.Close()
					return
				}
			}
		}
	}()

	// Send welcome + initial peers
	client.SendJSON(map[string]any{
		"type":          "welcome",
		"device":        dev,
		"stun_server":   h.stunV4,
		"stun_server2":  h.stunV4Alt,
		"stun_ipv6":     h.stunV6,
		"tcp_reflector": h.tcpReflector,
		"peers":         h.buildPeerList(sess.UserID, deviceID),
	})
	h.broadcastPeers(sess.UserID)

	// Reader loop
	conn.SetReadLimit(64 * 1024)
	_ = conn.SetReadDeadline(time.Now().Add(70 * time.Second))
	conn.SetPongHandler(func(string) error {
		_ = conn.SetReadDeadline(time.Now().Add(70 * time.Second))
		return nil
	})

	for {
		_, raw, err := conn.ReadMessage()
		if err != nil {
			break
		}
		_ = conn.SetReadDeadline(time.Now().Add(70 * time.Second))
		h.handleMessage(client, raw)
	}

	// Disconnect cleanup
	h.mu.Lock()
	if h.clients[deviceID] == client {
		delete(h.clients, deviceID)
	}
	h.mu.Unlock()
	client.Close()
	h.store.TouchDevice(deviceID)
	log.Printf("[WS] disconnected device=%s (%s)", dev.DeviceName, deviceID[:8])
	h.broadcastPeers(sess.UserID)
}

func (h *Hub) handleMessage(c *ClientConn, raw []byte) {
	var base map[string]any
	if err := json.Unmarshal(raw, &base); err != nil {
		return
	}
	msgType, _ := base["type"].(string)
	switch msgType {
	case "ping":
		c.SendJSON(map[string]any{"type": "pong", "ts": time.Now().UnixMilli()})

	case "update_endpoints":
		var ep Endpoints
		_ = json.Unmarshal(raw, &ep)
		c.mu.Lock()
		c.Endpoints = ep
		c.mu.Unlock()
		h.broadcastPeers(c.UserID)

	case "punch_request", "sym_punch_request", "tcp_punch_request":
		targetID, _ := base["target_device_id"].(string)
		targetID, err := normalizeDeviceID(targetID)
		if err != nil {
			return
		}
		h.mu.RLock()
		target, ok := h.clients[targetID]
		h.mu.RUnlock()
		if !ok || target.UserID != c.UserID {
			return
		}
		c.mu.RLock()
		fromEP := c.Endpoints
		c.mu.RUnlock()
		target.mu.RLock()
		targetEP := target.Endpoints
		target.mu.RUnlock()

		syncType := "punch_sync"
		if msgType == "sym_punch_request" {
			syncType = "sym_punch_sync"
		} else if msgType == "tcp_punch_request" {
			syncType = "tcp_punch_sync"
		}

		// Notify both sides simultaneously to start hole punching / simultaneous open
		target.SendJSON(map[string]any{
			"type":           syncType,
			"from_device_id": c.DeviceID,
			"peer_endpoints": fromEP,
			"delay_ms":       120,
		})
		c.SendJSON(map[string]any{
			"type":           syncType,
			"from_device_id": target.DeviceID,
			"peer_endpoints": targetEP,
			"delay_ms":       120,
		})

	case "webrtc_signal":
		targetID, _ := base["target_device_id"].(string)
		targetID, err := normalizeDeviceID(targetID)
		if err != nil {
			return
		}
		h.mu.RLock()
		target, ok := h.clients[targetID]
		h.mu.RUnlock()
		if !ok || target.UserID != c.UserID {
			return
		}
		// Forward ONLY signaling SDP/ICE (never data packets!)
		fwd := map[string]any{
			"type":           "webrtc_signal",
			"from_device_id": c.DeviceID,
			"signal_type":    base["signal_type"],
		}
		if sdp, ok := base["sdp"]; ok {
			fwd["sdp"] = sdp
		}
		if cand, ok := base["candidate"]; ok {
			fwd["candidate"] = cand
		}
		target.SendJSON(fwd)
	}
}

func (h *Hub) buildPeerList(userID, excludeDeviceID string) []PeerInfo {
	devices := h.store.ListUserDevices(userID)
	h.mu.RLock()
	defer h.mu.RUnlock()
	peers := make([]PeerInfo, 0, len(devices))
	for _, d := range devices {
		if d.DeviceID == excludeDeviceID {
			continue
		}
		pi := PeerInfo{
			DeviceID:   d.DeviceID,
			DeviceName: d.DeviceName,
			Platform:   d.Platform,
			PublicKey:  d.PublicKey,
			VirtualIP:  d.VirtualIP,
			LastSeen:   d.LastSeen,
		}
		if live, ok := h.clients[d.DeviceID]; ok {
			pi.Online = true
			live.mu.RLock()
			pi.Endpoints = live.Endpoints
			live.mu.RUnlock()
		}
		peers = append(peers, pi)
	}
	return peers
}

func (h *Hub) broadcastPeers(userID string) {
	h.mu.RLock()
	var targets []*ClientConn
	for _, c := range h.clients {
		if c.UserID == userID {
			targets = append(targets, c)
		}
	}
	h.mu.RUnlock()

	for _, c := range targets {
		c.SendJSON(map[string]any{
			"type":  "peer_update",
			"peers": h.buildPeerList(userID, c.DeviceID),
		})
	}
}

func (h *Hub) OnlineMap() map[string]bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	m := make(map[string]bool, len(h.clients))
	for id := range h.clients {
		m[id] = true
	}
	return m
}

func (h *Hub) DisconnectDevice(deviceID string) {
	h.mu.Lock()
	c, ok := h.clients[deviceID]
	if ok {
		delete(h.clients, deviceID)
	}
	h.mu.Unlock()
	if ok {
		c.Close()
		h.broadcastPeers(c.UserID)
	}
}
