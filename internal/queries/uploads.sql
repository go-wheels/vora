-- name: GetOwnedUpload :one
SELECT id, space, owner_id, size, part_size, state, nonce, object_key, upload_id,
       asset_id, error, expires_at, created_at, proof_receipt, retryable
FROM vora_uploads
WHERE id = sqlc.arg(id) AND space = sqlc.arg(space) AND owner_id = sqlc.arg(owner_id);

-- name: LockOwnedUpload :one
SELECT id, space, owner_id, size, part_size, state, nonce, object_key, upload_id,
       asset_id, error, expires_at, created_at, proof_receipt, retryable
FROM vora_uploads
WHERE id = sqlc.arg(id) AND space = sqlc.arg(space) AND owner_id = sqlc.arg(owner_id)
FOR UPDATE;

-- name: LockUploadForJob :one
-- Only settlement can lock a session by ID alone. Don't fetch the 10,000-part manifest.
SELECT id, space, owner_id, name, size, state, object_key, expires_at,
       candidate_blob, expected, (manifest IS NOT NULL)::boolean AS sealing
FROM vora_uploads
WHERE id = sqlc.arg(id)
FOR UPDATE;

-- name: GetUploadRequest :one
-- Read under the same reservation lock as the capacity check and insert.
SELECT id, name, size, skip_proof FROM vora_uploads
WHERE space = sqlc.arg(space) AND owner_id = sqlc.arg(owner_id)
  AND request_id <> '' AND request_id = sqlc.arg(request_id);

-- name: LockCancelableRequest :one
SELECT id FROM vora_uploads
WHERE space = sqlc.arg(space) AND owner_id = sqlc.arg(owner_id)
  AND request_id <> '' AND request_id = sqlc.arg(request_id)
  AND (state IN ('challenge', 'uploading', 'proving', 'verifying') OR retryable)
FOR UPDATE;

-- name: CreateUpload :exec
INSERT INTO vora_uploads (
    id, space, owner_id, name, size, part_size, state, nonce, object_key, expires_at, request_id, skip_proof
) VALUES (
    sqlc.arg(id), sqlc.arg(space), sqlc.arg(owner_id), sqlc.arg(name), sqlc.arg(size),
    sqlc.arg(part_size), sqlc.arg(state), sqlc.arg(nonce), sqlc.arg(object_key), sqlc.arg(expires_at),
    sqlc.arg(request_id), sqlc.arg(skip_proof)
);

-- name: FindProofCandidate :one
SELECT id, secret FROM vora_blobs
WHERE candidate = sqlc.arg(candidate) AND size = sqlc.arg(size) AND collect_at IS NULL;

-- name: LockProofBudget :exec
SELECT pg_advisory_xact_lock(871123481);

-- name: GetProofBudget :one
SELECT COALESCE(sum(size), 0)::bigint AS used_bytes,
       count(*) AS attempts,
       (SELECT count(*) FROM vora_jobs WHERE kind = 'prove' AND finished_at IS NULL) AS running
FROM vora_uploads
WHERE space = sqlc.arg(space) AND owner_id = sqlc.arg(owner_id) AND proof_at > now() - interval '1 hour';

-- name: SkipUploadProof :exec
UPDATE vora_uploads
SET state = 'uploading', nonce = '', expected = sqlc.arg(expected), proof_receipt = sqlc.arg(proof_receipt)
WHERE id = sqlc.arg(id);

-- name: StartUploadProof :exec
UPDATE vora_uploads
SET state = 'proving', proof = sqlc.arg(proof), candidate_blob = sqlc.arg(candidate_blob),
    proof_at = now(), expected = sqlc.arg(expected), proof_receipt = sqlc.arg(proof_receipt)
WHERE id = sqlc.arg(id);

-- name: SetMultipartID :execrows
UPDATE vora_uploads
SET upload_id = sqlc.arg(upload_id)
WHERE id = sqlc.arg(id) AND state = 'uploading' AND upload_id = '' AND expires_at > clock_timestamp();

-- name: StageUploadManifest :exec
UPDATE vora_uploads
SET state = 'verifying', manifest = sqlc.arg(manifest)::jsonb
WHERE id = sqlc.arg(id);

-- name: RetryUpload :exec
UPDATE vora_uploads
SET state = 'verifying', error = '', retryable = false
WHERE id = sqlc.arg(id);

-- name: RetainFailedUpload :exec
UPDATE vora_uploads
SET state = 'failed', error = sqlc.arg(error), retryable = true,
    expires_at = GREATEST(expires_at, now() + interval '1 hour')
WHERE id = sqlc.arg(id);

-- name: UpsertBlob :one
INSERT INTO vora_blobs (
    id, object_key, sha256, size, secret, candidate, mime, kind,
    duration, width, height, sample_rate, channels
) VALUES (
    sqlc.arg(id), sqlc.arg(object_key), sqlc.arg(sha256), sqlc.arg(size),
    sqlc.arg(secret), sqlc.arg(candidate), sqlc.arg(mime), sqlc.arg(kind),
    sqlc.arg(duration), sqlc.arg(width), sqlc.arg(height), sqlc.arg(sample_rate), sqlc.arg(channels)
)
ON CONFLICT (sha256, size) DO UPDATE SET collect_at = NULL
RETURNING id, object_key, kind;
