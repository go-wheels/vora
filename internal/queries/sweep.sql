-- name: TrySweepLock :one
SELECT pg_try_advisory_xact_lock(871123482)::boolean AS acquired;

-- name: PruneUploadHistory :execrows
DELETE FROM vora_uploads WHERE id IN (
    SELECT id FROM vora_uploads
    WHERE expires_at < now() - interval '7 days'
      AND state IN ('done','failed','canceled') AND NOT retryable
    ORDER BY expires_at LIMIT sqlc.arg(batch_size)::integer FOR UPDATE SKIP LOCKED
);

-- name: PruneJobHistory :execrows
DELETE FROM vora_jobs WHERE id IN (
    SELECT id FROM vora_jobs WHERE finished_at < now() - interval '30 days'
    ORDER BY finished_at LIMIT sqlc.arg(batch_size)::integer FOR UPDATE SKIP LOCKED
);

-- name: RetireUploads :one
-- A batch claims expired rows. A single cancellation targets an already
-- locked session. Both paths enqueue abort and delayed delete atomically.
WITH expired AS (
    SELECT id FROM vora_uploads
    WHERE sqlc.arg(expire_batch)::boolean AND expires_at < now()
      AND (state IN ('challenge','uploading','proving') OR retryable)
      AND (sqlc.arg(space)::text = '' OR space = sqlc.arg(space))
      AND (sqlc.arg(owner_id)::text = '' OR owner_id = sqlc.arg(owner_id))
    ORDER BY expires_at LIMIT sqlc.arg(batch_size)::integer FOR UPDATE SKIP LOCKED
), stopped AS (
    UPDATE vora_uploads
    SET state = sqlc.arg(state), error = sqlc.arg(error),
        nonce = '', proof = '', candidate_blob = '', manifest = NULL, retryable = false
    WHERE id IN (
        SELECT id FROM expired
        UNION ALL
        SELECT sqlc.arg(session_id)::text WHERE NOT sqlc.arg(expire_batch)
    )
    RETURNING object_key, upload_id
), cleanup AS (
    INSERT INTO vora_jobs(id, kind, target, multipart_id, task_id, run_at)
    SELECT replace(gen_random_uuid()::text,'-',''), j.kind, u.object_key, j.multipart_id,
           replace(gen_random_uuid()::text,'-',''), j.due
    FROM stopped u CROSS JOIN LATERAL (VALUES
        ('abort', u.upload_id, now()),
        ('delete', '', now() + interval '5 minutes')
    ) AS j(kind, multipart_id, due)
    WHERE u.upload_id <> ''
)
SELECT count(*) FROM stopped;

-- name: LockExpiredTrash :many
-- Serialize with reattachment, skipping busy originals as well as busy assets.
SELECT a.id FROM vora_assets a JOIN vora_blobs b ON b.id = a.blob_id
WHERE a.trashed_at < now() - sqlc.arg(ttl_seconds)::double precision * interval '1 second'
  AND NOT EXISTS (SELECT FROM vora_refs WHERE asset_id = a.id)
ORDER BY a.trashed_at LIMIT sqlc.arg(batch_size)::integer FOR UPDATE OF a, b SKIP LOCKED;

-- name: EnqueueDeletes :exec
INSERT INTO vora_jobs (id, kind, target, task_id, run_at)
SELECT replace(gen_random_uuid()::text, '-', ''), 'delete', target,
       replace(gen_random_uuid()::text, '-', ''), now() + sqlc.arg(delay_ms)::bigint * interval '1 millisecond'
FROM unnest(sqlc.arg(targets)::text[]) AS keys(target);

-- name: LockUnusedBlobs :many
-- Filter before LIMIT to avoid starvation. Pass NULL to claim candidates,
-- then pass the locked IDs to recheck references in a fresh snapshot.
SELECT b.id FROM vora_blobs b
WHERE (sqlc.arg(ids)::text[] IS NULL OR b.id = ANY(sqlc.arg(ids)::text[]))
  AND b.collect_at <= now()
  AND NOT EXISTS (SELECT FROM vora_assets WHERE blob_id = b.id)
  AND NOT EXISTS (SELECT FROM vora_renditions WHERE blob_id = b.id AND pending <> '')
  AND NOT EXISTS (SELECT FROM vora_uploads WHERE candidate_blob = b.id AND state = 'proving')
ORDER BY b.collect_at LIMIT sqlc.arg(batch_size)::integer FOR UPDATE SKIP LOCKED;

-- name: DeleteUnusedBlobs :many
-- Read the versions before the foreign key cascades to the renditions.
DELETE FROM vora_blobs b
WHERE b.id = ANY(sqlc.arg(ids)::text[])
RETURNING b.object_key, b.kind, ARRAY(
    SELECT r.version FROM vora_renditions r WHERE r.blob_id = b.id AND r.version <> ''
)::text[] AS versions;

-- name: LockBlobsWithUnusedProfiles :many
SELECT b.id FROM vora_blobs b
WHERE b.collect_at IS NULL AND EXISTS (
    SELECT FROM vora_renditions r
    WHERE r.blob_id = b.id AND r.collect_at <= now() AND r.pending = ''
      AND NOT EXISTS (SELECT FROM vora_assets a WHERE a.blob_id = b.id AND a.profile = r.profile)
)
LIMIT sqlc.arg(batch_size)::integer FOR UPDATE OF b SKIP LOCKED;

-- name: DeleteUnusedProfiles :many
-- Recheck after locking each blob in case a concurrent owner adopted a profile.
WITH removed AS (
    DELETE FROM vora_renditions r
    WHERE r.blob_id = ANY(sqlc.arg(ids)::text[])
      AND r.collect_at <= now() AND r.pending = ''
      AND NOT EXISTS (SELECT FROM vora_assets a WHERE a.blob_id = r.blob_id AND a.profile = r.profile)
    RETURNING r.blob_id, r.version
)
SELECT r.version, b.kind FROM removed r JOIN vora_blobs b ON b.id = r.blob_id;

-- name: OriginalInUse :one
SELECT EXISTS (
    SELECT FROM vora_blobs b WHERE b.object_key = sqlc.arg(object_key)
    UNION ALL
    SELECT FROM vora_uploads u WHERE u.object_key = sqlc.arg(object_key)
      AND (state IN ('uploading','verifying') OR retryable)
) AS live;

-- name: VersionInUse :one
SELECT EXISTS (SELECT FROM vora_renditions
               WHERE (version <> '' AND version = sqlc.arg(version))
                  OR (pending <> '' AND pending = sqlc.arg(version))) AS live;
