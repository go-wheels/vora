-- name: GetAssets :many
-- Only load full metadata for the requested, space-scoped IDs.
SELECT a.id, a.owner_id, a.name, a.metadata, a.profile, a.offline, a.trashed_at,
       a.created_at, GREATEST(a.updated_at, r.updated_at)::timestamptz AS updated_at,
       a.blob_id, b.object_key, b.size, b.mime, b.kind, b.duration, b.width, b.height,
       b.sample_rate, b.channels, COALESCE(r.version, '')::text AS version,
       COALESCE(r.pending, '')::text AS pending, COALESCE(r.error, '')::text AS error
FROM vora_assets a
JOIN vora_blobs b ON b.id = a.blob_id
LEFT JOIN vora_renditions r ON r.blob_id = a.blob_id AND r.profile = a.profile
WHERE a.space = sqlc.arg(space) AND a.id = ANY(sqlc.arg(ids)::text[])
ORDER BY a.created_at DESC, a.id DESC;

-- name: LockAsset :one
-- Mutations need the current state, but not the previous JSON metadata.
SELECT a.id, a.owner_id, a.name, a.profile, a.offline, a.trashed_at, a.blob_id,
       b.size, b.kind, COALESCE(r.version, '')::text AS version,
       COALESCE(r.error, '')::text AS error
FROM vora_assets a
JOIN vora_blobs b ON b.id = a.blob_id
LEFT JOIN vora_renditions r ON r.blob_id = a.blob_id AND r.profile = a.profile
WHERE a.space = sqlc.arg(space) AND a.id = sqlc.arg(id)
FOR UPDATE OF a;

-- name: GetAssetOwner :one
SELECT owner_id FROM vora_assets WHERE space = sqlc.arg(space) AND id = sqlc.arg(id);

-- name: LockReferenceTarget :one
SELECT owner_id, (trashed_at IS NOT NULL)::boolean AS trashed
FROM vora_assets WHERE space = sqlc.arg(space) AND id = sqlc.arg(id)
FOR UPDATE;

-- name: GetDeliveryAsset :one
-- Read publication state after the host's authorization callback.
SELECT a.name, a.offline, a.trashed_at, b.object_key, b.kind, b.duration,
       COALESCE(r.version, '')::text AS version
FROM vora_assets a
JOIN vora_blobs b ON b.id = a.blob_id
LEFT JOIN vora_renditions r ON r.blob_id = a.blob_id AND r.profile = a.profile
WHERE a.space = sqlc.arg(space) AND a.id = sqlc.arg(id) AND a.owner_id = sqlc.arg(owner_id);

-- name: ListAssetTargets :many
-- The (created_at, id) cursor stays unambiguous across equal timestamps.
-- A single tuple bound also lets a generic plan seek into vora_assets_by_space.
SELECT a.id, a.owner_id, a.created_at
FROM vora_assets a
LEFT JOIN vora_renditions r ON r.blob_id = a.blob_id AND r.profile = a.profile
WHERE a.space = sqlc.arg(space)
  AND (sqlc.arg(search)::text = '' OR strpos(lower(a.name), lower(sqlc.arg(search))) > 0)
  AND (a.created_at, a.id) < (COALESCE(sqlc.narg(before_at)::timestamptz, 'infinity'::timestamptz),
                             sqlc.arg(before_id)::text)
  AND (sqlc.arg(kind)::text = '' OR EXISTS (
       SELECT 1 FROM vora_blobs b WHERE b.id = a.blob_id AND b.kind = sqlc.arg(kind)))
  AND (a.trashed_at IS NOT NULL) = (sqlc.arg(state)::text = 'trashed')
  AND CASE sqlc.arg(state)::text
      WHEN 'offline' THEN a.offline
      WHEN 'ready' THEN NOT a.offline AND (r.blob_id IS NULL OR r.version <> '')
      WHEN 'processing' THEN NOT a.offline AND r.version = '' AND r.error = ''
      WHEN 'failed' THEN NOT a.offline AND r.version = '' AND r.error <> ''
      ELSE sqlc.arg(state) IN ('', 'trashed')
  END
ORDER BY a.created_at DESC, a.id DESC
LIMIT sqlc.arg(batch_size)::integer;

