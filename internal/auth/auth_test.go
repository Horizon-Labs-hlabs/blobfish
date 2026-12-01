package auth

import (
	"encoding/base32"
	"strings"
	"testing"
	"time"
)

func TestPasswordHash(t *testing.T) {
	h, err := HashPassword("correct horse battery")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(h, "$argon2id$v=19$m=65536,t=3,p=4$") {
		t.Fatalf("unexpected format %s", h)
	}
	if !VerifyPassword(h, "correct horse battery") {
		t.Fatal("valid password rejected")
	}
	if VerifyPassword(h, "correct horse batterz") {
		t.Fatal("wrong password accepted")
	}
	if VerifyPassword("", "anything") {
		t.Fatal("empty hash accepted")
	}
	if VerifyPassword("$argon2id$v=19$m=99999999,t=3,p=4$AAAA$AAAA", "x") {
		t.Fatal("absurd params accepted")
	}
}

func TestValidatePassword(t *testing.T) {
	if ValidatePassword("short") == nil {
		t.Fatal("short password accepted")
	}
	if ValidatePassword("long enough password") != nil {
		t.Fatal("valid password rejected")
	}
}

// RFC 6238 Appendix B test vectors (SHA1, 8 digits truncated to 6 here).
func TestTOTPVectors(t *testing.T) {
	secret := base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString([]byte("12345678901234567890"))
	vectors := map[int64]string{
		59:          "287082",
		1111111109:  "081804",
		1111111111:  "050471",
		1234567890:  "005924",
		2000000000:  "279037",
		20000000000: "353130",
	}
	for ts, code := range vectors {
		if _, ok := VerifyTOTP(secret, code, time.Unix(ts, 0)); !ok {
			t.Errorf("t=%d: code %s rejected", ts, code)
		}
	}
	if _, ok := VerifyTOTP(secret, "000000", time.Unix(59, 0)); ok {
		t.Error("wrong code accepted")
	}
	if _, ok := VerifyTOTP(secret, "287082", time.Unix(59+120, 0)); ok {
		t.Error("expired code accepted")
	}
}

func TestThrottle(t *testing.T) {
	now := time.Unix(1000, 0)
	th := NewThrottle()
	th.now = func() time.Time { return now }
	for i := 0; i < 5; i++ {
		th.Fail("ip:1")
	}
	if th.Blocked("ip:1") != 0 {
		t.Fatal("blocked within free attempts")
	}
	th.Fail("ip:1")
	if d := th.Blocked("ip:1"); d != 2*time.Second {
		t.Fatalf("expected 2s, got %v", d)
	}
	th.Fail("ip:1")
	if d := th.Blocked("ip:1", "user:x"); d != 4*time.Second {
		t.Fatalf("expected 4s, got %v", d)
	}
	for i := 0; i < 50; i++ {
		th.Fail("ip:1")
	}
	if d := th.Blocked("ip:1"); d != 15*time.Minute {
		t.Fatalf("expected cap, got %v", d)
	}
	th.Success("ip:1")
	if th.Blocked("ip:1") != 0 {
		t.Fatal("not reset")
	}
}

func TestTokens(t *testing.T) {
	a, b := NewToken(), NewToken()
	if a == b || len(a) < 43 {
		t.Fatal("weak tokens")
	}
	if HashToken(a) == a || len(HashToken(a)) != 64 {
		t.Fatal("bad token hash")
	}
}
