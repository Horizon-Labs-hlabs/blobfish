package mount

import (
	"strings"
	"testing"
)

func TestValidateRequest(t *testing.T) {
	ok := Request{Op: "mount", ID: 3, Server: "nas.example.lan", Export: "/volume1/backup", Version: "4.2", Options: []string{"rsize=1048576", "sec=sys", "noatime"}}
	if err := ok.Validate(); err != nil {
		t.Fatal(err)
	}
	bad := []Request{
		{Op: "mount", ID: 0, Server: "nas", Export: "/x", Version: "4.2"},
		{Op: "exec", ID: 1},
		{Op: "mount", ID: 1, Server: "-oexec", Export: "/x", Version: "4.2"},
		{Op: "mount", ID: 1, Server: "nas;rm -rf /", Export: "/x", Version: "4.2"},
		{Op: "mount", ID: 1, Server: "nas", Export: "relative", Version: "4.2"},
		{Op: "mount", ID: 1, Server: "nas", Export: "/a/../etc", Version: "4.2"},
		{Op: "mount", ID: 1, Server: "nas", Export: "/a b", Version: "4.2"},
		{Op: "mount", ID: 1, Server: "nas", Export: "/x", Version: "3"},
		{Op: "mount", ID: 1, Server: "nas", Export: "/x", Version: "4.2", Options: []string{"suid"}},
		{Op: "mount", ID: 1, Server: "nas", Export: "/x", Version: "4.2", Options: []string{"exec"}},
		{Op: "mount", ID: 1, Server: "nas", Export: "/x", Version: "4.2", Options: []string{"soft"}},
		{Op: "mount", ID: 1, Server: "nas", Export: "/x", Version: "4.2", Options: []string{"rsize=1,exec"}},
		{Op: "mount", ID: 1, Server: "nas", Export: "/x", Version: "4.2", Options: []string{"sec=none"}},
	}
	for i, r := range bad {
		if err := r.Validate(); err == nil {
			t.Errorf("case %d accepted: %+v", i, r)
		}
	}
}

func TestBuildOptionsForcesSafety(t *testing.T) {
	o := BuildOptions("4.2", []string{"noatime"})
	for _, f := range []string{"vers=4.2", "nosuid", "nodev", "noexec", "hard", "noatime"} {
		if !strings.Contains(o, f) {
			t.Errorf("missing %s in %s", f, o)
		}
	}
}

func TestParseOptions(t *testing.T) {
	if _, err := ParseOptions("rsize=65536, wsize=65536,,nconnect=4"); err != nil {
		t.Fatal(err)
	}
	if _, err := ParseOptions("rsize=65536,dev"); err == nil {
		t.Fatal("dev accepted")
	}
}

func TestTargetConfined(t *testing.T) {
	if Target("/mnt/blobfish", 12) != "/mnt/blobfish/12" {
		t.Fatal("unexpected target")
	}
}

func TestHint(t *testing.T) {
	cases := map[string]string{
		"mount.nfs4: failed to prepare mount: No such device":            "modprobe",
		"mount.nfs4: access denied by server while mounting 1.2.3.4:/x": "Export",
		"mount.nfs4: Connection refused":                                 "2049",
		"mount.nfs4: Protocol not supported":                             "Version",
	}
	for out, want := range cases {
		if h := Hint(out); !strings.Contains(h, want) {
			t.Errorf("%q: hint %q lacks %q", out, h, want)
		}
	}
	if Hint("something else") != "" {
		t.Error("unexpected hint")
	}
}