-- name: LockActiveBlob :one
SELECT kind FROM vora_blobs WHERE id = sqlc.arg(id) AND collect_at IS NULL FOR UPDATE;

-- name: CreateAsset :exec
INSERT INTO vora_assets (id, space, owner_id, blob_id, profile, name, source, external_id)
VALUES (sqlc.arg(id), sqlc.arg(space), sqlc.arg(owner_id), sqlc.arg(blob_id),
        sqlc.arg(profile), sqlc.arg(name), sqlc.arg(source), sqlc.arg(external_id));

-- name: ScheduleRendition :execrows
-- Different assets can share one rendition. Recheck retry eligibility under
-- the shared row lock, including when a concurrent request has finished.
INSERT INTO vora_renditions (blob_id, profile, pending)
VALUES (sqlc.arg(blob_id), sqlc.arg(profile), sqlc.arg(pending))
ON CONFLICT (blob_id, profile) DO UPDATE
SET pending = EXCLUDED.pending, error = '', updated_at = now()
WHERE vora_renditions.pending = ''
  AND (sqlc.arg(action)::text = 'transcode'
       OR (sqlc.arg(action) = 'retry' AND vora_renditions.error <> ''));

-- name: RetainRendition :exec
UPDATE vora_renditions SET collect_at = NULL
WHERE blob_id = sqlc.arg(blob_id) AND profile = sqlc.arg(profile) AND collect_at IS NOT NULL;

-- name: UpdateAsset :exec
UPDATE vora_assets
SET name = COALESCE(sqlc.narg(name)::text, name),
    metadata = COALESCE(sqlc.narg(metadata)::jsonb, metadata), updated_at = now()
WHERE id = sqlc.arg(id);

-- name: TrashAsset :exec
UPDATE vora_assets SET trashed_at = now(), offline = true, updated_at = now() WHERE id = sqlc.arg(id);

-- name: RestoreAsset :exec
UPDATE vora_assets SET trashed_at = NULL, offline = true, updated_at = now() WHERE id = sqlc.arg(id);

-- name: SetAssetOffline :exec
UPDATE vora_assets SET offline = sqlc.arg(offline), updated_at = now() WHERE id = sqlc.arg(id);

-- name: LockBlobForPurge :exec
SELECT id FROM vora_blobs WHERE id = sqlc.arg(id) FOR UPDATE;

-- name: PurgeAssets :many
DELETE FROM vora_assets WHERE id = ANY(sqlc.arg(ids)::text[])
RETURNING blob_id;

-- name: RetireUnusedContent :exec
-- Run after the delete in a fresh snapshot, with the affected blobs still locked.
WITH profiles AS (
    UPDATE vora_renditions r SET collect_at = now() + interval '7 hours'
    WHERE r.blob_id = ANY(sqlc.arg(blob_ids)::text[]) AND r.collect_at IS NULL
      AND NOT EXISTS (SELECT FROM vora_assets a WHERE a.blob_id = r.blob_id AND a.profile = r.profile)
)
UPDATE vora_blobs b SET collect_at = now() + interval '7 hours'
WHERE b.id = ANY(sqlc.arg(blob_ids)::text[])
  AND NOT EXISTS (SELECT 1 FROM vora_assets a WHERE a.blob_id = b.id);

-- name: BindReference :exec
INSERT INTO vora_refs (asset_id, ref_type, ref_id, slot)
VALUES (sqlc.arg(asset_id), sqlc.arg(ref_type), sqlc.arg(ref_id), sqlc.arg(slot))
ON CONFLICT DO NOTHING;

-- name: UnbindReference :exec
DELETE FROM vora_refs
WHERE asset_id = sqlc.arg(asset_id) AND ref_type = sqlc.arg(ref_type)
  AND ref_id = sqlc.arg(ref_id) AND slot = sqlc.arg(slot);

-- name: HasReferences :one
SELECT EXISTS (SELECT 1 FROM vora_refs WHERE asset_id = sqlc.arg(asset_id))::boolean AS in_use;

-- name: ListReferences :many
SELECT ref_type, ref_id, slot FROM vora_refs
WHERE asset_id = sqlc.arg(asset_id)
ORDER BY ref_type, ref_id, slot;
