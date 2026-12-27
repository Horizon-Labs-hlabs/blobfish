// Command blobfish is an S3 backup & restore service with a web interface.
//
// Subcommands:
//
//	start           container entrypoint: runs the privileged NFS mount helper as root and
//	                the web application as an unprivileged child process
//	serve           run the web application (normally started by "start")
//	mountd          run only the NFS mount helper (root)
//	key init        create the master key in the key volume (prints it once for your password manager)
//	key import      store an existing master key (read from stdin) in the key volume
//	key show        print the stored master key (for backing it up)
//	genkey          print a new random master key (for a Docker secret file)
//	reset-password  set a new password for a user (run inside the container)
//	healthcheck     probe the local HTTPS endpoint (Docker HEALTHCHECK)
//	version         print the version
package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"
	"time"
	_ "time/tzdata" // container may lack zoneinfo; TZ env still works

	"golang.org/x/term"

	"github.com/Horizon-Labs-hlabs/blobfish/internal/app"
	"github.com/Horizon-Labs-hlabs/blobfish/internal/auth"
	"github.com/Horizon-Labs-hlabs/blobfish/internal/config"
	"github.com/Horizon-Labs-hlabs/blobfish/internal/mount"
	"github.com/Horizon-Labs-hlabs/blobfish/internal/secrets"
	"github.com/Horizon-Labs-hlabs/blobfish/internal/store"
	"github.com/Horizon-Labs-hlabs/blobfish/internal/tlsutil"
	"github.com/Horizon-Labs-hlabs/blobfish/internal/web"
)

var version = "dev"

func main() {
	cmd := "serve"
	if len(os.Args) > 1 {
		cmd = os.Args[1]
	}
	var err error
	switch cmd {
	case "start":
		err = runStart()
	case "serve":
		err = runServe()
	case "mountd":
		err = runMountd()
	case "key":
		err = runKey(os.Args[2:])
	case "genkey":
		var k string
		if k, err = secrets.GenerateKey(); err == nil {
			fmt.Println(k)
		}
	case "reset-password":
		err = runResetPassword(os.Args[2:])
	case "healthcheck":
		err = runHealthcheck()
	case "version", "--version", "-v":
		fmt.Println("blobfish", version)
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q (start|serve|mountd|key|genkey|reset-password|healthcheck|version)\n", cmd)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func newLogger(level string) *slog.Logger {
	var l slog.Level
	_ = l.UnmarshalText([]byte(level))
	return slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: l}))
}

// runStart is the container entrypoint (PID 1). As root it serves mountd and runs the
// application as an unprivileged child; without root it simply serves.
func runStart() error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	log := newLogger(cfg.LogLevel)
	if os.Geteuid() != 0 {
		log.Warn("not running as root: NFS mount helper disabled, only local repositories available")
		return runServe()
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	// Directories owned by the app user.
	for _, d := range []string{cfg.DataDir, cfg.LocalRoot} {
		if err := os.MkdirAll(d, 0o750); err == nil {
			_ = os.Chown(d, cfg.AppUID, cfg.AppGID)
		}
	}

	md := &mount.Server{Root: cfg.MountRoot, Socket: cfg.MountdSocket, UID: cfg.AppUID, GID: cfg.AppGID, Log: log.With("component", "mountd")}
	mdErr := make(chan error, 1)
	go func() { mdErr <- md.ListenAndServe(ctx) }()

	self, err := os.Executable()
	if err != nil {
		return err
	}
	child := exec.Command(self, "serve") //nolint:gosec // own executable
	child.Stdout, child.Stderr, child.Stdin = os.Stdout, os.Stderr, os.Stdin
	child.Env = os.Environ()
	child.SysProcAttr = &syscall.SysProcAttr{
		Credential: &syscall.Credential{Uid: uint32(cfg.AppUID), Gid: uint32(cfg.AppGID), Groups: []uint32{uint32(cfg.AppGID)}}, //nolint:gosec // range checked in config.Load
		Pdeathsig:  syscall.SIGTERM,
	}
	// When the master key comes from a root-only Docker secret, hand it to the child via a
	// pipe instead of making the file readable by the app user.
	if cfg.KeyMode == config.KeyModeFile {
		if key, kerr := secrets.LoadKeyFile(cfg.KeyFile); kerr == nil {
			r, w, perr := os.Pipe()
			if perr != nil {
				return perr
			}
			child.ExtraFiles = []*os.File{r}
			child.Env = append(child.Env, "BLOBFISH_KEY_FD=3")
			go func() {
				_, _ = w.Write([]byte(hex.EncodeToString(key)))
				w.Close()
				for i := range key {
					key[i] = 0
				}
			}()
			defer r.Close()
		} else {
			log.Error("cannot read master key file as root", "err", kerr)
			// Tell the app why (it must not try to read the root-only file itself).
			child.Env = append(child.Env, "BLOBFISH_KEY_FD=none", "BLOBFISH_KEY_ERR="+kerr.Error())
		}
	}
	if err := child.Start(); err != nil {
		return fmt.Errorf("start app: %w", err)
	}
	log.Info("application started", "pid", child.Process.Pid, "uid", cfg.AppUID)
	waitErr := make(chan error, 1)
	go func() { waitErr <- child.Wait() }()

	select {
	case <-ctx.Done():
		log.Info("shutting down")
		_ = child.Process.Signal(syscall.SIGTERM)
		select {
		case <-waitErr: //nolint:errcheck // stopped on request, exit status is irrelevant
		case <-time.After(60 * time.Second):
			_ = child.Process.Kill()
		}
	case err = <-waitErr:
		log.Error("application exited", "err", err)
	case err = <-mdErr:
		log.Error("mountd failed", "err", err)
		_ = child.Process.Signal(syscall.SIGTERM)
		<-waitErr //nolint:errcheck // the mountd error is reported
	}
	md.UnmountAll()
	if err != nil {
		return err
	}
	return nil
}

