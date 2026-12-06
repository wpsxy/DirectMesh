package main

import (
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"
)

const (
	stunMagicCookie     uint32 = 0x2112A442
	stunBindingRequest  uint16 = 0x0001
	stunBindingResponse uint16 = 0x0101
	stunAttrMappedAddr  uint16 = 0x0001
	stunAttrXorMapped   uint16 = 0x0020
)

func BuildSTUNRequest() ([]byte, []byte) {
	req := make([]byte, 20)
	binary.BigEndian.PutUint16(req[0:2], stunBindingRequest)
	binary.BigEndian.PutUint16(req[2:4], 0)
	binary.BigEndian.PutUint32(req[4:8], stunMagicCookie)
	_, _ = rand.Read(req[8:20])
	txID := make([]byte, 12)
	copy(txID, req[8:20])
	return req, txID
}

func IsSTUNResponse(buf []byte) bool {
	if len(buf) < 20 {
		return false
	}
	msgType := binary.BigEndian.Uint16(buf[0:2])
	cookie := binary.BigEndian.Uint32(buf[4:8])
	return msgType == stunBindingResponse && cookie == stunMagicCookie
}

func ParseSTUNResponse(buf []byte) (*net.UDPAddr, []byte, error) {
	if !IsSTUNResponse(buf) {
		return nil, nil, errors.New("not a STUN binding response")
	}
	msgLen := int(binary.BigEndian.Uint16(buf[2:4]))
	if len(buf) < 20+msgLen {
		return nil, nil, errors.New("truncated STUN response")
	}
	txID := make([]byte, 12)
	copy(txID, buf[8:20])

	cookieAndTx := make([]byte, 16)
	binary.BigEndian.PutUint32(cookieAndTx[0:4], stunMagicCookie)
	copy(cookieAndTx[4:16], txID)

	var fallback *net.UDPAddr
	off := 20
	end := 20 + msgLen
	for off+4 <= end {
		attrType := binary.BigEndian.Uint16(buf[off : off+2])
		attrLen := int(binary.BigEndian.Uint16(buf[off+2 : off+4]))
		off += 4
		if off+attrLen > end {
			break
		}
		val := buf[off : off+attrLen]
		switch attrType {
		case stunAttrXorMapped:
			if addr := parseAddrAttr(val, true, cookieAndTx); addr != nil {
				return addr, txID, nil
			}
		case stunAttrMappedAddr:
			if addr := parseAddrAttr(val, false, cookieAndTx); addr != nil {
				fallback = addr
			}
		}
		// 4-byte padding
		pad := (4 - (attrLen % 4)) % 4
		off += attrLen + pad
	}
	if fallback != nil {
		return fallback, txID, nil
	}
	return nil, txID, errors.New("no mapped address attribute in STUN response")
}

func parseAddrAttr(val []byte, xor bool, cookieAndTx []byte) *net.UDPAddr {
	if len(val) < 8 {
		return nil
	}
	family := val[1]
	port := binary.BigEndian.Uint16(val[2:4])
	if xor {
		port ^= uint16(stunMagicCookie >> 16)
	}
	switch family {
	case 0x01: // IPv4
		if len(val) < 8 {
			return nil
		}
		ip := make(net.IP, 4)
		copy(ip, val[4:8])
		if xor {
			for i := 0; i < 4; i++ {
				ip[i] ^= cookieAndTx[i]
			}
		}
		return &net.UDPAddr{IP: ip, Port: int(port)}
	case 0x02: // IPv6
		if len(val) < 20 {
			return nil
		}
		ip := make(net.IP, 16)
		copy(ip, val[4:20])
		if xor {
			for i := 0; i < 16; i++ {
				ip[i] ^= cookieAndTx[i]
			}
		}
		return &net.UDPAddr{IP: ip, Port: int(port)}
	}
	return nil
}

func CollectLocalGlobalIPv6(port int) []string {
	var eps []string
	ifaces, err := net.Interfaces()
	if err != nil {
		return eps
	}
	seen := make(map[string]bool)
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		if strings.Contains(strings.ToLower(iface.Name), "directmesh") {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			ipNet, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			ip := ipNet.IP
			if ip == nil || ip.To4() != nil {
				continue
			}
			if !isGlobalUnicastIPv6(ip) {
				continue
			}
			ep := net.JoinHostPort(ip.String(), fmt.Sprintf("%d", port))
			if !seen[ep] {
				seen[ep] = true
				eps = append(eps, ep)
			}
		}
	}
	return eps
}

func isGlobalUnicastIPv6(ip net.IP) bool {
	if ip == nil || ip.To4() != nil || len(ip) != net.IPv6len {
		return false
	}
	if !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLoopback() {
		return false
	}
	// Global unicast 2000::/3
	return (ip[0] & 0xE0) == 0x20
}

func CollectLocalIPv4(port int) []string {
	var eps []string
	ifaces, err := net.Interfaces()
	if err != nil {
		return eps
	}
	seen := make(map[string]bool)
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		if strings.Contains(strings.ToLower(iface.Name), "directmesh") {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			ipNet, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			ip4 := ipNet.IP.To4()
			if ip4 == nil || ip4.IsLoopback() || ip4.IsLinkLocalUnicast() {
				continue
			}
			// Exclude our own virtual subnet 10.1.16.0/24
			if ip4[0] == 10 && ip4[1] == 1 && ip4[2] == 16 {
				continue
			}
			ep := fmt.Sprintf("%s:%d", ip4.String(), port)
			if !seen[ep] {
				seen[ep] = true
				eps = append(eps, ep)
			}
		}
	}
	return eps
}

func WaitSTUNOnChan(ch <-chan *net.UDPAddr, timeout time.Duration) *net.UDPAddr {
	select {
	case addr := <-ch:
		return addr
	case <-time.After(timeout):
		return nil
	}
}
