package main

import (
	"embed"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"strings"
)

//go:embed web/index.html
var webFS embed.FS

func main() {
	httpPort := flag.Int("http-port", 60100, "TCP port for HTTP API and WebSocket signaling")
	stunPort := flag.Int("stun-port", 60101, "Primary UDP port for RFC 5389 STUN server (IPv4 + IPv6)")
	stunPort2 := flag.Int("stun-port2", 60102, "Secondary UDP port for Symmetric NAT port-delta detection")
	tcpReflectPort := flag.Int("tcp-reflect-port", 60103, "TCP port for TCP P2P endpoint reflection")
	publicIPv4 := flag.String("public-ipv4", os.Getenv("DIRECTMESH_PUBLIC_IPV4"), "Server public IPv4 address (or set DIRECTMESH_PUBLIC_IPV4)")
	publicIPv6 := flag.String("public-ipv6", os.Getenv("DIRECTMESH_PUBLIC_IPV6"), "Server public IPv6 address (or set DIRECTMESH_PUBLIC_IPV6, optional)")
	dataPath := flag.String("data", "/var/lib/directmesh/store.json", "Path to persistent JSON store")
	flag.Parse()

	if strings.TrimSpace(*publicIPv4) == "" {
		log.Fatalf("missing required -public-ipv4 flag (or DIRECTMESH_PUBLIC_IPV4 env var)")
	}

	store, err := NewStore(*dataPath)
	if err != nil {
		log.Fatalf("init store failed: %v", err)
	}

	if err := StartSTUNServer(*stunPort); err != nil {
		log.Fatalf("start primary STUN server failed: %v", err)
	}
	if err := StartSTUNServer(*stunPort2); err != nil {
		log.Fatalf("start secondary STUN server failed: %v", err)
	}
	if err := StartTCPReflector(*tcpReflectPort); err != nil {
		log.Fatalf("start TCP reflector failed: %v", err)
	}

	stunV4 := fmt.Sprintf("%s:%d", *publicIPv4, *stunPort)
	stunV4Alt := fmt.Sprintf("%s:%d", *publicIPv4, *stunPort2)
	tcpRef := fmt.Sprintf("%s:%d", *publicIPv4, *tcpReflectPort)
	stunV6 := ""
	if *publicIPv6 != "" {
		stunV6 = fmt.Sprintf("[%s]:%d", *publicIPv6, *stunPort)
	}
	hub := NewHub(store, stunV4, stunV4Alt, stunV6, tcpRef)

	mux := http.NewServeMux()

	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		html, err := webFS.ReadFile("web/index.html")
		if err != nil {
			http.Error(w, "missing ui", 500)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(html)
	})

	mux.HandleFunc("/api/health", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{
			"status":        "ok",
			"service":       "DirectMesh Control & STUN Server",
			"ipv4":          *publicIPv4,
			"ipv6":          *publicIPv6,
			"http_port":     *httpPort,
			"stun_port":     *stunPort,
			"stun_port2":    *stunPort2,
			"tcp_reflect":   *tcpReflectPort,
			"stun_server":   stunV4,
			"stun_server2":  stunV4Alt,
			"stun_ipv6":     stunV6,
			"tcp_reflector": tcpRef,
			"subnet":        "10.1.16.0/24",
			"ip_range":      "10.1.16.1 - 10.1.16.254",
			"relay":         false,
		})
	})

	mux.HandleFunc("/api/register", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeError(w, 405, "method not allowed")
			return
		}
		var req struct {
			Username string `json:"username"`
			Password string `json:"password"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeError(w, 400, "无效的 JSON 请求")
			return
		}
		user, sess, err := store.Register(req.Username, req.Password)
		if err != nil {
			writeError(w, 400, err.Error())
			return
		}
		writeJSON(w, 201, map[string]any{
			"token": sess.Token,
			"user": map[string]any{
				"id":       user.ID,
				"username": user.Username,
			},
		})
	})

	mux.HandleFunc("/api/login", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeError(w, 405, "method not allowed")
			return
		}
		var req struct {
			Username string `json:"username"`
			Password string `json:"password"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeError(w, 400, "无效的 JSON 请求")
			return
		}
		user, sess, err := store.Login(req.Username, req.Password)
		if err != nil {
			writeError(w, 401, err.Error())
			return
		}
		writeJSON(w, 200, map[string]any{
			"token": sess.Token,
			"user": map[string]any{
				"id":       user.ID,
				"username": user.Username,
			},
		})
	})

	mux.HandleFunc("/api/device/bind", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeError(w, 405, "method not allowed")
			return
		}
		sess, ok := authRequest(r, store)
		if !ok {
			writeError(w, 401, "未登录或 Token 已过期")
			return
		}
		var req struct {
			DeviceID   string `json:"device_id"`
			DeviceName string `json:"device_name"`
			Platform   string `json:"platform"`
			PublicKey  string `json:"public_key"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeError(w, 400, "无效的 JSON 请求")
			return
		}
		dev, err := store.BindDevice(sess, req.DeviceID, req.DeviceName, req.Platform, req.PublicKey)
		if err != nil {
			writeError(w, 400, err.Error())
			return
		}
		hub.broadcastPeers(sess.UserID)
		writeJSON(w, 200, map[string]any{
			"device":        dev,
			"stun_server":   stunV4,
			"stun_server2":  stunV4Alt,
			"stun_ipv6":     stunV6,
			"tcp_reflector": tcpRef,
		})
	})

	mux.HandleFunc("/api/devices", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writeError(w, 405, "method not allowed")
			return
		}
		sess, ok := authRequest(r, store)
		if !ok {
			writeError(w, 401, "未登录或 Token 已过期")
			return
		}
		devices := store.ListUserDevices(sess.UserID)
		online := hub.OnlineMap()
		type outDev struct {
			*Device
			Online bool `json:"online"`
		}
		res := make([]outDev, 0, len(devices))
		for _, d := range devices {
			res = append(res, outDev{Device: d, Online: online[d.DeviceID]})
		}
		writeJSON(w, 200, map[string]any{"devices": res})
	})

	mux.HandleFunc("/api/devices/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodDelete {
			writeError(w, 405, "method not allowed")
			return
		}
		sess, ok := authRequest(r, store)
		if !ok {
			writeError(w, 401, "未登录或 Token 已过期")
			return
		}
		devID := strings.TrimPrefix(r.URL.Path, "/api/devices/")
		if err := store.DeleteDevice(sess.UserID, devID); err != nil {
			writeError(w, 400, err.Error())
			return
		}
		cleanID, _ := normalizeDeviceID(devID)
		hub.DisconnectDevice(cleanID)
		writeJSON(w, 200, map[string]any{"ok": true})
	})

	mux.HandleFunc("/ws", hub.HandleWS)

	addr := fmt.Sprintf(":%d", *httpPort)
	log.Printf("[HTTP] DirectMesh control & signaling server listening on %s (STUN UDP %s)", addr, stunV4)
	if err := http.ListenAndServe(addr, withCORS(mux)); err != nil {
		log.Fatalf("http server failed: %v", err)
	}
}

func authRequest(r *http.Request, store *Store) (*Session, bool) {
	auth := r.Header.Get("Authorization")
	token := strings.TrimSpace(strings.TrimPrefix(auth, "Bearer "))
	if token == "" {
		token = r.URL.Query().Get("token")
	}
	return store.ValidateToken(token)
}

func withCORS(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, DELETE, OPTIONS")
		if r.Method == http.MethodOptions {
			w.WriteHeader(204)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]any{"error": msg})
}