func runMountd() error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	if os.Geteuid() != 0 {
		return errors.New("mountd must run as root")
	}
	log := newLogger(cfg.LogLevel)
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	md := &mount.Server{Root: cfg.MountRoot, Socket: cfg.MountdSocket, UID: cfg.AppUID, GID: cfg.AppGID, Log: log}
	defer md.UnmountAll()
	return md.ListenAndServe(ctx)
}

func loadKeyForServe(cfg *config.Config) ([]byte, error) {
	if os.Getenv("BLOBFISH_KEY_FD") == "none" {
		msg := os.Getenv("BLOBFISH_KEY_ERR")
		os.Unsetenv("BLOBFISH_KEY_FD")
		os.Unsetenv("BLOBFISH_KEY_ERR")
		return nil, errors.New(msg)
	}
	if fd := os.Getenv("BLOBFISH_KEY_FD"); fd == "3" {
		os.Unsetenv("BLOBFISH_KEY_FD")
		f := os.NewFile(3, "keypipe")
		defer f.Close()
		buf := make([]byte, 256)
		n, _ := f.Read(buf)
		return secrets.ParseKey(buf[:n])
	}
	return secrets.LoadKeyFile(cfg.KeyFile)
}

func runServe() error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	log := newLogger(cfg.LogLevel)
	web.Version = version
	if os.Geteuid() == 0 {
		log.Warn("serve is running as root – use 'blobfish start' or a non-root user")
	}
	for _, d := range []string{cfg.DataDir, cfg.KopiaConfigDir(), cfg.CacheDir(), cfg.TLSDir()} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return fmt.Errorf("create %s: %w", d, err)
		}
	}
	st, err := store.Open(cfg.DBPath())
	if err != nil {
		return err
	}
	defer st.Close()
	if err := st.FailInterruptedRuns(context.Background()); err != nil {
		return err
	}

	a := app.New(cfg, st, log)
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	switch cfg.KeyMode {
	case config.KeyModeFile:
		key, err := loadKeyForServe(cfg)
		if err == nil {
			err = a.UnlockWithKeyFileKey(ctx, key)
		}
		if err != nil {
			a.KeyError = err.Error()
			log.Error("master key could not be loaded – blobfish stays LOCKED", "err", err)
		} else {
			log.Info("master key loaded from key file")
		}
	case config.KeyModePassphrase:
		log.Info("passphrase mode: blobfish is locked until unlocked in the web interface")
	}

	if !a.SetupDone(ctx) {
		tok := make([]byte, 16)
		_, _ = rand.Read(tok)
		a.SetupToken = hex.EncodeToString(tok)
		// Printed to stdout only (container log): required to complete the first-run setup.
		fmt.Printf("\n=====================================================\n blobfish setup token: %s\n Open the web interface and enter this token.\n=====================================================\n\n", a.SetupToken)
	}

	srv, err := web.New(a, log)
	if err != nil {
		return err
	}
	httpSrv := &http.Server{
		Addr:              cfg.Listen,
		Handler:           srv.Routes(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       60 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    64 << 10,
		ErrorLog:          slog.NewLogLogger(log.Handler(), slog.LevelWarn),
	}

	go a.Scheduler(ctx)
	go a.Housekeeping(ctx)

	errc := make(chan error, 1)
	go func() {
		if cfg.TLSDisable {
			log.Warn("TLS disabled – make sure a reverse proxy terminates TLS", "listen", cfg.Listen)
			errc <- httpSrv.ListenAndServe()
			return
		}
		cert, fp, err := tlsutil.LoadOrCreate(cfg.TLSCert, cfg.TLSKey, cfg.TLSDir(), cfg.TLSExtraSANs)
		if err != nil {
			errc <- err
			return
		}
		httpSrv.TLSConfig = tlsutil.ServerConfig(cert)
		log.Info("listening (HTTPS)", "addr", cfg.Listen, "cert_sha256", fp)
		errc <- httpSrv.ListenAndServeTLS("", "")
	}()

	select {
	case <-ctx.Done():
	case err := <-errc:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			return err
		}
	}
	log.Info("shutting down: canceling runs")
	shutCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_ = httpSrv.Shutdown(shutCtx)
	a.Runner.Shutdown(45 * time.Second)
	a.Repos.CloseAll(shutCtx)
	return nil
}

