package vora

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/go-wheels/vora/internal/db"
	"github.com/go-wheels/vora/internal/protocol"
	"github.com/jackc/pgx/v5"
)

// UploadRequest reserves space for a new original. The worker identifies its format.
type UploadRequest struct {
	// RequestID is an optional random 128-bit lowercase hex key for idempotent creation.
	RequestID string `json:"requestId,omitempty"`
	Name      string `json:"name"`
	Size      int64  `json:"size"`
	SkipProof bool   `json:"skipProof"`
}

// UploadProof binds an ownership proof to the session challenge.
type UploadProof struct {
	Index string `json:"index"`
	Proof string `json:"proof"`
	Tag   string `json:"tag"`
}

// Upload describes the current principal's upload session. AssetID is set after ingest.
type Upload struct {
	ID        string    `json:"id"`
	Nonce     string    `json:"nonce"`
	Size      int64     `json:"size"`
	PartSize  int64     `json:"partSize"`
	State     string    `json:"state"`
	AssetID   string    `json:"assetId,omitempty"`
	Error     string    `json:"error,omitempty"`
	Retryable bool      `json:"retryable,omitempty"`
	ExpiresAt time.Time `json:"expiresAt"`
}

// Private fields, including the candidate index, never cross the Go API.
type uploadRow struct {
	Upload
	space, owner, key, multipartID, receipt string
	created                                 time.Time
}

func (u uploadRow) public() Upload {
	if u.State != "challenge" {
		u.Nonce = ""
	}
	return u.Upload
}
func (u Upload) count() int         { return int((u.Size + u.PartSize - 1) / u.PartSize) }
func (u Upload) length(n int) int64 { return min(u.PartSize, u.Size-int64(n-1)*u.PartSize) }

func uploadFrom(r db.GetOwnedUploadRow) uploadRow {
	return uploadRow{
		Upload: Upload{
			ID: r.ID, Nonce: r.Nonce, Size: r.Size, PartSize: r.PartSize, State: r.State,
			AssetID: r.AssetID, Error: r.Error, Retryable: r.Retryable, ExpiresAt: r.ExpiresAt,
		},
		space: r.Space, owner: r.OwnerID, key: r.ObjectKey, multipartID: r.UploadID,
		receipt: r.ProofReceipt, created: r.CreatedAt,
	}
}

func (m *Media) uploadPrincipal(ctx context.Context) (Principal, error) {
	p, err := m.principal(ctx)
	if err != nil {
		return Principal{}, err
	}
	if !m.allowed(ctx, p, ActionUpload, Target{}) {
		return Principal{}, errForbidden
	}
	return p, nil
}

func (m *Media) uploadScope(ctx context.Context, uploadID string) (db.GetOwnedUploadParams, error) {
	p, err := m.uploadPrincipal(ctx)
	if err != nil {
		return db.GetOwnedUploadParams{}, err
	}
	if !protocol.ValidID(uploadID) {
		return db.GetOwnedUploadParams{}, errNotFound
	}
	return db.GetOwnedUploadParams{ID: uploadID, Space: p.Space, OwnerID: p.ID}, nil
}

func (m *Media) ownUpload(ctx context.Context, uploadID string) (uploadRow, error) {
	params, err := m.uploadScope(ctx, uploadID)
	if err != nil {
		return uploadRow{}, err
	}
	return checkedUpload(db.New(m.cfg.DB).GetOwnedUpload(ctx, params))
}

// Authorize before taking a connection. The lock query enforces the same
// principal and space, even if the upload changed while authorization ran.
func (m *Media) changeUpload(ctx context.Context, uploadID string, fn func(pgx.Tx, uploadRow) error) error {
	params, err := m.uploadScope(ctx, uploadID)
	if err != nil {
		return err
	}
	return m.tx(ctx, func(tx pgx.Tx) error {
		row, err := db.New(tx).LockOwnedUpload(ctx, db.LockOwnedUploadParams(params))
		u, err := checkedUpload(db.GetOwnedUploadRow(row), err)
		if err != nil {
			return err
		}
		return fn(tx, u)
	})
}

