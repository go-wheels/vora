package protocol

import (
	"errors"
	"regexp"
	"strings"
)

// These directories are also the only CDN authorization scopes.
const (
	Original        = "original"
	VOD             = "vod"
	Cover           = "cover"
	MasterPlaylist  = "master.m3u8"
	VariantPlaylist = "index.m3u8"
)

var (
	prefixPattern = regexp.MustCompile(`^([A-Za-z0-9_-]+/)+$`)
	idPattern     = regexp.MustCompile(`^[0-9a-f]{32}$`)
	segmentFile   = regexp.MustCompile(`^[0-9]{6}\.ts$`)
)

// NormalizePrefix returns a non-root OSS directory. Reject ambiguous paths
// rather than cleaning them into a different application's namespace.
func NormalizePrefix(s string) (string, error) {
	if s == "" {
		return "vora/", nil
	}
	if !strings.HasSuffix(s, "/") {
		s += "/"
	}
	if len(s) > 128 || !prefixPattern.MatchString(s) {
		return "", errors.New("vora: invalid OSS prefix")
	}
	return s, nil
}

// ValidID checks an object, rendition or execution ID without the FC wire prefix.
func ValidID(id string) bool { return idPattern.MatchString(id) }

// Build relative keys from generated or validated IDs. The deployment prefix
// is applied once at the storage boundary, never stored in the database.
func OriginalKey(id string) string    { return Original + "/" + id }
func VODPrefix(version string) string { return VOD + "/" + version + "/" }
func CoverKey(version string) string  { return Cover + "/" + version + ".jpg" }
func ResultKey(id string) string      { return "task/" + id + ".json" }

// ParseMediaKey accepts only whole reclamation targets. Individual HLS files
// and private task results cannot be addressed by a media deletion job.
func ParseMediaKey(key string) (scope, ref string, ok bool) {
	scope, ref, ok = strings.Cut(key, "/")
	switch scope {
	case Original:
	case Cover:
		ref, ok = strings.CutSuffix(ref, ".jpg")
	case VOD:
		ref, ok = strings.CutSuffix(ref, "/")
	default:
		return "", "", false
	}
	if !ok || !ValidID(ref) {
		return "", "", false
	}
	return scope, ref, true
}

func OriginalID(key string) (string, bool) {
	scope, id, ok := ParseMediaKey(key)
	if !ok || scope != Original {
		return "", false
	}
	return id, true
}

// ParseVariantFile accepts only muxer outputs. The worker builds the master
// playlist itself. The same grammar bounds the objects eligible for cleanup.
func ParseVariantFile(name string) (index int, file string, ok bool) {
	dir, file, _ := strings.Cut(name, "/")
	if len(dir) != 2 || dir[0] != 'v' || dir[1] < '0' || dir[1] > '2' ||
		(file != VariantPlaylist && !segmentFile.MatchString(file)) {
		return 0, "", false
	}
	return int(dir[1] - '0'), file, true
}

func ValidVODFile(name string) bool {
	_, _, ok := ParseVariantFile(name)
	return ok || name == MasterPlaylist
}
