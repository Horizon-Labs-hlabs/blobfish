// Package s3fs exposes an S3 bucket/prefix as a kopia fs.Directory tree so it can be
// snapshotted with kopia's deduplicating uploader, and provides the reverse mapping
// for restores.
package s3fs

import (
	"errors"
	"strings"
)

// SidecarName is the per-directory metadata file stored in snapshots.
const SidecarName = ".blobfish-meta"

// collisionSuffix marks an object whose name collides with a "directory" (common prefix)
// of the same name, e.g. objects "a/b" and "a/b/c" both existing.
const collisionSuffix = "%!"

// emptySegment encodes an empty key segment (keys like "a//b").
const emptySegment = "%-"

// EncodeSegment maps one S3 key segment (between '/') to a safe entry name.
//
// The encoding is reversible and guarantees that the result is never empty, ".", "..",
// never contains '/', NUL or other control characters, and never equals SidecarName.
// '%' is the escape character.
func EncodeSegment(seg string) string {
	if seg == "" {
		return emptySegment
	}
	var b strings.Builder
	for i := 0; i < len(seg); i++ {
		c := seg[i]
		switch {
		case c == '%' || c < 0x20 || c == 0x7f:
			b.WriteByte('%')
			b.WriteByte(hexd[c>>4])
			b.WriteByte(hexd[c&0xf])
		case c == '.' && i == 0 && (seg == "." || seg == ".." || strings.HasPrefix(seg, SidecarName)):
			b.WriteString("%2E")
		default:
			b.WriteByte(c)
		}
	}
	return b.String()
}

const hexd = "0123456789ABCDEF"

// ErrBadName is returned for entry names that are not valid encodings.
var ErrBadName = errors.New("invalid encoded entry name")

// DecodeSegment reverses EncodeSegment (including the collision suffix).
func DecodeSegment(name string) (string, error) {
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\x00") {
		return "", ErrBadName
	}
	name = strings.TrimSuffix(name, collisionSuffix)
	if name == emptySegment {
		return "", nil
	}
	var b strings.Builder
	for i := 0; i < len(name); i++ {
		c := name[i]
		if c != '%' {
			if c < 0x20 || c == 0x7f {
				return "", ErrBadName
			}
			b.WriteByte(c)
			continue
		}
		if i+2 >= len(name) {
			return "", ErrBadName
		}
		hi, lo := unhex(name[i+1]), unhex(name[i+2])
		if hi < 0 || lo < 0 {
			return "", ErrBadName
		}
		b.WriteByte(byte(hi<<4 | lo)) //nolint:gosec // two hex digits, 0-255
		i += 2
	}
	return b.String(), nil
}

func unhex(c byte) int {
	switch {
	case c >= '0' && c <= '9':
		return int(c - '0')
	case c >= 'A' && c <= 'F':
		return int(c-'A') + 10
	case c >= 'a' && c <= 'f':
		return int(c-'a') + 10
	}
	return -1
}

// DecodePath decodes a slash-separated path of encoded segments into the S3 key suffix.
func DecodePath(encoded []string) (string, error) {
	parts := make([]string, len(encoded))
	for i, e := range encoded {
		d, err := DecodeSegment(e)
		if err != nil {
			return "", err
		}
		parts[i] = d
	}
	return strings.Join(parts, "/"), nil
}

// SplitPath splits an encoded snapshot path ("a/b/c") into validated segments.
func SplitPath(p string) ([]string, error) {
	p = strings.Trim(p, "/")
	if p == "" {
		return nil, nil
	}
	segs := strings.Split(p, "/")
	for _, s := range segs {
		if _, err := DecodeSegment(s); err != nil {
			return nil, err
		}
	}
	return segs, nil
}

// SafeTarName returns a path safe to use inside a tar archive: segments that would be
// dangerous or ambiguous on a local filesystem keep their encoded form.
func SafeTarName(encoded []string) string {
	out := make([]string, len(encoded))
	for i, e := range encoded {
		d, err := DecodeSegment(e)
		if err != nil || d == "" || d == "." || d == ".." || strings.ContainsAny(d, "\\\x00") || hasControl(d) {
			out[i] = e
		} else {
			out[i] = d
		}
	}
	return strings.Join(out, "/")
}

func hasControl(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] == 0x7f {
			return true
		}
	}
	return false
}
