// Package vora embeds private media management into a Go HTTP application.
package vora

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"path"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-wheels/vora/internal/aliyun"
	"github.com/go-wheels/vora/internal/protocol"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type OSSConfig = aliyun.OSSConfig
type FCConfig = aliyun.FCConfig
type Part = protocol.Part
type SignedPart = protocol.SignedPart

// MediaKind describes the original content identified by the worker.
type MediaKind = protocol.MediaKind

const (
	KindFile  = protocol.KindFile
	KindAudio = protocol.KindAudio
	KindVideo = protocol.KindVideo
)

// Config contains the host dependencies, deployment settings and optional limits.
type Config struct {
	// DB is the host's connection pool. The host owns its lifetime.
	DB         *pgxpool.Pool
	OSS        OSSConfig
	FC         FCConfig
	CDN        CDNConfig
	Authorizer Authorizer
	// BasePath is the HTTP mount path. Defaults to /media. Use / for a stripped prefix.
	BasePath string
	// Profile identifies the deployed transcoding recipe. Defaults to hls-v5.
	Profile string
	Logger  *slog.Logger

	MaxBytes          int64 // Maximum file size in bytes. Defaults to 5 GiB.
	PartSize          int64 // Target part size in bytes. Defaults to 8 MiB.
	SpaceQuotaBytes   int64 // Assets (including trash) plus reservations. Zero disables the quota.
	MaxOpenUploads    int   // Per principal in one space. Defaults to 20.
	MaxProofs         int   // Concurrent proofs across all spaces. Defaults to 8.
	MaxProofsPerHour  int   // Per principal in one space. Defaults to 100.
	ProofBytesPerHour int64 // Per principal in one space. Defaults to 50 GiB.

	UploadTTL    time.Duration // Defaults to 24 hours.
	TrashTTL     time.Duration // Defaults to 30 days.
	PollInterval time.Duration // Idle and initial task polling interval. Defaults to 2 seconds.
}

type cloud interface {
	Initiate(context.Context, string) (string, error)
	SignPart(context.Context, string, string, int, int64, time.Duration) (SignedPart, error)
	Parts(context.Context, string, string) ([]Part, error)
	Complete(context.Context, string, string, []Part) error
	Head(context.Context, string) (int64, error)
	Abort(context.Context, string, string) error
	Delete(context.Context, string) error
	Submit(context.Context, protocol.Task) error
	Poll(context.Context, protocol.Task) (*protocol.Result, error)
	DeleteResult(context.Context, string) error
}

// Media manages uploads, assets and background jobs for the host.
type Media struct {
	cfg        Config
	cloud      cloud
	jobsReady  chan struct{}
	sweepReady chan struct{}
}

// New configures the host without executing migrations or starting workers.
func New(c Config) (*Media, error) {
	backend, err := aliyun.New(c.OSS, c.FC)
	if err != nil {
		return nil, err
	}
	return newMedia(c, backend)
}
func newMedia(c Config, backend cloud) (*Media, error) {
	if c.DB == nil || c.Authorizer == nil || backend == nil {
		return nil, errors.New("vora: DB, cloud and Authorizer required")
	}
	if err := c.CDN.validate(); err != nil {
		return nil, err
	}
	prefix, err := protocol.NormalizePrefix(c.OSS.Prefix)
	if err != nil {
		return nil, err
	}
	c.OSS.Prefix = prefix
	if c.Profile == "" {
		c.Profile = protocol.DefaultProfile
	}
	if !protocol.ValidProfile(c.Profile) {
		return nil, errors.New("vora: invalid transcoding profile")
	}
	if c.BasePath == "" {
		c.BasePath = "/media"
	}
	// A root mount has no prefix in a ServeMux pattern.
	c.BasePath = strings.TrimSuffix(c.BasePath, "/")
	if c.BasePath != "" && !validBasePath(c.BasePath) {
		return nil, errors.New("vora: invalid base path")
	}
	if c.MaxBytes == 0 {
		c.MaxBytes = 5 << 30
	}
	if c.PartSize == 0 {
		c.PartSize = 8 << 20
	}
	if c.ProofBytesPerHour == 0 {
		c.ProofBytesPerHour = 50 << 30
	}
	if c.MaxProofs == 0 {
		c.MaxProofs = 8
	}
	if c.MaxProofsPerHour == 0 {
		c.MaxProofsPerHour = 100
	}
	if c.MaxOpenUploads == 0 {
		c.MaxOpenUploads = 20
	}
	if c.UploadTTL == 0 {
		c.UploadTTL = 24 * time.Hour
	}
	if c.TrashTTL == 0 {
		c.TrashTTL = 30 * 24 * time.Hour
	}
	if c.PollInterval == 0 {
		c.PollInterval = 2 * time.Second
	}
	if c.Logger == nil {
		c.Logger = slog.Default()
	}
	if c.MaxBytes < 1 || c.MaxBytes > 10000*(5<<30) || c.PartSize < 100<<10 || c.PartSize > 5<<30 ||
		c.UploadTTL < time.Minute || c.TrashTTL < 0 || c.PollInterval <= 0 || c.SpaceQuotaBytes < 0 ||
		c.MaxProofs < 1 || c.MaxProofsPerHour < 1 || c.ProofBytesPerHour < 1 || c.MaxOpenUploads < 1 {
		return nil, errors.New("vora: invalid limits")
	}
	return &Media{cfg: c, cloud: backend, jobsReady: make(chan struct{}, 1), sweepReady: make(chan struct{}, 1)}, nil
}

func (m *Media) tx(ctx context.Context, fn func(pgx.Tx) error) error {
	return inTx(ctx, m.cfg.DB, fn)
}

func inTx(ctx context.Context, pool *pgxpool.Pool, fn func(pgx.Tx) error) error {
	return pgx.BeginTxFunc(ctx, pool, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, fn)
}
func random(n int) string { b := make([]byte, n); rand.Read(b); return hex.EncodeToString(b) }
func id() string          { return random(16) }
func validBasePath(s string) bool {
	return strings.HasPrefix(s, "/") && s != "/" && path.Clean(s) == s &&
		!strings.ContainsAny(s, " \t\r\n?%#{}\\") && validText(s, 512)
}

func validText(s string, max int) bool {
	return validField(s, max) && strings.TrimSpace(s) != ""
}
func validField(s string, max int) bool {
	return len(s) <= max && utf8.ValidString(s) && !strings.ContainsRune(s, 0)
}
func isHex(s string, n int) bool {
	if len(s) != n {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil && s == strings.ToLower(s)
}

// Error reports an API failure. References contains only visible conflicts.
type Error struct {
	Status     int         `json:"-"`
	Code       string      `json:"code"`
	Message    string      `json:"message"`
	References []Reference `json:"references,omitempty"`
}

func (e *Error) Error() string { return fmt.Sprintf("vora: %s (%s)", e.Message, e.Code) }
func problem(status int, code, msg string) *Error {
	return &Error{Status: status, Code: code, Message: msg}
}

var (
	errForbidden = problem(http.StatusForbidden, "forbidden", "access denied")
	errNotFound  = problem(404, "not_found", "resource not found")
	errExpired   = problem(http.StatusGone, "expired", "upload expired")
	errInvalid   = problem(400, "invalid_request", "invalid request")
	errState     = problem(409, "invalid_state", "operation not allowed in current state")
	errLimit     = problem(429, "limit", "quota exceeded")
	errCloud     = problem(503, "cloud_unavailable", "temporary cloud failure")
)
