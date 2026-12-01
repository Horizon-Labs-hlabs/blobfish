package secrets

import (
	"bytes"
	"errors"
	"testing"
)

func newTestBox(t *testing.T) (*Box, []byte, []byte) {
	t.Helper()
	k, _ := GenerateKey()
	key, err := ParseKey([]byte(k))
	if err != nil {
		t.Fatal(err)
	}
	b := NewBox()
	kcv, err := b.SetKey(key, nil)
	if err != nil || len(kcv) == 0 {
		t.Fatalf("SetKey: %v", err)
	}
	return b, key, kcv
}

func TestSealOpenRoundTrip(t *testing.T) {
	b, _, _ := newTestBox(t)
	aad := AAD("s3_connections", "secret", 7)
	ct, err := b.SealString(aad, "super-secret")
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(ct, []byte("super-secret")) {
		t.Fatal("plaintext visible in ciphertext")
	}
	pt, err := b.OpenString(aad, ct)
	if err != nil || pt != "super-secret" {
		t.Fatalf("got %q, %v", pt, err)
	}
	ct2, _ := b.SealString(aad, "super-secret")
	if bytes.Equal(ct, ct2) {
		t.Fatal("nonce reuse: identical ciphertexts")
	}
}

func TestTamperAndAADBinding(t *testing.T) {
	b, _, _ := newTestBox(t)
	aad := AAD("repositories", "password", 1)
	ct, _ := b.SealString(aad, "pw")
	for i := range ct {
		mod := append([]byte(nil), ct...)
		mod[i] ^= 0x01
		if _, err := b.Open(aad, mod); !errors.Is(err, ErrCorrupt) {
			t.Fatalf("byte %d: tampering not detected", i)
		}
	}
	if _, err := b.Open(AAD("repositories", "password", 2), ct); !errors.Is(err, ErrCorrupt) {
		t.Fatal("ciphertext accepted for another row")
	}
	if _, err := b.Open(AAD("s3_connections", "password", 1), ct); !errors.Is(err, ErrCorrupt) {
		t.Fatal("ciphertext accepted for another table")
	}
}

func TestWrongKeyRejected(t *testing.T) {
	_, _, kcv := newTestBox(t)
	other, _ := GenerateKey()
	k2, _ := ParseKey([]byte(other))
	if _, err := NewBox().SetKey(k2, kcv); !errors.Is(err, ErrWrongKey) {
		t.Fatalf("expected ErrWrongKey, got %v", err)
	}
}

func TestLockedBox(t *testing.T) {
	b, key, kcv := newTestBox(t)
	b.Lock()
	if _, err := b.Seal("x", []byte("y")); !errors.Is(err, ErrLocked) {
		t.Fatal("locked box sealed data")
	}
	if _, err := b.SetKey(key, kcv); err != nil {
		t.Fatal(err)
	}
}

func TestDeriveKeyDeterministic(t *testing.T) {
	p, _ := DefaultKDFParams()
	p.Memory = 8 * 1024 // keep test fast
	a := DeriveKey("correct horse battery staple", p)
	c := DeriveKey("correct horse battery staple", p)
	d := DeriveKey("correct horse battery stapl3", p)
	if !bytes.Equal(a, c) || bytes.Equal(a, d) || len(a) != 32 {
		t.Fatal("kdf misbehaves")
	}
}
