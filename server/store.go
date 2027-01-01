package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/bcrypt"
)

type User struct {
	ID           string    `json:"id"`
	Username     string    `json:"username"`
	PasswordHash string    `json:"password_hash"`
	CreatedAt    time.Time `json:"created_at"`
}

type Device struct {
	DeviceID   string    `json:"device_id"`
	UserID     string    `json:"user_id"`
	Username   string    `json:"username"`
	DeviceName string    `json:"device_name"`
	Platform   string    `json:"platform"`
	PublicKey  string    `json:"public_key"`
	VirtualIP  string    `json:"virtual_ip"`
	CreatedAt  time.Time `json:"created_at"`
	LastSeen   time.Time `json:"last_seen"`
}

type Session struct {
	Token     string    `json:"token"`
	UserID    string    `json:"user_id"`
	Username  string    `json:"username"`
	CreatedAt time.Time `json:"created_at"`
	ExpiresAt time.Time `json:"expires_at"`
}

type StoreData struct {
	Users    map[string]*User    `json:"users"`    // key: username (lowercase)
	Devices  map[string]*Device  `json:"devices"`  // key: device_id (32-char lowercase hex)
	Sessions map[string]*Session `json:"sessions"` // key: token
}

type Store struct {
	mu   sync.RWMutex
	path string
	data StoreData
}

const sessionLifetime = 10 * 365 * 24 * time.Hour

func NewStore(path string) (*Store, error) {
	s := &Store{
		path: path,
		data: StoreData{
			Users:    make(map[string]*User),
			Devices:  make(map[string]*Device),
			Sessions: make(map[string]*Session),
		},
	}
	if err := os.MkdirAll(filepath.Dir(path), 0750); err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(path)
	if err == nil && len(raw) > 0 {
		if err := json.Unmarshal(raw, &s.data); err != nil {
			return nil, fmt.Errorf("parse store json: %w", err)
		}
		if s.data.Users == nil {
			s.data.Users = make(map[string]*User)
		}
		if s.data.Devices == nil {
			s.data.Devices = make(map[string]*Device)
		}
		if s.data.Sessions == nil {
			s.data.Sessions = make(map[string]*Session)
		}
		// Auto-extend legacy 30-day sessions on startup so unattended devices stay online
		now := time.Now().UTC()
		extended := false
		for _, sess := range s.data.Sessions {
			if sess.ExpiresAt.Before(now.Add(365 * 24 * time.Hour)) {
				sess.ExpiresAt = now.Add(sessionLifetime)
				extended = true
			}
		}
		if extended {
			_ = s.saveLocked()
		}
	}
	return s, nil
}

func (s *Store) saveLocked() error {
	raw, err := json.MarshalIndent(s.data, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0600); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func (s *Store) Register(username, password string) (*User, *Session, error) {
	u := strings.ToLower(strings.TrimSpace(username))
	if len(u) < 3 || len(u) > 32 {
		return nil, nil, errors.New("用户名长度需在 3 到 32 个字符之间")
	}
	if len(password) < 6 || len(password) > 128 {
		return nil, nil, errors.New("密码长度需在 6 到 128 个字符之间")
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return nil, nil, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.data.Users[u]; exists {
		return nil, nil, errors.New("用户名已存在")
	}
	now := time.Now().UTC()
	user := &User{
		ID:           randomHex(16),
		Username:     u,
		PasswordHash: string(hash),
		CreatedAt:    now,
	}
	s.data.Users[u] = user
	sess := &Session{
		Token:     randomHex(32),
		UserID:    user.ID,
		Username:  user.Username,
		CreatedAt: now,
		ExpiresAt: now.Add(sessionLifetime),
	}
	s.data.Sessions[sess.Token] = sess
	if err := s.saveLocked(); err != nil {
		return nil, nil, err
	}
	return user, sess, nil
}

func (s *Store) Login(username, password string) (*User, *Session, error) {
	u := strings.ToLower(strings.TrimSpace(username))
	s.mu.Lock()
	defer s.mu.Unlock()
	user, exists := s.data.Users[u]
	if !exists {
		return nil, nil, errors.New("用户名或密码错误")
	}
	if err := bcrypt.CompareHashAndPassword([]byte(user.PasswordHash), []byte(password)); err != nil {
		return nil, nil, errors.New("用户名或密码错误")
	}
	now := time.Now().UTC()
	// Prune expired sessions
	for k, v := range s.data.Sessions {
		if now.After(v.ExpiresAt) {
			delete(s.data.Sessions, k)
		}
	}
	sess := &Session{
		Token:     randomHex(32),
		UserID:    user.ID,
		Username:  user.Username,
		CreatedAt: now,
		ExpiresAt: now.Add(sessionLifetime),
	}
	s.data.Sessions[sess.Token] = sess
	if err := s.saveLocked(); err != nil {
		return nil, nil, err
	}
	return user, sess, nil
}

func (s *Store) ValidateToken(token string) (*Session, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	sess, ok := s.data.Sessions[token]
	if !ok || time.Now().UTC().After(sess.ExpiresAt) {
		return nil, false
	}
	cp := *sess
	return &cp, true
}

func normalizeDeviceID(id string) (string, error) {
	clean := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(id), "-", ""))
	if len(clean) != 32 {
		return "", errors.New("device_id 必须是 32 位十六进制字符串（16字节 UUID）")
	}
	if _, err := hex.DecodeString(clean); err != nil {
		return "", errors.New("device_id 必须为合法十六进制字符串")
	}
	return clean, nil
}