func checkedUpload(row db.GetOwnedUploadRow, err error) (uploadRow, error) {
	if errors.Is(err, pgx.ErrNoRows) {
		return uploadRow{}, errNotFound
	}
	if err != nil {
		return uploadRow{}, err
	}
	u := uploadFrom(row)
	if u.ExpiresAt.Before(time.Now()) && (u.Retryable || u.State == "challenge" || u.State == "uploading" || u.State == "proving") {
		return uploadRow{}, errExpired
	}
	return u, nil
}

// StartUpload reserves capacity without contacting OSS until the first part is signed.
func (m *Media) StartUpload(ctx context.Context, req UploadRequest) (Upload, error) {
	p, err := m.uploadPrincipal(ctx)
	if err != nil {
		return Upload{}, err
	}
	if !validText(req.Name, 512) || req.Size < 1 || req.Size > m.cfg.MaxBytes || req.RequestID != "" && !protocol.ValidID(req.RequestID) {
		return Upload{}, errInvalid
	}
	var u Upload
	err = m.tx(ctx, func(tx pgx.Tx) error {
		if err := m.lockReservations(ctx, tx, p.Space, p.ID); err != nil {
			return err
		}
		q := db.New(tx)
		// Resolve a replay before capacity checks. Its own live reservation may
		// already account for the principal's last slot or the space's last byte.
		if req.RequestID != "" {
			previous, err := q.GetUploadRequest(ctx, db.GetUploadRequestParams{Space: p.Space, OwnerID: p.ID, RequestID: req.RequestID})
			if err == nil {
				if previous.Size != req.Size || previous.Name != req.Name || previous.SkipProof != req.SkipProof {
					return problem(409, "request_mismatch", "upload request parameters changed")
				}
				existing, err := checkedUpload(q.GetOwnedUpload(ctx, db.GetOwnedUploadParams{ID: previous.ID, Space: p.Space, OwnerID: p.ID}))
				u = existing.public()
				return err
			}
			if !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
		}
		if err := m.checkCapacity(ctx, tx, p.Space, p.ID, req.Size); err != nil {
			return err
		}
		u = Upload{ID: id(), Size: req.Size, PartSize: max(m.cfg.PartSize, (req.Size+9999)/10000), Nonce: random(32), State: "challenge", ExpiresAt: time.Now().UTC().Add(m.cfg.UploadTTL).Truncate(time.Microsecond)}
		if req.SkipProof {
			u.State = "uploading"
			u.Nonce = ""
		}
		return q.CreateUpload(ctx, db.CreateUploadParams{
			RequestID: req.RequestID, SkipProof: req.SkipProof,
			ID: u.ID, Space: p.Space, OwnerID: p.ID, Name: req.Name, Size: u.Size,
			PartSize: u.PartSize, State: u.State, Nonce: u.Nonce,
			ObjectKey: protocol.OriginalKey(id()), ExpiresAt: u.ExpiresAt,
		})
	})
	if err != nil {
		return Upload{}, err
	}
	return u, nil
}

// GetUpload returns the current principal's session, omitting consumed challenges.
func (m *Media) GetUpload(ctx context.Context, uploadID string) (Upload, error) {
	u, err := m.ownUpload(ctx, uploadID)
	return u.public(), err
}

// ProveUpload consumes the challenge once. Only a positive FC verdict can attach a blob.
func (m *Media) ProveUpload(ctx context.Context, uploadID string, v UploadProof) (Upload, error) {
	if !isHex(v.Index, 64) || !isHex(v.Tag, 64) || !isHex(v.Proof, 64) {
		return Upload{}, errInvalid
	}
	var queued bool
	err := m.changeUpload(ctx, uploadID, func(tx pgx.Tx, u uploadRow) error {
		sum := sha256.Sum256([]byte(v.Index + v.Proof + v.Tag))
		receipt := hex.EncodeToString(sum[:])
		if u.State != "challenge" {
			if u.receipt == receipt {
				return nil
			}
			return errState
		}
		q := db.New(tx)
		candidate, err := q.FindProofCandidate(ctx, db.FindProofCandidateParams{Candidate: v.Index, Size: u.Size})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if candidate.Secret == "" {
			candidate.Secret = strings.Repeat("0", 64)
		}
		match := protocol.CheckTag(candidate.Secret, u.Nonce, v.Proof, v.Tag) && candidate.ID != "" && time.Since(u.created) < 30*time.Minute
		if match {
			if err = q.LockProofBudget(ctx); err != nil {
				return err
			}
			budget, err := q.GetProofBudget(ctx, db.GetProofBudgetParams{Space: u.space, OwnerID: u.owner})
			if err != nil {
				return err
			}
			match = budget.Running < int64(m.cfg.MaxProofs) && budget.Attempts < int64(m.cfg.MaxProofsPerHour) &&
				budget.UsedBytes <= m.cfg.ProofBytesPerHour-u.Size
		}
		if !match {
			return q.SkipUploadProof(ctx, db.SkipUploadProofParams{ID: uploadID, Expected: v.Index, ProofReceipt: receipt})
		}
		if err = q.StartUploadProof(ctx, db.StartUploadProofParams{
			ID: uploadID, Proof: v.Proof, CandidateBlob: candidate.ID, Expected: v.Index, ProofReceipt: receipt,
		}); err != nil {
			return err
		}
		queued = true
		return enqueue(ctx, tx, "prove", uploadID)
	})
	if err != nil {
		return Upload{}, err
	}
	if queued {
		m.wakeJobs()
	}
	return m.GetUpload(ctx, uploadID)
}

