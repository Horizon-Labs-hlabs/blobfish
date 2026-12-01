package s3fs

import (
	"strings"
	"testing"
)

func checkSafe(t *testing.T, enc string) {
	t.Helper()
	if enc == "" || enc == "." || enc == ".." || enc == SidecarName || strings.ContainsAny(enc, "/\x00") {
		t.Fatalf("unsafe encoding %q", enc)
	}
	for i := 0; i < len(enc); i++ {
		if enc[i] < 0x20 || enc[i] == 0x7f {
			t.Fatalf("control char in %q", enc)
		}
	}
}

func TestSegmentRoundTrip(t *testing.T) {
	for _, s := range []string{"", ".", "..", "...", "a", "100%", "%41", "%-", "%!", "x%!", ".blobfish-meta", ".blobfish-meta2", ".hidden", "ä ö ü 🐡", "tab\there", "nl\n", "\x00nul", "del\x7f", "a b c", "%"} {
		enc := EncodeSegment(s)
		checkSafe(t, enc)
		dec, err := DecodeSegment(enc)
		if err != nil || dec != s {
			t.Fatalf("%q -> %q -> %q (%v)", s, enc, dec, err)
		}
		dec2, err := DecodeSegment(enc + collisionSuffix)
		if err != nil || dec2 != s {
			t.Fatalf("collision suffix broke %q", s)
		}
	}
}

func TestDecodeRejects(t *testing.T) {
	for _, s := range []string{"", ".", "..", "a/b", "a\x00", "%", "%4", "%GG", "x\ny"} {
		if _, err := DecodeSegment(s); err == nil {
			t.Errorf("%q accepted", s)
		}
	}
}

func FuzzSegment(f *testing.F) {
	for _, s := range []string{"", ".", "a%b", ".blobfish-meta", "\x00"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		if strings.Contains(s, "/") {
			return
		}
		enc := EncodeSegment(s)
		checkSafe(t, enc)
		dec, err := DecodeSegment(enc)
		if err != nil || dec != s {
			t.Fatalf("%q -> %q -> %q (%v)", s, enc, dec, err)
		}
	})
}

func TestSafeTarName(t *testing.T) {
	segs := []string{EncodeSegment(".."), EncodeSegment("ok"), EncodeSegment(""), EncodeSegment("a\x01")}
	got := SafeTarName(segs)
	if strings.Contains(got, "../") || strings.HasPrefix(got, "/") || strings.Contains(got, "\x01") {
		t.Fatalf("unsafe tar name %q", got)
	}
	if !strings.Contains(got, "/ok/") {
		t.Fatalf("normal segment not decoded: %q", got)
	}
}

func TestGlob(t *testing.T) {
	cases := []struct {
		p, s string
		want bool
	}{
		{"*.tmp", "a.tmp", true},
		{"*.tmp", "dir/a.tmp", false},
		{"**/*.tmp", "dir/sub/a.tmp", true},
		{"**/*.tmp", "a.tmp", true},
		{"cache/**", "cache/x/y", true},
		{"cache/**", "cachex/y", false},
		{"logs/2026-??-*.log", "logs/2026-01-x.log", true},
		{"a+b(c)", "a+b(c)", true},
	}
	for _, c := range cases {
		g, err := compileGlob(c.p)
		if err != nil {
			t.Fatal(err)
		}
		if g.match(c.s) != c.want {
			t.Errorf("%q vs %q: want %v", c.p, c.s, c.want)
		}
	}
}
