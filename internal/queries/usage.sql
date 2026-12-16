-- name: LockReservations :exec
SELECT pg_advisory_xact_lock(hashtextextended(sqlc.arg(scope)::text, sqlc.arg(seed)::bigint));

-- name: CountOpenUploads :one
SELECT count(*) FROM vora_uploads
WHERE space = sqlc.arg(space) AND owner_id = sqlc.arg(owner_id)
  AND (state IN ('challenge', 'proving', 'uploading', 'verifying') OR retryable);

-- name: GetSpaceUsage :one
-- A verification can convert a reservation to an asset at any time.
-- Read the three counters from a single snapshot.
SELECT (SELECT COALESCE(sum(b.size), 0)::bigint
        FROM vora_assets a JOIN vora_blobs b ON b.id = a.blob_id
        WHERE a.space = sqlc.arg(space)) AS used_bytes,
       COALESCE(sum(size), 0)::bigint AS reserved_bytes,
       count(*) FILTER (WHERE owner_id = sqlc.arg(owner_id)::text) AS open_uploads
FROM vora_uploads
WHERE space = sqlc.arg(space) AND (state IN ('challenge', 'proving', 'uploading', 'verifying') OR retryable);
