package vora

import (
	"context"
	"crypto/hmac"
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/go-wheels/vora/internal/db"
	"github.com/go-wheels/vora/internal/protocol"
	"github.com/jackc/pgx/v5"
)

type CDNConfig struct {
	// Host is a bare hostname. Vora reserves only /<OSSConfig.Prefix> on it.
	Host   string
	KeyID  string
	Secret string `json:"-"`
	// Set both for domains that also require Alibaba Cloud Type A URL
	// signing. TypeATTL must match the domain's validity period.
	TypeAKey string `json:"-"`
	TypeATTL time.Duration
}
type Ticket struct {
	URL       string    `json:"url"`
	ExpiresAt time.Time `json:"expiresAt"`
}

var hostPattern = regexp.MustCompile(`^(?:[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?[.])+[a-z]{2,63}$`)
var keyPattern = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,32}$`)
var secretPattern = regexp.MustCompile(`^[a-zA-Z0-9_-]{32,128}$`)
var typeAKeyPattern = regexp.MustCompile(`^[a-zA-Z0-9]{6,128}$`)

func (c CDNConfig) validate() error {
	// Report the field, never its value. Even public fields may contain a
	// credential by mistake.
	switch {
	case len(c.Host) > 253 || !hostPattern.MatchString(c.Host):
		return errors.New("vora: CDN.Host must be a lowercase hostname without a scheme, port or path")
	case !keyPattern.MatchString(c.KeyID):
		return errors.New("vora: CDN.KeyID must be 1-32 characters from [A-Za-z0-9_-]")
	case c.Secret == "":
		return errors.New("vora: CDN.Secret is required for HMAC signing")
	case !secretPattern.MatchString(c.Secret):
		return errors.New("vora: CDN.Secret must be 32-128 characters from [A-Za-z0-9_-]")
	case c.KeyID == c.Secret:
		return errors.New("vora: CDN.Secret must differ from the public CDN.KeyID")
	}
	if c.TypeAKey != "" || c.TypeATTL != 0 {
		switch {
		case c.TypeAKey == "":
			return errors.New("vora: CDN.TypeAKey is required when CDN.TypeATTL is set")
		case !typeAKeyPattern.MatchString(c.TypeAKey):
			return errors.New("vora: CDN.TypeAKey must be 6-128 ASCII letters or digits")
		case c.TypeAKey == c.Secret || c.TypeAKey == c.KeyID:
			return errors.New("vora: CDN.TypeAKey must differ from CDN.Secret and CDN.KeyID")
		case c.TypeATTL <= 0 || c.TypeATTL%time.Second != 0:
			return errors.New("vora: CDN.TypeATTL must be a positive whole number of seconds")
		}
	}
	return nil
}

func (c CDNConfig) signature(exp, prefix, scope, signedRef string) string {
	mac := hmac.New(sha256.New, []byte(c.Secret))
	mac.Write([]byte(strings.Join([]string{c.Host, "v1", c.KeyID, exp, prefix, scope, signedRef}, "|")))
	return hex.EncodeToString(mac.Sum(nil))
}

// Type A requires MD5 over the entire public path, including the Vora
// HMAC. The Type A timestamp is the issue time, not the ticket expiry.
func (c CDNConfig) typeAAuth(path string, now time.Time, nonce string) (string, error) {
	fields := strconv.FormatInt(now.Unix(), 10) + "-" + nonce + "-0"
	h := md5.New()
	if _, err := h.Write([]byte(path + "-" + fields + "-" + c.TypeAKey)); err != nil {
		return "", err // MD5 may be disabled in FIPS-only mode.
	}
	return fields + "-" + hex.EncodeToString(h.Sum(nil)), nil
}

// The public and origin paths use the same reserved directory. The edge
// checks the configured prefix before accepting a ticket or looking in cache.
func (c CDNConfig) sign(a Asset, purpose, prefix string, now time.Time) (Ticket, error) {
	ttl := 30 * time.Minute
	var scope, signedRef, resource string
	switch purpose {
	case "download":
		ref, ok := protocol.OriginalID(a.key)
		if !ok {
			return Ticket{}, errState
		}
		// An asset owns its download name. The shared object and cache key do not.
		tail := "/" + hex.EncodeToString([]byte(downloadName(a.Name)))
		scope, signedRef, resource = protocol.Original, ref+tail, a.key+tail
	case "cover":
		if a.Kind != KindVideo || !protocol.ValidID(a.version) {
			return Ticket{}, errState
		}
		scope, signedRef, resource = protocol.Cover, a.version, protocol.CoverKey(a.version)
	case "play":
		if !a.Kind.Playable() || !protocol.ValidID(a.version) {
			return Ticket{}, errState
		}
		scope, signedRef, resource = protocol.VOD, a.version, protocol.VODPrefix(a.version)+protocol.MasterPlaylist
		ttl = min(6*time.Hour, max(time.Hour, time.Duration(a.Duration*2)*time.Second+15*time.Minute))
	default:
		return Ticket{}, errInvalid
	}
	if a.State != "ready" || !a.Kind.Valid() {
		return Ticket{}, errState
	}
	if c.TypeAKey != "" {
		ttl = min(ttl, c.TypeATTL)
	}
	exp := now.Add(ttl).UTC().Truncate(time.Second)
	seconds := strconv.FormatInt(exp.Unix(), 10)
	sig := c.signature(seconds, prefix, scope, signedRef)
	path := "/" + prefix + "v1/" + c.KeyID + "/" + seconds + "/" + sig + "/" + resource
	if c.TypeAKey != "" {
		auth, err := c.typeAAuth(path, now, id())
		if err != nil {
			return Ticket{}, err
		}
		path += "?auth_key=" + auth
	}
	return Ticket{URL: "https://" + c.Host + path, ExpiresAt: exp}, nil
}

// Authorize issues a bearer URL restricted to one content version and purpose.
func (m *Media) Authorize(ctx context.Context, assetID string, purpose Action) (Ticket, error) {
	if purpose != ActionPlay && purpose != ActionCover && purpose != ActionDownload {
		return Ticket{}, errInvalid
	}
	p, err := m.principal(ctx)
	if err != nil {
		return Ticket{}, err
	}
	// Check the immutable authorization target first. Read the current state
	// and version only after the host has finished deciding access.
	t, err := m.accessTarget(ctx, db.New(m.cfg.DB), p, assetID, purpose)
	if err != nil {
		return Ticket{}, err
	}
	row, err := db.New(m.cfg.DB).GetDeliveryAsset(ctx, db.GetDeliveryAssetParams{Space: p.Space, ID: assetID, OwnerID: t.OwnerID})
	if errors.Is(err, pgx.ErrNoRows) {
		return Ticket{}, errNotFound
	}
	if err != nil {
		return Ticket{}, err
	}
	a := Asset{
		Name: row.Name, offline: row.Offline, trashed: row.TrashedAt, key: row.ObjectKey,
		Kind: MediaKind(row.Kind), Duration: row.Duration, version: row.Version,
	}
	a.State = a.state()
	return m.cfg.CDN.sign(a, string(purpose), m.cfg.OSS.Prefix, time.Now())
}
