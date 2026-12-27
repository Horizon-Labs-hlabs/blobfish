package web

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"net"
	"net/http"
	"strings"

	"github.com/Horizon-Labs-hlabs/blobfish/internal/store"
)

// Known devices: failed logins are throttled per client address and per username. The username
// limit stops distributed guessing, but alone it would let anybody who knows the username keep the
// real user locked out. A browser that completed a login therefore holds a signed cookie and is
// throttled on its own counter instead. The cookie grants nothing else: password and TOTP are
// still required.
const (
	deviceCookie  = "__Host-blobfish_device"
	metaDeviceKey = "device_cookie_key"
	deviceMaxAge  = 180 * 24 * 3600 // seconds, renewed with every login
	deviceIDLen   = 22              // 16 bytes, base64url
)

func (s *Server) deviceKey(ctx context.Context) ([]byte, error) {
	s.deviceMu.Lock()
	defer s.deviceMu.Unlock()
	if s.deviceSecret != nil {
		return s.deviceSecret, nil
	}
	k, err := s.A.Store.GetMeta(ctx, metaDeviceKey)
	if err != nil {
		return nil, err
	}
	if len(k) != 32 {
		k = make([]byte, 32)
		if _, err := rand.Read(k); err != nil {
			return nil, err
		}
		if err := s.A.Store.SetMeta(ctx, metaDeviceKey, k); err != nil {
			return nil, err
		}
	}
	s.deviceSecret = k
	return k, nil
}

// deviceMAC binds a device id to the user and the current password: changing the password
// invalidates all device cookies.
func deviceMAC(key []byte, id string, u *store.User) string {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(id + "\x00" + strings.ToLower(u.Username) + "\x00" + u.PwHash))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

// knownDevice returns the device id if the request carries a valid device cookie for u.
func (s *Server) knownDevice(r *http.Request, u *store.User) string {
	c, err := r.Cookie(deviceCookie)
	if err != nil || u == nil {
		return ""
	}
	id, mac, ok := strings.Cut(c.Value, ".")
	if !ok || len(id) != deviceIDLen {
		return ""
	}
	key, err := s.deviceKey(r.Context())
	if err != nil || !hmac.Equal([]byte(mac), []byte(deviceMAC(key, id, u))) {
		return ""
	}
	return id
}

// rememberDevice marks the browser as known after a completed login.
func (s *Server) rememberDevice(w http.ResponseWriter, r *http.Request, u *store.User) {
	key, err := s.deviceKey(r.Context())
	if err != nil {
		s.Log.Error("device cookie", "err", err)
		return
	}
	id := s.knownDevice(r, u)
	if id == "" {
		b := make([]byte, 16)
		if _, err := rand.Read(b); err != nil {
			return
		}
		id = base64.RawURLEncoding.EncodeToString(b)
	}
	http.SetCookie(w, &http.Cookie{Name: deviceCookie, Value: id + "." + deviceMAC(key, id, u), Path: "/", Secure: true, HttpOnly: true, SameSite: http.SameSiteStrictMode, MaxAge: deviceMaxAge})
}

// loginKeys returns the throttle keys for a login attempt. u is nil for unknown usernames.
func (s *Server) loginKeys(r *http.Request, username string, u *store.User) []string {
	if id := s.knownDevice(r, u); id != "" {
		return []string{"device:" + id}
	}
	return []string{"ip:" + ipBucket(clientIP(r)), "user:" + strings.ToLower(username)}
}

// ipBucket groups IPv6 clients by /64: a single client usually controls a whole /64.
func ipBucket(addr string) string {
	ip := net.ParseIP(addr)
	if ip == nil || ip.To4() != nil {
		return addr
	}
	return ip.Mask(net.CIDRMask(64, 128)).String() + "/64"
}
