package web

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Horizon-Labs-hlabs/blobfish/internal/app"
	"github.com/Horizon-Labs-hlabs/blobfish/internal/auth"
	"github.com/Horizon-Labs-hlabs/blobfish/internal/config"
	"github.com/Horizon-Labs-hlabs/blobfish/internal/secrets"
	"github.com/Horizon-Labs-hlabs/blobfish/internal/store"
)

const testPw = "correct horse battery"

func loginServer(t *testing.T) *Server {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	h, err := auth.HashPassword(testPw)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateUser(context.Background(), "admin", h); err != nil {
		t.Fatal(err)
	}
	s, err := New(&app.App{Cfg: &config.Config{SessionIdle: time.Hour, SessionMax: time.Hour}, Store: st, Box: secrets.NewBox()}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// tryLogin posts the login form and returns whether it succeeded and the device cookie, if one was set.
func tryLogin(s *Server, ip, pw string, device *http.Cookie) (bool, *http.Cookie) {
	r := httptest.NewRequest("POST", "/login", strings.NewReader(url.Values{"username": {"admin"}, "password": {pw}}.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.RemoteAddr = ip + ":1234"
	if device != nil {
		r.AddCookie(device)
	}
	w := httptest.NewRecorder()
	s.loginSubmit(w, r)
	for _, c := range w.Result().Cookies() {
		if c.Name == deviceCookie {
			device = c
		}
	}
	return w.Code == http.StatusSeeOther, device
}

// A stranger who knows the username must not be able to lock out a browser that logged in before.
func TestStrangerCannotLockOutKnownDevice(t *testing.T) {
	s := loginServer(t)
	ok, dev := tryLogin(s, "10.0.0.1", testPw, nil)
	if !ok || dev == nil || !dev.HttpOnly || !dev.Secure {
		t.Fatalf("login failed or no safe device cookie: %v %+v", ok, dev)
	}
	for range 7 {
		tryLogin(s, "10.0.0.66", "wrong", nil)
	}
	// guessing stays throttled for unknown browsers, from any address
	if ok, _ := tryLogin(s, "10.0.0.2", testPw, nil); ok {
		t.Fatal("username limit not enforced for unknown browsers")
	}
	// the known browser gets in, even from the attacker's address (NAT, reverse proxy)
	if ok, _ := tryLogin(s, "10.0.0.66", testPw, dev); !ok {
		t.Fatal("known browser was locked out by failed logins of a stranger")
	}
}

func TestDeviceCookieLimits(t *testing.T) {
	s := loginServer(t)
	_, dev := tryLogin(s, "10.0.0.1", testPw, nil)

	forged := *dev
	forged.Value = strings.Repeat("A", deviceIDLen) + dev.Value[deviceIDLen:]
	u, _ := s.A.Store.UserByName(context.Background(), "admin")
	req := func(c *http.Cookie) *http.Request {
		r := httptest.NewRequest("GET", "/", nil)
		r.AddCookie(c)
		return r
	}
	if s.knownDevice(req(dev), u) == "" || s.knownDevice(req(&forged), u) != "" {
		t.Fatal("signature check broken")
	}
	changed := *u
	changed.PwHash = "other"
	if s.knownDevice(req(dev), &changed) != "" {
		t.Fatal("cookie survives a password change")
	}

	// a stolen cookie does not allow unlimited guessing
	for range 6 {
		tryLogin(s, "10.0.0.66", "wrong", dev)
	}
	if ok, _ := tryLogin(s, "10.0.0.66", testPw, dev); ok {
		t.Fatal("known device is not throttled")
	}
}

func TestIPBucket(t *testing.T) {
	for in, want := range map[string]string{
		"10.0.0.1": "10.0.0.1", "2001:db8:1:2:3::4": "2001:db8:1:2::/64", "2001:db8:1:2:ffff::9": "2001:db8:1:2::/64", "x": "x",
	} {
		if got := ipBucket(in); got != want {
			t.Errorf("%s: got %s, want %s", in, got, want)
		}
	}
}
