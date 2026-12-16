// Package protocol contains the wire contract shared by the host and FC.
package protocol

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"hash"
	"io"
	"regexp"
	"strings"
	"unicode/utf8"
)

// MediaKind is determined by probing the sealed source, never by its filename.
type MediaKind string

const (
	KindFile  MediaKind = "file"
	KindAudio MediaKind = "audio"
	KindVideo MediaKind = "video"
)

func (k MediaKind) Playable() bool { return k == KindAudio || k == KindVideo }
func (k MediaKind) Valid() bool    { return k == KindFile || k.Playable() }

func ValidAudio(sampleRate, channels int) bool {
	return sampleRate > 0 && sampleRate <= 384000 && channels > 0 && channels <= 32
}

type Part struct {
	Number int    `json:"number"`
	ETag   string `json:"etag"`
	Size   int64  `json:"size"`
}
type SignedPart struct {
	Number  int               `json:"number"`
	URL     string            `json:"url"`
	Headers map[string]string `json:"headers"`
}
type Task struct {
	ID        string    `json:"id"`
	Kind      string    `json:"kind"`
	MediaKind MediaKind `json:"mediaKind,omitempty"`
	Profile   string    `json:"profile,omitempty"`
	Prefix    string    `json:"prefix"`
	Key       string    `json:"key"`
	Version   string    `json:"version,omitempty"`
	Nonce     string    `json:"nonce,omitempty"`
	Proof     string    `json:"proof,omitempty"`
	Size      int64     `json:"size"`
}

var digest = regexp.MustCompile(`^[0-9a-f]{64}$`)

// DefaultProfile identifies the encoding recipe shared by the host and FC.
const DefaultProfile = "hls-v4"

func ValidProfile(s string) bool {
	return len(s) <= 128 && utf8.ValidString(s) && !strings.ContainsRune(s, 0) && strings.TrimSpace(s) != ""
}

// ValidInput checks the same sealed source and task parameters at both ends
// of an invocation. Each deployment checks its own prefix and function role.
func (t Task) ValidInput() bool {
	if _, ok := OriginalID(t.Key); !ok || !ValidID(t.ID) || t.Size <= 0 || t.Size > 10000*(5<<30) {
		return false
	}
	switch t.Kind {
	case "verify":
		return t.Profile == "" && t.MediaKind == "" && t.Version == "" && t.Nonce == "" && t.Proof == ""
	case "prove":
		return t.Profile == "" && t.MediaKind == "" && t.Version == "" && digest.MatchString(t.Nonce) && digest.MatchString(t.Proof)
	case "transcode":
		return ValidProfile(t.Profile) && t.MediaKind.Playable() && t.Version == t.ID && t.Nonce == "" && t.Proof == ""
	}
	return false
}

type Result struct {
	ID          string    `json:"id"`
	Error       string    `json:"error,omitempty"`
	SHA256      string    `json:"sha256,omitempty"`
	Secret      string    `json:"secret,omitempty"`
	MIME        string    `json:"mime,omitempty"`
	Valid       bool      `json:"valid,omitempty"`
	Kind        MediaKind `json:"kind,omitempty"`
	SampleRate  int       `json:"sampleRate,omitempty"`
	Channels    int       `json:"channels,omitempty"`
	Size        int64     `json:"size,omitempty"`
	OutputBytes int64     `json:"outputBytes,omitempty"`
	ElapsedMS   int64     `json:"elapsedMs,omitempty"`
	Duration    float64   `json:"duration,omitempty"`
	Width       int       `json:"width,omitempty"`
	Height      int       `json:"height,omitempty"`
}

func candidate(size int64) hash.Hash {
	h := sha256.New()
	h.Write([]byte("vora/v1/candidate\x00"))
	h.Write(binary.BigEndian.AppendUint64(nil, uint64(size)))
	return h
}

func readExact(w io.Writer, r io.Reader, size int64) error {
	n, err := io.Copy(w, io.LimitReader(r, size+1))
	if err != nil {
		return err
	}
	if n != size {
		return errors.New("source size mismatch")
	}
	return nil
}

// Fingerprint is run only against the sealed source. The second digest is private.
func Fingerprint(r io.Reader, size int64) (digest, secret string, err error) {
	d, s := sha256.New(), candidate(size)
	if err = readExact(io.MultiWriter(d, s), r, size); err != nil {
		return
	}
	return hex.EncodeToString(d.Sum(nil)), hex.EncodeToString(s.Sum(nil)), nil
}

func Index(secret string) string {
	b, err := hex.DecodeString(secret)
	if err != nil || len(b) != 32 {
		return ""
	}
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// CheckTag rejects invalid candidates before any FC work. It never grants access.
func CheckTag(secret, nonce, proof, tag string) bool {
	key, e1 := hex.DecodeString(secret)
	n, e2 := hex.DecodeString(nonce)
	p, e3 := hex.DecodeString(proof)
	t, e4 := hex.DecodeString(tag)
	if e1 != nil || e2 != nil || e3 != nil || e4 != nil || len(key) != 32 || len(n) != 32 || len(p) != 32 || len(t) != 32 {
		return false
	}
	m := hmac.New(sha256.New, key)
	m.Write(n)
	m.Write(p)
	return hmac.Equal(m.Sum(nil), t)
}

func Prove(r io.Reader, size int64, nonce, proof string) (bool, error) {
	n, e1 := hex.DecodeString(nonce)
	p, e2 := hex.DecodeString(proof)
	if e1 != nil || e2 != nil || len(n) != 32 || len(p) != 32 {
		return false, nil
	}
	m := hmac.New(sha256.New, n)
	if err := readExact(m, r, size); err != nil {
		return false, err
	}
	return hmac.Equal(m.Sum(nil), p), nil
}
