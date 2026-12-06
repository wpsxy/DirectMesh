package main

import (
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"sync/atomic"

	"golang.org/x/crypto/chacha20poly1305"
)

const (
	PktProbePing    byte = 0x01
	PktProbePong    byte = 0x02
	PktData         byte = 0x03
	PktKeepalive    byte = 0x04
	PktKeepaliveAck byte = 0x05

	PathTagIPv6   byte = 1
	PathTagUDPP2P byte = 2
	PathTagUPnP   byte = 3
	PathTagSymNAT byte = 4
	PathTagTCP    byte = 5

	WireHeaderLen = 29 // 1 type + 16 senderID + 12 nonce
)

type KeyPair struct {
	Priv *ecdh.PrivateKey
	Pub  *ecdh.PublicKey
}

func GenerateKeyPair() (*KeyPair, error) {
	priv, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	return &KeyPair{Priv: priv, Pub: priv.PublicKey()}, nil
}

func LoadKeyPair(privB64 string) (*KeyPair, error) {
	raw, err := base64.StdEncoding.DecodeString(privB64)
	if err != nil {
		return nil, err
	}
	priv, err := ecdh.X25519().NewPrivateKey(raw)
	if err != nil {
		return nil, err
	}
	return &KeyPair{Priv: priv, Pub: priv.PublicKey()}, nil
}

func (k *KeyPair) PrivBase64() string {
	return base64.StdEncoding.EncodeToString(k.Priv.Bytes())
}

func (k *KeyPair) PubBase64() string {
	return base64.StdEncoding.EncodeToString(k.Pub.Bytes())
}

type PeerCipher struct {
	txAEAD      cipher.AEAD
	rxAEAD      cipher.AEAD
	myIDBytes   [16]byte
	noncePrefix [4]byte
	txCounter   atomic.Uint64
}

func NewPeerCipher(myPriv *ecdh.PrivateKey, peerPubB64, myDeviceID, peerDeviceID string) (*PeerCipher, error) {
	peerPubRaw, err := base64.StdEncoding.DecodeString(peerPubB64)
	if err != nil {
		return nil, fmt.Errorf("decode peer pubkey: %w", err)
	}
	peerPub, err := ecdh.X25519().NewPublicKey(peerPubRaw)
	if err != nil {
		return nil, fmt.Errorf("parse peer pubkey: %w", err)
	}
	shared, err := myPriv.ECDH(peerPub)
	if err != nil {
		return nil, fmt.Errorf("ecdh failed: %w", err)
	}
	myID, err := hex.DecodeString(myDeviceID)
	if err != nil || len(myID) != 16 {
		return nil, errors.New("invalid local device_id")
	}
	peerID, err := hex.DecodeString(peerDeviceID)
	if err != nil || len(peerID) != 16 {
		return nil, errors.New("invalid peer device_id")
	}

	txKey := deriveDirKey(shared, myID, peerID)
	rxKey := deriveDirKey(shared, peerID, myID)

	txAEAD, err := chacha20poly1305.New(txKey)
	if err != nil {
		return nil, err
	}
	rxAEAD, err := chacha20poly1305.New(rxKey)
	if err != nil {
		return nil, err
	}

	pc := &PeerCipher{
		txAEAD: txAEAD,
		rxAEAD: rxAEAD,
	}
	copy(pc.myIDBytes[:], myID)
	_, _ = rand.Read(pc.noncePrefix[:])
	return pc, nil
}

func deriveDirKey(shared, senderID, receiverID []byte) []byte {
	h := sha256.New()
	h.Write([]byte("directmesh-v1-key"))
	h.Write(shared)
	h.Write(senderID)
	h.Write(receiverID)
	return h.Sum(nil)
}

func (pc *PeerCipher) Seal(pktType byte, plaintext []byte) []byte {
	out := make([]byte, WireHeaderLen, WireHeaderLen+len(plaintext)+chacha20poly1305.Overhead)
	out[0] = pktType
	copy(out[1:17], pc.myIDBytes[:])
	copy(out[17:21], pc.noncePrefix[:])
	seq := pc.txCounter.Add(1)
	binary.BigEndian.PutUint64(out[21:29], seq)
	nonce := out[17:29]
	aad := out[0:29]
	return pc.txAEAD.Seal(out, nonce, plaintext, aad)
}

func (pc *PeerCipher) Open(raw []byte) (byte, []byte, error) {
	if len(raw) < WireHeaderLen+chacha20poly1305.Overhead {
		return 0, nil, errors.New("packet too short")
	}
	pktType := raw[0]
	nonce := raw[17:29]
	aad := raw[0:29]
	ct := raw[WireHeaderLen:]
	plain, err := pc.rxAEAD.Open(nil, nonce, ct, aad)
	if err != nil {
		return 0, nil, err
	}
	return pktType, plain, nil
}
