package s3fs

import (
	"fmt"
	"regexp"
	"strings"
)

// glob is a compiled path pattern: "*" matches within a segment, "?" one character,
// "**" any number of segments. Patterns are matched against the key relative to the job prefix.
type glob struct{ re *regexp.Regexp }

func compileGlob(p string) (*glob, error) {
	p = strings.TrimSpace(strings.TrimPrefix(p, "/"))
	if p == "" || len(p) > 1024 {
		return nil, fmt.Errorf("invalid pattern %q", p)
	}
	var b strings.Builder
	b.WriteString("^")
	for i := 0; i < len(p); i++ {
		c := p[i]
		switch c {
		case '*':
			if i+1 < len(p) && p[i+1] == '*' {
				i++
				if i+1 < len(p) && p[i+1] == '/' {
					i++
					b.WriteString("(?:.*/)?")
				} else {
					b.WriteString(".*")
				}
			} else {
				b.WriteString("[^/]*")
			}
		case '?':
			b.WriteString("[^/]")
		default:
			b.WriteString(regexp.QuoteMeta(string(c)))
		}
	}
	b.WriteString("$")
	re, err := regexp.Compile(b.String())
	if err != nil {
		return nil, fmt.Errorf("invalid pattern %q: %w", p, err)
	}
	return &glob{re: re}, nil
}

func (g *glob) match(s string) bool { return g.re.MatchString(s) }

// ValidatePatterns checks user-supplied patterns.
func ValidatePatterns(ps []string) error {
	for _, p := range ps {
		if _, err := compileGlob(p); err != nil {
			return err
		}
	}
	return nil
}
