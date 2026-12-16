-- name: EnqueueJob :exec
INSERT INTO vora_jobs (id, kind, target, profile, multipart_id, task_id)
VALUES (sqlc.arg(id), sqlc.arg(kind), sqlc.arg(target), sqlc.arg(profile), sqlc.arg(multipart_id), sqlc.arg(task_id));

-- name: ClaimJob :one
WITH next AS (
    SELECT j.id, j.lease <> '' AS reclaimed
    FROM vora_jobs j
    WHERE j.finished_at IS NULL AND j.run_at <= now()
      AND (j.kind <> 'transcode' OR j.profile = sqlc.arg(profile))
    ORDER BY j.run_at
    LIMIT 1 FOR UPDATE SKIP LOCKED
)
UPDATE vora_jobs j
SET lease = sqlc.arg(lease), run_at = now() + interval '2 minutes',
    started_at = CASE WHEN j.kind <> 'prove' AND j.phase = 'send' AND j.lease = '' AND j.failures = 0
                      THEN now() ELSE j.started_at END
FROM next
WHERE j.id = next.id
RETURNING j.id, j.kind, j.target, j.profile, j.multipart_id, j.task_id, j.phase, j.lease,
          j.attempt, j.failures, j.started_at, next.reclaimed;

-- name: LockJobLease :one
SELECT lease FROM vora_jobs WHERE id = sqlc.arg(id) AND finished_at IS NULL FOR UPDATE;

-- name: FinishJob :exec
UPDATE vora_jobs
SET finished_at = now(), lease = '', error = sqlc.arg(error), elapsed_ms = sqlc.arg(elapsed_ms),
    input_bytes = sqlc.arg(input_bytes), output_bytes = sqlc.arg(output_bytes)
WHERE id = sqlc.arg(id);

-- name: RescheduleJob :exec
UPDATE vora_jobs
SET phase = sqlc.arg(phase), failures = 0, lease = '', error = '',
    started_at = CASE WHEN phase = 'send' AND sqlc.arg(phase) = 'poll' AND kind IN ('verify','transcode')
                      THEN now() ELSE started_at END,
    run_at = now() + sqlc.arg(delay_ms)::bigint * interval '1 millisecond'
WHERE id = sqlc.arg(id);

-- name: BackoffJob :exec
UPDATE vora_jobs
SET failures = failures + 1, lease = '', error = 'transport',
    run_at = now() + sqlc.arg(delay_seconds)::bigint * interval '1 second'
WHERE id = sqlc.arg(id);

-- name: RetryJob :exec
UPDATE vora_jobs
SET phase = 'send', task_id = sqlc.arg(task_id), failures = 0, lease = '', attempt = attempt + 1,
    run_at = now() + sqlc.arg(delay_seconds)::bigint * interval '1 second', started_at = now()
WHERE id = sqlc.arg(id);

-- name: AbandonJob :exec
UPDATE vora_jobs SET finished_at = now(), lease = '', error = 'abandoned'
WHERE id = sqlc.arg(id);

-- name: RetryRendition :one
UPDATE vora_renditions r
SET pending = sqlc.arg(next_task)
FROM vora_blobs b
WHERE r.blob_id = sqlc.arg(blob_id) AND r.profile = sqlc.arg(profile)
  AND r.pending = sqlc.arg(pending) AND b.id = r.blob_id
RETURNING b.kind;

-- name: GetSealInput :one
SELECT object_key, upload_id, size, manifest
FROM vora_uploads
WHERE id = sqlc.arg(id) AND state = 'verifying' AND manifest IS NOT NULL;

-- name: GetTranscodeInput :one
SELECT b.object_key, b.size, b.kind
FROM vora_blobs b JOIN vora_renditions r ON b.id = r.blob_id
WHERE b.id = sqlc.arg(blob_id) AND r.profile = sqlc.arg(profile) AND r.pending = sqlc.arg(pending);

-- name: GetVerifyInput :one
SELECT object_key, size FROM vora_uploads
WHERE id = sqlc.arg(id) AND state = 'verifying' AND manifest IS NULL;

-- name: GetProofInput :one
SELECT b.object_key, b.size, u.nonce, u.proof
FROM vora_uploads u JOIN vora_blobs b ON b.id = u.candidate_blob
WHERE u.id = sqlc.arg(id) AND u.state = 'proving' AND u.expires_at > now()
  AND b.collect_at IS NULL;

-- name: LockRendition :one
SELECT r.version, r.pending, b.kind
FROM vora_renditions r JOIN vora_blobs b ON b.id = r.blob_id
WHERE r.blob_id = sqlc.arg(blob_id) AND r.profile = sqlc.arg(profile)
FOR UPDATE OF r;

-- name: FailRendition :exec
UPDATE vora_renditions
SET pending = '', error = sqlc.arg(error), updated_at = now()
WHERE blob_id = sqlc.arg(blob_id) AND profile = sqlc.arg(profile);

-- name: PublishRendition :exec
UPDATE vora_renditions
SET version = pending, pending = '', error = '', output_bytes = sqlc.arg(output_bytes), updated_at = now()
WHERE blob_id = sqlc.arg(blob_id) AND profile = sqlc.arg(profile);

-- name: ClearUploadManifest :exec
UPDATE vora_uploads SET manifest = NULL WHERE id = sqlc.arg(id);

-- name: LockProofBlob :one
SELECT kind FROM vora_blobs
WHERE id = sqlc.arg(id) AND candidate = sqlc.arg(candidate) AND size = sqlc.arg(size) AND collect_at IS NULL
FOR UPDATE;

-- name: RejectProof :exec
UPDATE vora_uploads
SET state = 'uploading', nonce = '', proof = '', candidate_blob = ''
WHERE id = sqlc.arg(id);

-- name: FinishUpload :exec
UPDATE vora_uploads
SET state = 'done', nonce = '', proof = '', candidate_blob = '', asset_id = sqlc.arg(asset_id)
WHERE id = sqlc.arg(id);
