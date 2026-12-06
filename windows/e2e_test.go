package main

import (
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func testServerURL(t *testing.T) string {
	t.Helper()
	srv := strings.TrimRight(strings.TrimSpace(os.Getenv("DIRECTMESH_TEST_SERVER")), "/")
	if srv == "" {
		t.Skip("set DIRECTMESH_TEST_SERVER (e.g. http://your-server:60100) to run live E2E test")
	}
	return srv
}

func testStunHost(t *testing.T) string {
	t.Helper()
	host := strings.TrimSpace(os.Getenv("DIRECTMESH_TEST_STUN_HOST"))
	if host == "" {
		t.Skip("set DIRECTMESH_TEST_STUN_HOST (e.g. your-server-ip) to run live STUN/TCP reflector test")
	}
	return host
}

func TestDirectFailClosedWhenUnreachable(t *testing.T) {
	tmp := t.TempDir()
	eng, err := NewEngine(filepath.Join(tmp, "cfg.json"))
	if err != nil {
		t.Fatal(err)
	}
	kpRemote, _ := GenerateKeyPair()
	peerInfo := PeerInfo{
		DeviceID:   "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		DeviceName: "UnreachableNode",
		Platform:   "android",
		PublicKey:  kpRemote.PubBase64(),
		VirtualIP:  "10.1.16.99",
		Online:     true,
		Endpoints: Endpoints{
			IPv6Endpoints: nil,
			IPv4Public:    "198.51.100.1:65000", // TEST-NET-2 unreachable
			IPv4Local:     nil,
		},
	}
	ps, err := NewPeerSession(eng, peerInfo)
	if err != nil {
		t.Fatal(err)
	}
	defer ps.Close()

	// Start race without signaling WS or UDP socket -> all 6 methods must fail and declare FAILED (no relay)
	ps.StartDirectRace("unit-test-unreachable")
	deadline := time.Now().Add(18 * time.Second)
	for time.Now().Before(deadline) {
		snap := ps.Snapshot()
		if snap.State == "failed" {
			if snap.ActiveMode != "" {
				t.Fatalf("expected empty activeMode on failure, got %q", snap.ActiveMode)
			}
			if snap.FailReason == "" {
				t.Fatal("expected non-empty failReason")
			}
			t.Logf("Verified fail-closed declaration: %s", snap.FailReason)
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatalf("peer did not transition to failed state; got %+v", ps.Snapshot())
}

func TestLiveTwoNodesDirectMeshE2E(t *testing.T) {
	tmp := t.TempDir()
	e1, err := NewEngine(filepath.Join(tmp, "node1.json"))
	if err != nil {
		t.Fatal(err)
	}
	e2, err := NewEngine(filepath.Join(tmp, "node2.json"))
	if err != nil {
		t.Fatal(err)
	}

	user := fmt.Sprintf("e2e_%d", time.Now().UnixNano()%100000000)
	pass := "DirectMeshTest123!"
	server := testServerURL(t)

	if err := e1.Auth("register", server, user, pass, "WinNode-A"); err != nil {
		t.Fatalf("node1 register failed: %v", err)
	}
	if err := e2.Auth("login", server, user, pass, "WinNode-B"); err != nil {
		t.Fatalf("node2 login failed: %v", err)
	}
	defer func() {
		e1.Disconnect()
		e2.Disconnect()
		// Cleanup test devices on server so 10.1.16.x pool stays clean
		for _, id := range []string{e1.cfg.DeviceID, e2.cfg.DeviceID} {
			req, _ := http.NewRequest(http.MethodDelete, server+"/api/devices/"+id, nil)
			req.Header.Set("Authorization", "Bearer "+e1.cfg.Token)
			if resp, err := http.DefaultClient.Do(req); err == nil {
				_ = resp.Body.Close()
			}
		}
	}()

	t.Logf("Assigned Virtual IPs: node1=%s, node2=%s", e1.cfg.VirtualIP, e2.cfg.VirtualIP)
	if e1.cfg.VirtualIP == "" || e2.cfg.VirtualIP == "" || e1.cfg.VirtualIP == e2.cfg.VirtualIP {
		t.Fatalf("invalid IP allocation: %q vs %q", e1.cfg.VirtualIP, e2.cfg.VirtualIP)
	}

	if err := e1.Connect(); err != nil {
		t.Fatalf("node1 connect: %v", err)
	}
	if err := e2.Connect(); err != nil {
		t.Fatalf("node2 connect: %v", err)
	}

	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		s1 := e1.Status()
		s2 := e2.Status()
		if len(s1.Peers) == 1 && len(s2.Peers) == 1 &&
			s1.Peers[0].State == "connected" && s2.Peers[0].State == "connected" {
			t.Logf("E2E Direct P2P Connected! node1->node2: mode=%s ep=%s rtt=%dms | node2->node1: mode=%s ep=%s rtt=%dms",
				s1.Peers[0].ActiveMode, s1.Peers[0].ActiveEndpoint, s1.Peers[0].RTTMs,
				s2.Peers[0].ActiveMode, s2.Peers[0].ActiveEndpoint, s2.Peers[0].RTTMs)
			return
		}
		time.Sleep(250 * time.Millisecond)
	}
	t.Fatalf("E2E direct connection timed out.\nnode1=%+v\nnode2=%+v", e1.Status().Peers, e2.Status().Peers)
}

func TestLogoutAndSwitchAccount(t *testing.T) {
	tmp := t.TempDir()
	eng, err := NewEngine(filepath.Join(tmp, "switch.json"))
	if err != nil {
		t.Fatal(err)
	}
	server := testServerURL(t)
	suffix := time.Now().UnixNano() % 100000000
	userA := fmt.Sprintf("swa_%d", suffix)
	userB := fmt.Sprintf("swb_%d", suffix)
	pass := "SwitchTest123!"

	if err := eng.Auth("register", server, userA, pass, "SwitchPC"); err != nil {
		t.Fatalf("account A auth failed: %v", err)
	}
	oldDevID := eng.cfg.DeviceID
	oldVIP := eng.cfg.VirtualIP

	// Logout should clear session, rotate device_id, and allow switching to account B
	eng.Logout()
	if eng.cfg.Token != "" || eng.cfg.Username != "" {
		t.Fatalf("expected cleared credentials after logout, got user=%q", eng.cfg.Username)
	}
	if eng.cfg.DeviceID == oldDevID {
		t.Fatalf("expected device_id rotation after logout")
	}

	if err := eng.Auth("register", server, userB, pass, "SwitchPC"); err != nil {
		t.Fatalf("switch to account B failed: %v", err)
	}
	t.Logf("Account switch succeeded! A(%s) -> B(%s)", oldVIP, eng.cfg.VirtualIP)

	// Cleanup account B device
	eng.Logout()
	time.Sleep(500 * time.Millisecond)
}

func TestLiveDualSTUNAndTCPReflector(t *testing.T) {
	host := testStunHost(t)
	// 1. Live TCP Reflector on <host>:60103
	ln, localTCPPort, err := ListenReusableTCP(0)
	if err != nil {
		t.Fatalf("ListenReusableTCP failed: %v", err)
	}
	defer ln.Close()
	pubTCP, err := DiscoverPublicTCP(localTCPPort, host+":60103")
	if err != nil {
		t.Fatalf("DiscoverPublicTCP %s:60103 failed: %v", host, err)
	}
	t.Logf("Live TCP Reflector mapped public endpoint: %s (local port %d)", pubTCP, localTCPPort)

	// 2. Live Dual-STUN (60101 + 60102) for NAT Type & Port Delta detection
	udp, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4zero, Port: 0})
	if err != nil {
		t.Fatal(err)
	}
	defer udp.Close()
	query := func(target string) *net.UDPAddr {
		addr, err := net.ResolveUDPAddr("udp4", target)
		if err != nil {
			t.Fatal(err)
		}
		req, _ := BuildSTUNRequest()
		_, _ = udp.WriteToUDP(req, addr)
		_ = udp.SetReadDeadline(time.Now().Add(3 * time.Second))
		buf := make([]byte, 512)
		n, _, err := udp.ReadFromUDP(buf)
		if err != nil {
			t.Fatalf("STUN %s unreachable: %v", target, err)
		}
		m, _, err := ParseSTUNResponse(buf[:n])
		if err != nil {
			t.Fatalf("STUN %s parse error: %v", target, err)
		}
		return m
	}
	m1 := query(host + ":60101")
	m2 := query(host + ":60102")
	natType := "cone"
	if m1.Port != m2.Port {
		natType = "symmetric"
	}
	t.Logf("Dual-STUN result: port1=%s, port2=%s -> NAT=%s (delta=%d)", m1, m2, natType, m2.Port-m1.Port)

	// 3. Probe UPnP/NAT-PMP cleanly (non-fatal if router disables UPnP)
	if upnpEP, proto, err := MapPortUPnPOrNATPMP(udp.LocalAddr().(*net.UDPAddr).Port); err == nil {
		t.Logf("Gateway port mapping succeeded via %s: %s", proto, upnpEP)
	} else {
		t.Logf("Gateway UPnP/NAT-PMP not enabled on current LAN (expected on some routers): %v", err)
	}
}