// ListParts returns the parts OSS has accepted for the session.
func (m *Media) ListParts(ctx context.Context, uploadID string) ([]Part, error) {
	u, err := m.ownUpload(ctx, uploadID)
	if err != nil {
		return nil, err
	}
	if u.State != "uploading" {
		return nil, errState
	}
	if u.multipartID == "" {
		return []Part{}, nil
	}
	parts, err := m.cloud.Parts(ctx, u.key, u.multipartID)
	if err != nil {
		return nil, errCloud
	}
	if parts == nil {
		parts = []Part{}
	}
	return parts, nil
}

// SignParts signs up to 16 part numbers, starting at 1.
func (m *Media) SignParts(ctx context.Context, uploadID string, numbers []int) ([]SignedPart, error) {
	if len(numbers) < 1 || len(numbers) > 16 {
		return nil, errInvalid
	}
	u, err := m.ownUpload(ctx, uploadID)
	if err != nil {
		return nil, err
	}
	if u.State != "uploading" {
		return nil, errState
	}
	for _, n := range numbers {
		if n < 1 || n > u.count() {
			return nil, errInvalid
		}
	}
	if u.multipartID == "" {
		if err = m.initiate(ctx, &u); err != nil {
			return nil, err
		}
	}
	out := make([]SignedPart, 0, len(numbers))
	for _, n := range numbers {
		ttl := min(15*time.Minute, time.Until(u.ExpiresAt))
		if ttl < time.Second {
			return nil, errExpired
		}
		part, err := m.cloud.SignPart(ctx, u.key, u.multipartID, n, u.length(n), ttl)
		if err != nil {
			return nil, errCloud
		}
		out = append(out, part)
	}
	return out, nil
}

// Initiate can be slow. Race to install one ID in a short transaction.
// A losing ID belongs to the same key, so only abort that multipart session.
func (m *Media) initiate(ctx context.Context, u *uploadRow) error {
	multipart, err := m.cloud.Initiate(ctx, u.key)
	if err != nil || multipart == "" {
		return errCloud
	}
	err = m.tx(ctx, func(tx pgx.Tx) error {
		n, err := db.New(tx).SetMultipartID(ctx, db.SetMultipartIDParams{ID: u.ID, UploadID: multipart})
		if err != nil {
			return err
		}
		if n == 1 {
			u.multipartID = multipart
			return nil
		}
		return db.New(tx).EnqueueJob(ctx, db.EnqueueJobParams{ID: id(), Kind: "abort", Target: u.key, MultipartID: multipart, TaskID: id()})
	})
	if err != nil || u.multipartID != "" {
		return err
	}
	*u, err = m.ownUpload(ctx, u.ID)
	if err == nil && (u.State != "uploading" || u.multipartID == "") {
		return errState
	}
	return err
}

func (u Upload) check(parts []Part) error {
	if len(parts) != u.count() {
		return errInvalid
	}
	sort.Slice(parts, func(i, j int) bool { return parts[i].Number < parts[j].Number })
	for i, p := range parts {
		if p.Number != i+1 || p.Size != u.length(i+1) || !validText(p.ETag, 256) {
			return errInvalid
		}
	}
	return nil
}

