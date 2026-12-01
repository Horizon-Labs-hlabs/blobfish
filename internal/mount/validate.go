// Package mount implements privilege separation for NFS mounts: a tiny root helper
// ("mountd") listens on a Unix socket and performs only strictly validated mount/unmount
// operations below a fixed root directory. The web application runs unprivileged.
package mount

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// Request is a mountd request.
type Request struct {
	Op      string   `json:"op"` // mount | unmount | status
	ID      int64    `json:"id"`
	Server  string   `json:"server,omitempty"`
	Export  string   `json:"export,omitempty"`
	Version string   `json:"version,omitempty"`
	Options []string `json:"options,omitempty"`
}

// Response is a mountd response.
type Response struct {
	OK      bool   `json:"ok"`
	Mounted bool   `json:"mounted"`
	Error   string `json:"error,omitempty"`
}

var (
	hostRe   = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9.-]{0,251}[A-Za-z0-9])?$`)
	ipv6Re   = regexp.MustCompile(`^\[?[0-9A-Fa-f:.]{2,45}\]?$`)
	exportRe = regexp.MustCompile(`^/[A-Za-z0-9._/@+-]{0,1000}$`)
)

// Forced options are always applied; they prevent executing or escalating via files on the share
// and guarantee "hard" semantics (soft mounts can silently corrupt data on timeouts).
var forcedOptions = []string{"nosuid", "nodev", "noexec", "hard"}

// numeric options allowed with a value range.
var numericOptions = map[string][2]int{
	"rsize": {4096, 1 << 20}, "wsize": {4096, 1 << 20}, "timeo": {10, 6000}, "retrans": {1, 20},
	"port": {1, 65535}, "nconnect": {1, 16}, "actimeo": {0, 3600}, "acregmin": {0, 3600}, "acregmax": {0, 3600},
	"acdirmin": {0, 3600}, "acdirmax": {0, 3600},
}

var enumOptions = map[string][]string{
	"sec":         {"sys"}, // Kerberos needs rpc.gssd + keytab, not available in the container
	"proto":       {"tcp", "tcp6", "rdma"},
	"lookupcache": {"all", "none", "positive", "pos"},
}

var flagOptions = map[string]bool{"noatime": true, "nodiratime": true, "relatime": true, "noac": true, "sync": true, "async": true, "intr": true, "nointr": true}

// ValidateServer checks an NFS server host name or IP.
func ValidateServer(s string) error {
	if s == "" || strings.HasPrefix(s, "-") {
		return errors.New("ungültiger NFS-Server")
	}
	if hostRe.MatchString(s) || (strings.Contains(s, ":") && ipv6Re.MatchString(s)) {
		return nil
	}
	return errors.New("ungültiger NFS-Server (erlaubt: Hostname oder IP-Adresse)")
}

// ValidateExport checks an export path.
func ValidateExport(e string) error {
	if !exportRe.MatchString(e) {
		return errors.New("ungültiger Export-Pfad (absoluter Pfad, Zeichen A-Z a-z 0-9 . _ / @ + -)")
	}
	for _, seg := range strings.Split(e, "/") {
		if seg == ".." || seg == "." {
			return errors.New("Export-Pfad darf keine '.' oder '..'-Segmente enthalten")
		}
	}
	return nil
}

// ValidateVersion checks the NFS protocol version.
func ValidateVersion(v string) error {
	switch v {
	case "4", "4.1", "4.2":
		return nil
	}
	return errors.New("NFS-Version muss 4, 4.1 oder 4.2 sein")
}

// ParseOptions splits and validates a comma separated option string.
func ParseOptions(s string) ([]string, error) {
	var out []string
	for _, o := range strings.Split(s, ",") {
		o = strings.TrimSpace(o)
		if o == "" {
			continue
		}
		if err := validateOption(o); err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, nil
}

func validateOption(o string) error {
	k, v, hasV := strings.Cut(o, "=")
	if !hasV {
		if flagOptions[k] {
			return nil
		}
		return fmt.Errorf("Mount-Option %q ist nicht erlaubt", o)
	}
	if r, ok := numericOptions[k]; ok {
		n, err := strconv.Atoi(v)
		if err != nil || n < r[0] || n > r[1] {
			return fmt.Errorf("Mount-Option %s: Wert muss zwischen %d und %d liegen", k, r[0], r[1])
		}
		return nil
	}
	if vals, ok := enumOptions[k]; ok {
		for _, a := range vals {
			if v == a {
				return nil
			}
		}
		return fmt.Errorf("Mount-Option %s: erlaubt sind %s", k, strings.Join(vals, ", "))
	}
	return fmt.Errorf("Mount-Option %q ist nicht erlaubt", o)
}

// BuildOptions returns the final option string including forced options.
func BuildOptions(version string, user []string) string {
	opts := append([]string{"vers=" + version}, forcedOptions...)
	return strings.Join(append(opts, user...), ",")
}

// Validate checks a complete request.
func (r *Request) Validate() error {
	if r.ID <= 0 || r.ID > 1<<31 {
		return errors.New("invalid id")
	}
	switch r.Op {
	case "unmount", "status":
		return nil
	case "mount":
	default:
		return errors.New("invalid op")
	}
	if err := ValidateServer(r.Server); err != nil {
		return err
	}
	if err := ValidateExport(r.Export); err != nil {
		return err
	}
	if err := ValidateVersion(r.Version); err != nil {
		return err
	}
	for _, o := range r.Options {
		if err := validateOption(o); err != nil {
			return err
		}
	}
	return nil
}
