package main

import (
	"encoding/binary"
	"log"
	"net"
)

const (
	stunMagicCookie      uint32 = 0x2112A442
	stunBindingRequest   uint16 = 0x0001
	stunBindingResponse  uint16 = 0x0101
	stunAttrMappedAddr   uint16 = 0x0001
	stunAttrXorMapped    uint16 = 0x0020
	stunFamilyIPv4       byte   = 0x01
	stunFamilyIPv6       byte   = 0x02
)

// StartSTUNServer starts dual-stack RFC 5389 STUN servers (IPv4 and IPv6) on the given UDP port.
// This server ONLY reflects public endpoints (STUN Binding Response) and NEVER relays traffic.
func StartSTUNServer(port int) error {
	v4Conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4zero, Port: port})
	if err != nil {
		return err
	}
	log.Printf("[STUN] IPv4 listening on 0.0.0.0:%d", port)
	go serveSTUN(v4Conn, "ipv4")

	v6Conn, err := net.ListenUDP("udp6", &net.UDPAddr{IP: net.IPv6zero, Port: port})
	if err != nil {
		log.Printf("[STUN] IPv6 listen warning on [::]:%d: %v", port, err)
	} else {
		log.Printf("[STUN] IPv6 listening on [::]:%d", port)
		go serveSTUN(v6Conn, "ipv6")
	}
	return nil
}

func serveSTUN(conn *net.UDPConn, label string) {
	buf := make([]byte, 1500)
	for {
		n, addr, err := conn.ReadFromUDP(buf)
		if err != nil {
			log.Printf("[STUN %s] read error: %v", label, err)
			continue
		}
		if n < 20 {
			continue
		}
		msgType := binary.BigEndian.Uint16(buf[0:2])
		cookie := binary.BigEndian.Uint32(buf[4:8])
		if msgType != stunBindingRequest || cookie != stunMagicCookie {
			continue
		}
		txID := buf[8:20]
		resp := buildSTUNBindingResponse(txID, addr)
		if resp != nil {
			_, _ = conn.WriteToUDP(resp, addr)
		}
	}
}

func buildSTUNBindingResponse(txID []byte, addr *net.UDPAddr) []byte {
	ip4 := addr.IP.To4()
	var family byte
	var rawIP []byte
	if ip4 != nil {
		family = stunFamilyIPv4
		rawIP = ip4
	} else {
		ip6 := addr.IP.To16()
		if ip6 == nil {
			return nil
		}
		family = stunFamilyIPv6
		rawIP = ip6
	}

	// Build XOR-MAPPED-ADDRESS (0x0020) and MAPPED-ADDRESS (0x0001)
	attrValLen := 4 + len(rawIP) // 1 zero + 1 family + 2 port + IP
	attrTotal := 4 + attrValLen

	bodyLen := attrTotal * 2
	out := make([]byte, 20+bodyLen)

	// Header
	binary.BigEndian.PutUint16(out[0:2], stunBindingResponse)
	binary.BigEndian.PutUint16(out[2:4], uint16(bodyLen))
	binary.BigEndian.PutUint32(out[4:8], stunMagicCookie)
	copy(out[8:20], txID)

	// Attr 1: XOR-MAPPED-ADDRESS
	off := 20
	binary.BigEndian.PutUint16(out[off:off+2], stunAttrXorMapped)
	binary.BigEndian.PutUint16(out[off+2:off+4], uint16(attrValLen))
	out[off+4] = 0
	out[off+5] = family
	xorPort := uint16(addr.Port) ^ uint16(stunMagicCookie>>16)
	binary.BigEndian.PutUint16(out[off+6:off+8], xorPort)
	cookieAndTx := make([]byte, 16)
	binary.BigEndian.PutUint32(cookieAndTx[0:4], stunMagicCookie)
	copy(cookieAndTx[4:16], txID)
	for i := 0; i < len(rawIP); i++ {
		out[off+8+i] = rawIP[i] ^ cookieAndTx[i]
	}

	// Attr 2: MAPPED-ADDRESS (compatibility fallback)
	off += attrTotal
	binary.BigEndian.PutUint16(out[off:off+2], stunAttrMappedAddr)
	binary.BigEndian.PutUint16(out[off+2:off+4], uint16(attrValLen))
	out[off+4] = 0
	out[off+5] = family
	binary.BigEndian.PutUint16(out[off+6:off+8], uint16(addr.Port))
	copy(out[off+8:off+8+len(rawIP)], rawIP)

	return out
}
