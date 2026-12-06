package main

import (
	"bytes"
	"encoding/hex"
	"net"
	"os"
	"strings"
	"testing"
	"time"
)

func TestPeerCipherRoundTrip(t *testing.T) {
	kpA, err := GenerateKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	kpB, err := GenerateKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	idA := hex.EncodeToString([]byte("0123456789abcdef"))
	idB := hex.EncodeToString([]byte("fedcba9876543210"))

	cA, err := NewPeerCipher(kpA.Priv, kpB.PubBase64(), idA, idB)
	if err != nil {
		t.Fatal(err)
	}
	cB, err := NewPeerCipher(kpB.Priv, kpA.PubBase64(), idB, idA)
	if err != nil {
		t.Fatal(err)
	}

	payload := []byte("hello-10.1.16.2-directmesh")
	wire := cA.Seal(PktData, payload)
	pktType, plain, err := cB.Open(wire)
	if err != nil {
		t.Fatalf("open failed: %v", err)
	}
	if pktType != PktData || !bytes.Equal(plain, payload) {
		t.Fatalf("mismatch: type=%d plain=%q", pktType, string(plain))
	}

	// Tampered header AAD must be rejected
	wire[0] = PktKeepalive
	if _, _, err := cB.Open(wire); err == nil {
		t.Fatal("expected AEAD failure on tampered header")
	}
}

func TestLiveSTUN(t *testing.T) {
	stunAddr := strings.TrimSpace(os.Getenv("DIRECTMESH_TEST_STUN_ADDR"))
	if stunAddr == "" {
		t.Skip("set DIRECTMESH_TEST_STUN_ADDR (e.g. your-server:60101) to run live STUN test")
	}
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4zero, Port: 0})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	srv, err := net.ResolveUDPAddr("udp4", stunAddr)
	if err != nil {
		t.Fatal(err)
	}
	req, _ := BuildSTUNRequest()
	if _, err := conn.WriteToUDP(req, srv); err != nil {
		t.Fatal(err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(4 * time.Second))
	buf := make([]byte, 512)
	n, _, err := conn.ReadFromUDP(buf)
	if err != nil {
		t.Fatalf("STUN UDP %s unreachable: %v", stunAddr, err)
	}
	mapped, _, err := ParseSTUNResponse(buf[:n])
	if err != nil {
		t.Fatalf("STUN parse failed: %v", err)
	}
	t.Logf("Live STUN mapped public IPv4 endpoint: %s", mapped.String())
}
