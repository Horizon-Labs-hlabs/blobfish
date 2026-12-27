package mount

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Server is the privileged mount helper.
type Server struct {
	Root   string // e.g. /mnt/blobfish
	Socket string
	UID    int // uid allowed to connect (app user)
	GID    int
	Log    *slog.Logger

	mu sync.Mutex
	ln net.Listener
}

// Target returns the mount point for an id.
func Target(root string, id int64) string {
	return filepath.Join(root, strconv.FormatInt(id, 10))
}

// ListenAndServe serves until ctx is canceled.
func (s *Server) ListenAndServe(ctx context.Context) error {
	if err := os.MkdirAll(s.Root, 0o755); err != nil { //nolint:gosec // mount root, must be traversable by the app user
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.Socket), 0o750); err != nil {
		return err
	}
	_ = os.Chown(filepath.Dir(s.Socket), 0, s.GID)
	_ = os.Remove(s.Socket)
	ln, err := net.Listen("unix", s.Socket)
	if err != nil {
		return err
	}
	// chmod before chown: after chown root would need CAP_FOWNER to change the mode.
	if err := os.Chmod(s.Socket, 0o600); err != nil {
		ln.Close()
		return err
	}
	if err := os.Chown(s.Socket, s.UID, s.GID); err != nil {
		ln.Close()
		return err
	}
	s.mu.Lock()
	s.ln = ln
	s.mu.Unlock()
	go func() { <-ctx.Done(); ln.Close() }()
	s.Log.Info("mountd listening", "socket", s.Socket, "root", s.Root, "kernel_nfs4", KernelNFS4())
	if !KernelNFS4() {
		s.Log.Warn("host kernel has no nfs4 filesystem loaded yet – NFS repositories need the nfs/nfsv4 modules on the Docker host (sudo modprobe -a nfs nfsv4)")
	}
	for {
		c, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		go s.handle(c)
	}
}

func (s *Server) handle(c net.Conn) {
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(3 * time.Minute))
	if uc, ok := c.(*net.UnixConn); ok {
		if uid, err := peerUID(uc); err == nil && uid != s.UID && uid != 0 {
			s.Log.Warn("mountd: rejected peer", "uid", uid)
			return
		}
	}
	var req Request
	if err := json.NewDecoder(bufio.NewReader(&limitedConn{c, 16 << 10})).Decode(&req); err != nil {
		_ = json.NewEncoder(c).Encode(Response{Error: "bad request"})
		return
	}
	resp := s.do(req)
	_ = json.NewEncoder(c).Encode(resp)
}

type limitedConn struct {
	net.Conn
	left int
}

func (l *limitedConn) Read(p []byte) (int, error) {
	if l.left <= 0 {
		return 0, errors.New("request too large")
	}
	if len(p) > l.left {
		p = p[:l.left]
	}
	n, err := l.Conn.Read(p)
	l.left -= n
	return n, err
}

func (s *Server) do(req Request) Response {
	if err := req.Validate(); err != nil {
		return Response{Error: err.Error()}
	}
	target := Target(s.Root, req.ID)
	switch req.Op {
	case "status":
		return Response{OK: true, Mounted: IsMounted(target)}
	case "unmount":
		if !IsMounted(target) {
			return Response{OK: true}
		}
		out, err := exec.Command("umount", target).CombinedOutput() //nolint:gosec // target is root + numeric id
		if err != nil {
			return Response{Error: fmt.Sprintf("umount: %v: %s", err, strings.TrimSpace(string(out)))}
		}
		s.Log.Info("unmounted", "target", target)
		return Response{OK: true}
	case "mount":
		if IsMounted(target) {
			return Response{OK: true, Mounted: true}
		}
		if err := os.MkdirAll(target, 0o755); err != nil { //nolint:gosec // mount point, must be traversable by the app user
			return Response{Error: err.Error()}
		}
		server := req.Server
		if strings.Contains(server, ":") && !strings.HasPrefix(server, "[") {
			server = "[" + server + "]"
		}
		opts := BuildOptions(req.Version, req.Options)
		// exec without shell; all inputs validated against strict allow-lists above.
		cmd := exec.Command("/sbin/mount.nfs4", server+":"+req.Export, target, "-n", "-o", opts) //nolint:gosec // validated by req.Validate
		out, err := cmd.CombinedOutput()
		if err != nil {
			detail := strings.TrimSpace(string(out))
			s.Log.Error("mount failed", "target", target, "server", req.Server, "export", req.Export, "options", opts,
				"err", err, "output", detail, "kernel_nfs4", KernelNFS4())
			msg := fmt.Sprintf("mount fehlgeschlagen: %s", detail)
			if h := Hint(detail); h != "" {
				msg += " – " + h
			}
			return Response{Error: msg}
		}
		s.Log.Info("mounted", "target", target, "server", req.Server, "export", req.Export, "options", opts)
		return Response{OK: true, Mounted: true}
	}
	return Response{Error: "invalid op"}
}

// UnmountAll unmounts everything below Root (used on shutdown).
func (s *Server) UnmountAll() {
	entries, err := os.ReadDir(s.Root)
	if err != nil {
		return
	}
	for _, e := range entries {
		t := filepath.Join(s.Root, e.Name())
		if IsMounted(t) {
			if out, err := exec.Command("umount", t).CombinedOutput(); err != nil { //nolint:gosec // entries of our own mount root
				s.Log.Warn("unmount on shutdown failed", "target", t, "err", err, "out", string(out))
			}
		}
	}
}

// IsMounted reports whether path is a mount point (via /proc/self/mountinfo).
func IsMounted(path string) bool {
	data, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(data), "\n") {
		f := strings.Fields(line)
		if len(f) > 4 && unescapeMount(f[4]) == path {
			return true
		}
	}
	return false
}

func unescapeMount(s string) string {
	r := strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`)
	return r.Replace(s)
}

func peerUID(c *net.UnixConn) (int, error) {
	raw, err := c.SyscallConn()
	if err != nil {
		return -1, err
	}
	uid := -1
	var serr error
	err = raw.Control(func(fd uintptr) {
		cred, e := getsockoptUcred(int(fd))
		if e != nil {
			serr = e
			return
		}
		uid = cred
	})
	if err != nil {
		return -1, err
	}
	return uid, serr
}
