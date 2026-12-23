// Package media holds the stream model shared by the subcommands:
// language whitelist handling, commentary detection and cover-art rules.
package media

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/hranicka/mediatool/internal/probe"
)

// Languages without a real tag are always kept by the whitelist.
var untagged = map[string]bool{"": true, "und": true, "unknown": true}

var commentaryRe = regexp.MustCompile(`(?i)comment|director`)

// canonicalLang lowercases a tag and resolves any known ISO 639 alias
// (2-letter, 3-letter, bibliographic or English name) to its canonical
// code; unknown tags pass through lowercased.
func canonicalLang(tag string) string {
	t := strings.ToLower(strings.TrimSpace(tag))
	if code, ok := langAliases[t]; ok {
		return code
	}
	return t
}

// ExpandWhitelist normalizes the requested languages to their canonical
// codes without duplicates. Any ISO 639 alias spelling (2/3-letter,
// bibliographic, full English name) resolves to the same canonical code.
func ExpandWhitelist(langs []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, l := range langs {
		code := canonicalLang(l)
		if code == "" || seen[code] {
			continue
		}
		seen[code] = true
		out = append(out, code)
	}
	return out
}

// reservedLocal reports whether tag is an ISO 639-2 local-use code
// (qaa..qtz). Broadcasts tag the original/undefined audio with these
// (commonly "qaa"), so they carry no real language info and are always
// kept, like und.
func reservedLocal(tag string) bool {
	return len(tag) == 3 && tag[0] == 'q' &&
		tag[1] >= 'a' && tag[1] <= 't' &&
		tag[2] >= 'a' && tag[2] <= 'z'
}

// LangKept reports whether a stream's language tag passes the whitelist
// (all ISO 639 alias spellings and full English names compare equal;
// missing/und/unknown tags and reserved local-use codes always count as
// kept).
func LangKept(tag string, whitelist []string) bool {
	tag = canonicalLang(tag)
	if untagged[tag] || reservedLocal(tag) {
		return true
	}
	for _, w := range whitelist {
		if tag == canonicalLang(w) {
			return true
		}
	}
	return false
}

// LangMatches reports whether a stream's language tag equals one of the
// requested languages (ISO 639 aliases and full English names accepted).
// Unlike LangKept it does not treat missing/und tags as a match, so callers
// can distinguish an explicit language tag from a fallback.
func LangMatches(tag string, langs []string) bool {
	tag = canonicalLang(tag)
	if tag == "" || untagged[tag] {
		return false
	}
	for _, l := range langs {
		if tag == canonicalLang(l) {
			return true
		}
	}
	return false
}

// Commentary reports whether a track title marks it as a commentary track.
func Commentary(title string) bool {
	return commentaryRe.MatchString(title)
}

// IsCoverArt reports whether a video stream is cover art (mjpeg/png codec
// or the attached_pic disposition) that must never act as real video.
func IsCoverArt(s probe.Stream) bool {
	switch s.CodecName {
	case "mjpeg", "png":
		return true
	}
	return s.Disposition.AttachedPic == 1
}

// LangDisplay renders a language tag for human-readable plan lines
// (untagged tracks show as "none", bash parity).
func LangDisplay(tag string) string {
	if tag == "" {
		return "none"
	}
	return tag
}

// HumanBytes formats a byte count in IEC units (1024 base), mirroring
// numfmt --to=iec ("98K", "1.5G").
func HumanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	s := fmt.Sprintf("%.1f", float64(n)/float64(div))
	return strings.TrimSuffix(s, ".0") + string("KMGTPE"[exp])
}
