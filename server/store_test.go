package main

import (
	"path/filepath"
	"testing"
	"time"
)

func TestPerAccountIsolatedIPPool(t *testing.T) {
	store, err := NewStore(filepath.Join(t.TempDir(), "store.json"))
	if err != nil {
		t.Fatal(err)
	}

	userA, sessA, err := store.Register("alice", "password123")
	if err != nil {
		t.Fatal(err)
	}
	userB, sessB, err := store.Register("bob", "password123")
	if err != nil {
		t.Fatal(err)
	}

	// Account A binds two devices -> 10.1.16.1, 10.1.16.2
	devA1, err := store.BindDevice(sessA, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "Alice-PC", "windows", "pubA1")
	if err != nil {
		t.Fatal(err)
	}
	devA2, err := store.BindDevice(sessA, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaab", "Alice-Phone", "android", "pubA2")
	if err != nil {
		t.Fatal(err)
	}
	if devA1.VirtualIP != "10.1.16.1" || devA2.VirtualIP != "10.1.16.2" {
		t.Fatalf("unexpected Alice IPs: %s, %s", devA1.VirtualIP, devA2.VirtualIP)
	}

	// Account B binds two devices -> independently gets 10.1.16.1, 10.1.16.2
	devB1, err := store.BindDevice(sessB, "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", "Bob-PC", "linux", "pubB1")
	if err != nil {
		t.Fatal(err)
	}
	devB2, err := store.BindDevice(sessB, "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbc", "Bob-Phone", "android", "pubB2")
	if err != nil {
		t.Fatal(err)
	}
	if devB1.VirtualIP != "10.1.16.1" || devB2.VirtualIP != "10.1.16.2" {
		t.Fatalf("expected isolated IP pool for Bob, got: %s, %s", devB1.VirtualIP, devB2.VirtualIP)
	}

	// Cross-account isolation checks
	if got := store.ListUserDevices(userA.ID); len(got) != 2 {
		t.Fatalf("expected 2 devices for Alice, got %d", len(got))
	}
	if got := store.ListUserDevices(userB.ID); len(got) != 2 {
		t.Fatalf("expected 2 devices for Bob, got %d", len(got))
	}
	if err := store.DeleteDevice(userA.ID, devB1.DeviceID); err == nil {
		t.Fatal("expected Alice deleting Bob's device to fail")
	}

	// Deleting Alice's 10.1.16.1 frees it for Alice only without touching Bob
	if err := store.DeleteDevice(userA.ID, devA1.DeviceID); err != nil {
		t.Fatal(err)
	}
	devA3, err := store.BindDevice(sessA, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaac", "Alice-Linux", "linux", "pubA3")
	if err != nil {
		t.Fatal(err)
	}
	if devA3.VirtualIP != "10.1.16.1" {
		t.Fatalf("expected Alice's freed 10.1.16.1 to be reused, got %s", devA3.VirtualIP)
	}
	if got := store.ListUserDevices(userB.ID); len(got) != 2 || got[0].VirtualIP != "10.1.16.1" {
		t.Fatalf("Bob's devices should be unaffected: %+v", got)
	}

	// Verify long-lived session lifetime (> 5 years)
	if sessA.ExpiresAt.Sub(sessA.CreatedAt) < 5*365*24*time.Hour {
		t.Fatalf("expected long-lived session lifetime, got %v", sessA.ExpiresAt.Sub(sessA.CreatedAt))
	}
}
