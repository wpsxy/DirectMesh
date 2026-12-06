package main

import (
	"encoding/json"
	"fmt"
	"log"
	"net"
	"time"
)

// StartTCPReflector starts a lightweight TCP endpoint reflector on the given port.
// Clients connect with SO_REUSEADDR from their local TCP P2P port to learn their
// NAT-mapped public IPv4:Port for RFC 5382 TCP Simultaneous Open. Never relays data.
func StartTCPReflector(port int) error {
	ln, err := net.Listen("tcp4", fmt.Sprintf("0.0.0.0:%d", port))
	if err != nil {
		return err
	}
	log.Printf("[TCP-Reflector] listening on 0.0.0.0:%d", port)
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				continue
			}
			go func(c net.Conn) {
				defer c.Close()
				_ = c.SetWriteDeadline(time.Now().Add(3 * time.Second))
				if tcpAddr, ok := c.RemoteAddr().(*net.TCPAddr); ok {
					resp, _ := json.Marshal(map[string]any{
						"ip":   tcpAddr.IP.String(),
						"port": tcpAddr.Port,
					})
					_, _ = c.Write(append(resp, '\n'))
				}
			}(conn)
		}
	}()
	return nil
}