func runResetPassword(args []string) error {
	if len(args) < 1 {
		return errors.New("usage: blobfish reset-password <username>")
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	st, err := store.Open(cfg.DBPath())
	if err != nil {
		return err
	}
	defer st.Close()
	ctx := context.Background()
	u, err := st.UserByName(ctx, args[0])
	if err != nil {
		return fmt.Errorf("user %q: %w", args[0], err)
	}
	pw, err := readPassword("New password: ")
	if err != nil {
		return err
	}
	if err := auth.ValidatePassword(pw); err != nil {
		return err
	}
	pw2, err := readPassword("Repeat: ")
	if err != nil {
		return err
	}
	if pw != pw2 {
		return errors.New("passwords do not match")
	}
	h, err := auth.HashPassword(pw)
	if err != nil {
		return err
	}
	if err := st.SetPassword(ctx, u.ID, h); err != nil {
		return err
	}
	_ = st.SetTOTP(ctx, u.ID, nil)
	st.Audit(ctx, u.Username, "cli", "password_reset", "via CLI, TOTP disabled")
	fmt.Println("Password reset. Two-factor authentication was disabled; all sessions were revoked.")
	return nil
}

func readPassword(prompt string) (string, error) {
	fmt.Fprint(os.Stderr, prompt)
	if term.IsTerminal(int(os.Stdin.Fd())) {
		b, err := term.ReadPassword(int(os.Stdin.Fd()))
		fmt.Fprintln(os.Stderr)
		return string(b), err
	}
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	return strings.TrimRight(line, "\r\n"), err
}

func runHealthcheck() error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	addr := cfg.Listen
	if strings.HasPrefix(addr, ":") {
		addr = "127.0.0.1" + addr
	}
	scheme := "https"
	if cfg.TLSDisable {
		scheme = "http"
	}
	cl := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS12}, //nolint:gosec // loopback health probe of our own self-signed cert
	}}
	resp, err := cl.Get(scheme + "://" + addr + "/healthz")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("status %d", resp.StatusCode)
	}
	return nil
}

// runKey manages the master key stored in the key volume (BLOBFISH_KEY_FILE).
func runKey(args []string) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	if len(args) == 0 {
		return errors.New("usage: blobfish key init|import|show")
	}
	switch args[0] {
	case "init", "import":
		var key []byte
		if args[0] == "init" {
			hexKey, err := secrets.GenerateKey()
			if err != nil {
				return err
			}
			key, _ = secrets.ParseKey([]byte(hexKey))
		} else {
			if term.IsTerminal(int(os.Stdin.Fd())) {
				fmt.Fprint(os.Stderr, "Master-Key (64 Hex-Zeichen) eingeben: ")
			}
			line, err := bufio.NewReader(os.Stdin).ReadString('\n')
			if err != nil && line == "" {
				return fmt.Errorf("read key from stdin: %w", err)
			}
			if key, err = secrets.ParseKey([]byte(strings.TrimSpace(line))); err != nil {
				return err
			}
		}
		if err := secrets.WriteKeyFile(cfg.KeyFile, key); err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "Master-Key gespeichert in %s (nur root lesbar).\n", cfg.KeyFile)
		if args[0] == "init" {
			fmt.Fprintln(os.Stderr, "\nWICHTIG: Diesen Master-Key jetzt im Passwort-Manager ablegen (getrennt vom Backup):")
			fmt.Println(hex.EncodeToString(key))
			fmt.Fprintln(os.Stderr, "\nAnzeigen später mit: docker compose exec blobfish blobfish key show")
		}
		return nil
	case "show":
		key, err := secrets.LoadKeyFile(cfg.KeyFile)
		if err != nil {
			return err
		}
		fmt.Println(hex.EncodeToString(key))
		return nil
	}
	return errors.New("usage: blobfish key init|import|show")
}
