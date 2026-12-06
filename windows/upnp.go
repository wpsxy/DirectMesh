package main

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// MapPortUPnPOrNATPMP attempts to map localUDPPort on the home router/gateway
// using NAT-PMP (RFC 6886) first, then UPnP IGD (SSDP + SOAP AddPortMapping).
// Returns "<externalIP>:<externalPort>" and protocol label ("NAT-PMP" or "UPnP") on success.
func MapPortUPnPOrNATPMP(localUDPPort int) (string, string, error) {
	if ep, err := tryNATPMP(localUDPPort); err == nil && ep != "" {
		return ep, "NAT-PMP", nil
	}
	if ep, err := tryUPnPIGD(localUDPPort); err == nil && ep != "" {
		return ep, "UPnP", nil
	}
	return "", "", errors.New("网关未开启 UPnP/NAT-PMP 或不支持端口映射")
}

func localOutboundIPv4() net.IP {
	// UDP dial does not transmit packets; it only asks the OS routing table for our default LAN IPv4.
	c, err := net.Dial("udp4", "1.1.1.1:80")
	if err != nil {
		return nil
	}
	defer c.Close()
	if ua, ok := c.LocalAddr().(*net.UDPAddr); ok {
		return ua.IP.To4()
	}
	return nil
}

// --- NAT-PMP (RFC 6886) ---

func tryNATPMP(localPort int) (string, error) {
	localIP := localOutboundIPv4()
	if localIP == nil {
		return "", errors.New("no local ipv4")
	}
	// Candidate gateway IPs on the /24 subnet (.1 and .254)
	candidates := []net.IP{
		net.IPv4(localIP[0], localIP[1], localIP[2], 1),
		net.IPv4(localIP[0], localIP[1], localIP[2], 254),
	}
	for _, gw := range candidates {
		if ep, err := natpmpRequest(gw, localPort); err == nil {
			return ep, nil
		}
	}
	return "", errors.New("nat-pmp unavailable")
}

func natpmpRequest(gw net.IP, localPort int) (string, error) {
	conn, err := net.DialUDP("udp4", nil, &net.UDPAddr{IP: gw, Port: 5351})
	if err != nil {
		return "", err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(900 * time.Millisecond))

	// 1. Public address request: version=0, opcode=0
	if _, err := conn.Write([]byte{0, 0}); err != nil {
		return "", err
	}
	buf := make([]byte, 64)
	n, err := conn.Read(buf)
	if err != nil || n < 12 || buf[1] != 128 || binary.BigEndian.Uint16(buf[2:4]) != 0 {
		return "", errors.New("nat-pmp addr failed")
	}
	extIP := net.IPv4(buf[8], buf[9], buf[10], buf[11])
	if extIP.IsPrivate() || extIP.IsLoopback() || extIP.IsUnspecified() {
		return "", errors.New("nat-pmp returned non-public ip")
	}

	// 2. UDP mapping request: version=0, opcode=1(UDP), reserved=0, intPort, extPort, lifetime=3600
	req := make([]byte, 12)
	req[0] = 0
	req[1] = 1
	binary.BigEndian.PutUint16(req[4:6], uint16(localPort))
	binary.BigEndian.PutUint16(req[6:8], uint16(localPort))
	binary.BigEndian.PutUint32(req[8:12], 3600)
	_ = conn.SetDeadline(time.Now().Add(900 * time.Millisecond))
	if _, err := conn.Write(req); err != nil {
		return "", err
	}
	n, err = conn.Read(buf)
	if err != nil || n < 16 || buf[1] != 129 || binary.BigEndian.Uint16(buf[2:4]) != 0 {
		return "", errors.New("nat-pmp map failed")
	}
	extPort := binary.BigEndian.Uint16(buf[10:12])
	if extPort == 0 {
		return "", errors.New("nat-pmp zero port")
	}
	return fmt.Sprintf("%s:%d", extIP.String(), extPort), nil
}

// --- UPnP IGD (SSDP + SOAP) ---

type upnpRoot struct {
	Device upnpDevice `xml:"device"`
}

type upnpDevice struct {
	ServiceList []upnpService `xml:"serviceList>service"`
	DeviceList  []upnpDevice  `xml:"deviceList>device"`
}

type upnpService struct {
	ServiceType string `xml:"serviceType"`
	ControlURL  string `xml:"controlURL"`
}

func findWANService(dev *upnpDevice) (string, string) {
	for _, s := range dev.ServiceList {
		st := strings.TrimSpace(s.ServiceType)
		if strings.Contains(st, "WANIPConnection") || strings.Contains(st, "WANPPPConnection") {
			return st, strings.TrimSpace(s.ControlURL)
		}
	}
	for i := range dev.DeviceList {
		if st, cu := findWANService(&dev.DeviceList[i]); st != "" {
			return st, cu
		}
	}
	return "", ""
}

