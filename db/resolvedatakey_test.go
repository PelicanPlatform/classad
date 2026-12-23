package db

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestResolveDataKey(t *testing.T) {
	dir := t.TempDir()
	k1 := KEK{ID: "K1", Material: []byte("first-pool-key-material-1234567890ab")}
	k2 := KEK{ID: "K2", Material: []byte("second-pool-key-material-cdefghijkl")}
	wrong := KEK{ID: "K3", Material: []byte("unrelated-pool-key-material-mnopqrs")}

	key, protected, err := ResolveDataKey(dir, []KEK{k1})
	if err != nil {
		t.Fatal(err)
	}
	if !protected || len(key) != 32 {
		t.Fatalf("first use: protected=%v len=%d, want true and 32", protected, len(key))
	}
	if _, err := os.Stat(filepath.Join(dir, masterKeysFile)); err != nil {
		t.Fatalf("first use did not persist the wrapped master: %v", err)
	}

	again, _, err := ResolveDataKey(dir, []KEK{k1})
	if err != nil || !bytes.Equal(again, key) {
		t.Fatalf("reopen with K1: err=%v same=%v", err, bytes.Equal(again, key))
	}

	// Rotation: K1+K2 adds a wrapping for K2, after which K2 alone resolves the same key.
	if _, _, err := ResolveDataKey(dir, []KEK{k1, k2}); err != nil {
		t.Fatal(err)
	}
	rotated, _, err := ResolveDataKey(dir, []KEK{k2})
	if err != nil || !bytes.Equal(rotated, key) {
		t.Fatalf("K2 alone after rotation: err=%v same=%v", err, bytes.Equal(rotated, key))
	}

	if _, _, err := ResolveDataKey(dir, []KEK{wrong}); err == nil {
		t.Fatal("a key that wraps nothing in masterkeys.json resolved a data key")
	}

	// The key is the one OpenConfig resolves for the same directory.
	enc, err := resolveCrypto(dir, []KEK{k1})
	if err != nil || !bytes.Equal(enc.data(), key) {
		t.Fatalf("resolveCrypto disagrees: err=%v", err)
	}
}

func TestResolveDataKeyUnprotected(t *testing.T) {
	dir := t.TempDir()
	key, protected, err := ResolveDataKey(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	if protected || len(key) != 32 {
		t.Fatalf("no pool keys: protected=%v len=%d, want false and 32", protected, len(key))
	}
	again, _, err := ResolveDataKey(dir, nil)
	if err != nil || !bytes.Equal(again, key) {
		t.Fatalf("reopen without pool keys: err=%v same=%v", err, bytes.Equal(again, key))
	}
}