// BindDevice binds or updates a device for the authenticated user and assigns a persistent IP in 10.1.16.1-10.1.16.254.
func (s *Store) BindDevice(sess *Session, rawDeviceID, deviceName, platform, publicKey string) (*Device, error) {
	devID, err := normalizeDeviceID(rawDeviceID)
	if err != nil {
		return nil, err
	}
	deviceName = strings.TrimSpace(deviceName)
	if deviceName == "" {
		deviceName = "device-" + devID[:6]
	}
	platform = strings.ToLower(strings.TrimSpace(platform))
	if platform != "windows" && platform != "android" && platform != "linux" {
		platform = "unknown"
	}
	if strings.TrimSpace(publicKey) == "" {
		return nil, errors.New("缺少 X25519 public_key")
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	now := time.Now().UTC()
	if existing, ok := s.data.Devices[devID]; ok {
		if existing.UserID != sess.UserID {
			return nil, errors.New("该设备 ID 已绑定到其他账号，请先在原账号解绑或重置本地设备 ID")
		}
		existing.DeviceName = deviceName
		existing.Platform = platform
		existing.PublicKey = publicKey
		existing.LastSeen = now
		if err := s.saveLocked(); err != nil {
			return nil, err
		}
		cp := *existing
		return &cp, nil
	}

	// Allocate lowest available IP in 10.1.16.1 - 10.1.16.254 (isolated per user account)
	used := make(map[int]bool)
	for _, d := range s.data.Devices {
		if d.UserID != sess.UserID {
			continue
		}
		ip := net.ParseIP(d.VirtualIP).To4()
		if ip != nil && ip[0] == 10 && ip[1] == 1 && ip[2] == 16 {
			used[int(ip[3])] = true
		}
	}
	assignedOctet := 0
	for i := 1; i <= 254; i++ {
		if !used[i] {
			assignedOctet = i
			break
		}
	}
	if assignedOctet == 0 {
		return nil, errors.New("当前账号 10.1.16.1-10.1.16.254 地址池已满（单账号最多绑定 254 台设备）")
	}

	dev := &Device{
		DeviceID:   devID,
		UserID:     sess.UserID,
		Username:   sess.Username,
		DeviceName: deviceName,
		Platform:   platform,
		PublicKey:  publicKey,
		VirtualIP:  fmt.Sprintf("10.1.16.%d", assignedOctet),
		CreatedAt:  now,
		LastSeen:   now,
	}
	s.data.Devices[devID] = dev
	if err := s.saveLocked(); err != nil {
		return nil, err
	}
	cp := *dev
	return &cp, nil
}

func (s *Store) GetDevice(deviceID string) (*Device, bool) {
	clean, err := normalizeDeviceID(deviceID)
	if err != nil {
		return nil, false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	d, ok := s.data.Devices[clean]
	if !ok {
		return nil, false
	}
	cp := *d
	return &cp, true
}

func (s *Store) TouchDevice(deviceID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if d, ok := s.data.Devices[deviceID]; ok {
		d.LastSeen = time.Now().UTC()
	}
}

func (s *Store) ListUserDevices(userID string) []*Device {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var list []*Device
	for _, d := range s.data.Devices {
		if d.UserID == userID {
			cp := *d
			list = append(list, &cp)
		}
	}
	sort.Slice(list, func(i, j int) bool {
		return compareIPv4(list[i].VirtualIP, list[j].VirtualIP)
	})
	return list
}

func (s *Store) DeleteDevice(userID, rawDeviceID string) error {
	devID, err := normalizeDeviceID(rawDeviceID)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	d, ok := s.data.Devices[devID]
	if !ok {
		return errors.New("设备不存在")
	}
	if d.UserID != userID {
		return errors.New("无权操作该设备")
	}
	delete(s.data.Devices, devID)
	return s.saveLocked()
}

func compareIPv4(a, b string) bool {
	ipa := net.ParseIP(a).To4()
	ipb := net.ParseIP(b).To4()
	if ipa == nil || ipb == nil {
		return a < b
	}
	for i := 0; i < 4; i++ {
		if ipa[i] != ipb[i] {
			return ipa[i] < ipb[i]
		}
	}
	return false
}