func tryUPnPIGD(localPort int) (string, error) {
	localIP := localOutboundIPv4()
	if localIP == nil {
		return "", errors.New("no local ipv4")
	}

	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4zero, Port: 0})
	if err != nil {
		return "", err
	}
	defer conn.Close()

	targets := []string{
		"urn:schemas-upnp-org:device:InternetGatewayDevice:1",
		"urn:schemas-upnp-org:device:InternetGatewayDevice:2",
		"urn:schemas-upnp-org:service:WANIPConnection:1",
	}
	mcast := &net.UDPAddr{IP: net.IPv4(239, 255, 255, 250), Port: 1900}
	for _, st := range targets {
		msg := fmt.Sprintf("M-SEARCH * HTTP/1.1\r\nHOST: 239.255.255.250:1900\r\nMAN: \"ssdp:discover\"\r\nMX: 2\r\nST: %s\r\n\r\n", st)
		_, _ = conn.WriteToUDP([]byte(msg), mcast)
	}

	_ = conn.SetReadDeadline(time.Now().Add(1800 * time.Millisecond))
	seenLoc := make(map[string]bool)
	buf := make([]byte, 4096)
	for {
		n, _, err := conn.ReadFromUDP(buf)
		if err != nil {
			break
		}
		loc := parseSSDPHeader(buf[:n], "location")
		if loc == "" || seenLoc[loc] {
			continue
		}
		seenLoc[loc] = true
		if ep, err := mapViaIGDLocation(loc, localIP.String(), localPort); err == nil {
			return ep, nil
		}
	}
	return "", errors.New("no UPnP IGD found")
}

func parseSSDPHeader(raw []byte, key string) string {
	sc := bufio.NewScanner(bytes.NewReader(raw))
	for sc.Scan() {
		line := sc.Text()
		idx := strings.IndexByte(line, ':')
		if idx <= 0 {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(line[:idx]), key) {
			return strings.TrimSpace(line[idx+1:])
		}
	}
	return ""
}

func mapViaIGDLocation(locURL, localIP string, localPort int) (string, error) {
	client := &http.Client{Timeout: 2500 * time.Millisecond}
	resp, err := client.Get(locURL)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 256*1024))
	if err != nil {
		return "", err
	}

	var root upnpRoot
	if err := xml.Unmarshal(body, &root); err != nil {
		return "", err
	}
	serviceType, controlPath := findWANService(&root.Device)
	if serviceType == "" || controlPath == "" {
		return "", errors.New("no WANIPConnection service")
	}

	base, err := url.Parse(locURL)
	if err != nil {
		return "", err
	}
	ctrlRef, err := url.Parse(controlPath)
	if err != nil {
		return "", err
	}
	ctrlURL := base.ResolveReference(ctrlRef).String()

	// 1. GetExternalIPAddress
	extIP, err := upnpGetExternalIP(client, ctrlURL, serviceType)
	if err != nil {
		return "", err
	}
	ip := net.ParseIP(extIP).To4()
	if ip == nil || ip.IsPrivate() || ip.IsLoopback() || ip.IsUnspecified() {
		return "", errors.New("UPnP external IP is private/CGNAT")
	}

	// 2. AddPortMapping (UDP)
	if err := upnpAddPortMapping(client, ctrlURL, serviceType, localIP, localPort, localPort, "UDP"); err != nil {
		return "", err
	}
	return fmt.Sprintf("%s:%d", ip.String(), localPort), nil
}

func upnpGetExternalIP(client *http.Client, ctrlURL, serviceType string) (string, error) {
	envelope := fmt.Sprintf(`<?xml version="1.0"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/">
  <s:Body><u:GetExternalIPAddress xmlns:u="%s"/></s:Body>
</s:Envelope>`, serviceType)

	req, err := http.NewRequest(http.MethodPost, ctrlURL, strings.NewReader(envelope))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", `text/xml; charset="utf-8"`)
	req.Header.Set("SOAPACTION", fmt.Sprintf(`"%s#GetExternalIPAddress"`, serviceType))
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 32*1024))
	s := string(raw)
	start := strings.Index(s, "<NewExternalIPAddress>")
	end := strings.Index(s, "</NewExternalIPAddress>")
	if start < 0 || end <= start {
		return "", errors.New("no NewExternalIPAddress in SOAP response")
	}
	return strings.TrimSpace(s[start+len("<NewExternalIPAddress>") : end]), nil
}

func upnpAddPortMapping(client *http.Client, ctrlURL, serviceType, localIP string, extPort, intPort int, proto string) error {
	envelope := fmt.Sprintf(`<?xml version="1.0"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/">
  <s:Body>
    <u:AddPortMapping xmlns:u="%s">
      <NewRemoteHost></NewRemoteHost>
      <NewExternalPort>%d</NewExternalPort>
      <NewProtocol>%s</NewProtocol>
      <NewInternalPort>%d</NewInternalPort>
      <NewInternalClient>%s</NewInternalClient>
      <NewEnabled>1</NewEnabled>
      <NewPortMappingDescription>DirectMesh</NewPortMappingDescription>
      <NewLeaseDuration>3600</NewLeaseDuration>
    </u:AddPortMapping>
  </s:Body>
</s:Envelope>`, serviceType, extPort, proto, intPort, localIP)

	req, err := http.NewRequest(http.MethodPost, ctrlURL, strings.NewReader(envelope))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", `text/xml; charset="utf-8"`)
	req.Header.Set("SOAPACTION", fmt.Sprintf(`"%s#AddPortMapping"`, serviceType))
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return fmt.Errorf("AddPortMapping HTTP %d", resp.StatusCode)
	}
	return nil
}
