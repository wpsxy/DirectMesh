//go:build linux

package main

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"syscall"
	"time"
)

const soReusePortLinux = 15

func reuseControl(network, address string, c syscall.RawConn) error {
	var sockErr error
	err := c.Control(func(fd uintptr) {
		_ = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_REUSEADDR, 1)
		sockErr = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, soReusePortLinux, 1)
	})
	if err != nil {
		return err
	}
	return sockErr
}

func ListenReusableTCP(port int) (net.Listener, int, error) {
	lc := net.ListenConfig{Control: reuseControl}
	ln, err := lc.Listen(context.Background(), "tcp4", fmt.Sprintf("0.0.0.0:%d", port))
	if err != nil {
		return nil, 0, err
	}
	actualPort := ln.Addr().(*net.TCPAddr).Port
	return ln, actualPort, nil
}

func DialReusableTCP(ctx context.Context, localPort int, remoteAddr string, timeout time.Duration) (net.Conn, error) {
	d := net.Dialer{
		Timeout: timeout,
		LocalAddr: &net.TCPAddr{
			IP:   net.IPv4zero,
			Port: localPort,
		},
		Control: reuseControl,
	}
	conn, err := d.DialContext(ctx, "tcp4", remoteAddr)
	if err != nil {
		d2 := net.Dialer{Timeout: timeout}
		conn, err = d2.DialContext(ctx, "tcp4", remoteAddr)
		if err != nil {
			return nil, err
		}
	}
	if tc, ok := conn.(*net.TCPConn); ok {
		_ = tc.SetNoDelay(true)
		_ = tc.SetKeepAlive(true)
		_ = tc.SetKeepAlivePeriod(15 * time.Second)
	}
	return conn, nil
}

func DiscoverPublicTCP(localPort int, reflectorAddr string) (string, error) {
	if reflectorAddr == "" {
		return "", errors.New("no tcp reflector")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3500*time.Millisecond)
	defer cancel()
	conn, err := DialReusableTCP(ctx, localPort, reflectorAddr, 2500*time.Millisecond)
	if err != nil {
		return "", err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(4 * time.Second))
	_, _ = conn.Write([]byte("PING\n"))
	line, err := bufio.NewReader(conn).ReadBytes('\n')
	if err != nil {
		return "", err
	}
	var res struct {
		IP   string `json:"ip"`
		Port int    `json:"port"`
	}
	if err := json.Unmarshal(line, &res); err != nil || res.IP == "" || res.Port == 0 {
		return "", errors.New("invalid tcp reflector response")
	}
	return fmt.Sprintf("%s:%d", res.IP, res.Port), nil
}

func WriteFramedTCP(conn net.Conn, pkt []byte) error {
	if len(pkt) > 65535 {
		return errors.New("tcp frame too large")
	}
	buf := make([]byte, 2+len(pkt))
	binary.BigEndian.PutUint16(buf[0:2], uint16(len(pkt)))
	copy(buf[2:], pkt)
	_ = conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	_, err := conn.Write(buf)
	return err
}

func ReadFramedTCP(r io.Reader) ([]byte, error) {
	var hdr [2]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return nil, err
	}
	n := int(binary.BigEndian.Uint16(hdr[:]))
	if n == 0 || n > 4096 {
		return nil, errors.New("invalid tcp frame length")
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(r, buf); err != nil {
		return nil, err
	}
	return buf, nil
}
