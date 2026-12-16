package vora

import (
	"path"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Keep the same filename on all hosts, including when the client uses Windows.
var deviceName = regexp.MustCompile(`(?i)^(con|prn|aux|nul|conin\$|conout\$|com[0-9¹²³]|lpt[0-9¹²³])$`)

// downloadName produces one filename component for Content-Disposition.
func downloadName(name string) string {
	name = name[strings.LastIndexAny(name, `/\`)+1:]
	name = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.In(r, unicode.Cf, unicode.Zl, unicode.Zp) || strings.ContainsRune(`<>:"|?*`, r) {
			return '_'
		}
		return r
	}, name)
	name = strings.TrimFunc(name, trimNameEdge)
	if name == "" {
		return "download"
	}
	// Truncation can expose a reserved name, e.g. CON followed by spaces.
	name = limitName(name)
	base, _, _ := strings.Cut(name, ".")
	if deviceName.MatchString(strings.TrimSpace(base)) {
		return limitName("_" + name)
	}
	return name
}

func trimNameEdge(r rune) bool { return r == '.' || unicode.IsSpace(r) }

// Bound the signed hex segment in vora.es without splitting a UTF-8 rune.
func limitName(name string) string {
	const maxBytes = 180
	if len(name) <= maxBytes {
		return name
	}
	ext := path.Ext(name)
	if len(ext) > 16 {
		ext = ""
	}
	n := maxBytes - len(ext)
	for !utf8.RuneStart(name[n]) {
		n--
	}
	return strings.TrimRightFunc(name[:n], trimNameEdge) + ext
}