// CompleteUpload validates and records the OSS manifest for asynchronous merging.
func (m *Media) CompleteUpload(ctx context.Context, uploadID string, parts []Part) (Upload, error) {
	u, err := m.ownUpload(ctx, uploadID)
	if err != nil {
		return Upload{}, err
	}
	if u.State == "verifying" || u.State == "done" {
		return u.public(), nil
	}
	if u.State != "uploading" || u.multipartID == "" {
		return Upload{}, errState
	}
	parts = slices.Clone(parts)
	if err = u.check(parts); err != nil {
		return Upload{}, err
	}
	actual, listErr := m.cloud.Parts(ctx, u.key, u.multipartID)
	err = m.changeUpload(ctx, uploadID, func(tx pgx.Tx, current uploadRow) error {
		if current.State == "verifying" || current.State == "done" {
			return nil
		}
		if current.State != "uploading" || current.multipartID != u.multipartID {
			return errState
		}
		if listErr != nil {
			return errCloud
		}
		if u.check(actual) != nil {
			return errInvalid
		}
		for i, p := range actual {
			if strings.Trim(p.ETag, "\"") != strings.Trim(parts[i].ETag, "\"") {
				return problem(409, "parts_changed", "part list changed")
			}
		}
		// Persist the exact OSS manifest before the irreversible Complete call.
		// The worker can now recover even if OSS consumed the multipart ID.
		manifest, err := json.Marshal(actual)
		if err != nil {
			return err
		}
		if err = db.New(tx).StageUploadManifest(ctx, db.StageUploadManifestParams{ID: uploadID, Manifest: manifest}); err != nil {
			return err
		}
		return enqueue(ctx, tx, "seal", uploadID)
	})
	if err != nil {
		return Upload{}, err
	}
	m.wakeJobs()
	return m.GetUpload(ctx, uploadID)
}

// RetryUpload resumes a retained seal or verification after cloud failure.
func (m *Media) RetryUpload(ctx context.Context, uploadID string) (Upload, error) {
	err := m.changeUpload(ctx, uploadID, func(tx pgx.Tx, u uploadRow) error {
		if u.State == "verifying" || u.State == "done" {
			return nil
		}
		if !u.Retryable {
			return errState
		}
		kind := "verify"
		if u.Error == "merge_failed" {
			kind = "seal"
		}
		if err := db.New(tx).RetryUpload(ctx, uploadID); err != nil {
			return err
		}
		return enqueue(ctx, tx, kind, uploadID)
	})
	if err != nil {
		return Upload{}, err
	}
	m.wakeJobs()
	return m.GetUpload(ctx, uploadID)
}

// CancelUploadRequest releases an unfinished reservation when the caller lost
// the creation response. A missing or terminal request is a successful no-op.
func (m *Media) CancelUploadRequest(ctx context.Context, requestID string) error {
	p, err := m.uploadPrincipal(ctx)
	if err != nil {
		return err
	}
	if !protocol.ValidID(requestID) {
		return errInvalid
	}
	return m.tx(ctx, func(tx pgx.Tx) error {
		// Serialize with an in-flight creation before looking up its request ID.
		if err := m.lockReservations(ctx, tx, p.Space, p.ID); err != nil {
			return err
		}
		uploadID, err := db.New(tx).LockCancelableRequest(ctx, db.LockCancelableRequestParams{
			Space: p.Space, OwnerID: p.ID, RequestID: requestID,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		return stopUpload(ctx, tx, uploadID, "canceled", "")
	})
}

// CancelUpload closes an unfinished upload and schedules cleanup.
func (m *Media) CancelUpload(ctx context.Context, uploadID string) error {
	return m.changeUpload(ctx, uploadID, func(tx pgx.Tx, u uploadRow) error {
		if u.State == "done" {
			return errState
		}
		if u.State == "canceled" || u.State == "failed" && !u.Retryable {
			return nil
		}
		return stopUpload(ctx, tx, u.ID, "canceled", "")
	})
}

func stopUpload(ctx context.Context, tx pgx.Tx, uploadID, state, code string) error {
	if state == "failed" && (code == "merge_failed" || code == "timeout" || code == "task_failed") {
		return db.New(tx).RetainFailedUpload(ctx, db.RetainFailedUploadParams{ID: uploadID, Error: code})
	}
	return retireUpload(ctx, tx, uploadID, state, code)
}
