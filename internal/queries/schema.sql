-- name: LockSchema :exec
SELECT pg_advisory_xact_lock(871123480);

-- name: CheckSchema :exec
SELECT b.kind, b.sample_rate, b.channels, u.proof_receipt, u.request_id, u.skip_proof, r.collect_at, j.multipart_id
FROM vora_blobs b, vora_uploads u, vora_renditions r, vora_jobs j, vora_assets, vora_refs
LIMIT 0;
