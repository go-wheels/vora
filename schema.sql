CREATE TABLE IF NOT EXISTS vora_blobs (
 id text PRIMARY KEY, object_key text UNIQUE NOT NULL,
 sha256 text NOT NULL, size bigint NOT NULL CHECK (size>0),
 secret text NOT NULL, candidate text NOT NULL,
 mime text NOT NULL, kind text NOT NULL CHECK (kind IN ('file','audio','video')),
 duration double precision NOT NULL, width integer NOT NULL, height integer NOT NULL,
 sample_rate integer NOT NULL DEFAULT 0, channels integer NOT NULL DEFAULT 0,
 collect_at timestamptz, created_at timestamptz NOT NULL DEFAULT now(),
 UNIQUE(sha256,size)
);
-- IF NOT EXISTS cannot detect a stale table definition. Check the media
-- columns before accepting uploads, without reading or modifying any rows.
SELECT kind,sample_rate,channels FROM vora_blobs LIMIT 0;

-- One unique arbiter for physical identity. The private proof lookup is a
-- prefilter, not a second arbiter racing ON CONFLICT (sha256, size).
CREATE INDEX IF NOT EXISTS vora_candidates ON vora_blobs(candidate,size);
CREATE INDEX IF NOT EXISTS vora_collect ON vora_blobs(collect_at) WHERE collect_at IS NOT NULL;

CREATE TABLE IF NOT EXISTS vora_renditions (
 blob_id text NOT NULL REFERENCES vora_blobs ON DELETE CASCADE,
 profile text NOT NULL, version text NOT NULL DEFAULT '',
 pending text NOT NULL DEFAULT '', error text NOT NULL DEFAULT '',
 output_bytes bigint NOT NULL DEFAULT 0, updated_at timestamptz NOT NULL DEFAULT now(),
 collect_at timestamptz,
 PRIMARY KEY(blob_id,profile)
);
CREATE INDEX IF NOT EXISTS vora_published_version ON vora_renditions(version) WHERE version<>'';
CREATE INDEX IF NOT EXISTS vora_pending_version ON vora_renditions(pending) WHERE pending<>'';
CREATE INDEX IF NOT EXISTS vora_profile_collect ON vora_renditions(collect_at) WHERE collect_at IS NOT NULL;

CREATE TABLE IF NOT EXISTS vora_assets (
 id text PRIMARY KEY, space text NOT NULL, owner_id text NOT NULL,
 blob_id text NOT NULL REFERENCES vora_blobs, profile text NOT NULL,
 name text NOT NULL, metadata jsonb NOT NULL DEFAULT '{}',
 source text NOT NULL, external_id text NOT NULL,
 offline boolean NOT NULL DEFAULT false, trashed_at timestamptz,
 created_at timestamptz NOT NULL DEFAULT now(), updated_at timestamptz NOT NULL DEFAULT now(),
 UNIQUE(space,source,external_id)
);
CREATE INDEX IF NOT EXISTS vora_assets_by_blob ON vora_assets(blob_id);
CREATE INDEX IF NOT EXISTS vora_assets_by_space ON vora_assets(space,created_at DESC,id DESC);
CREATE INDEX IF NOT EXISTS vora_trash ON vora_assets(trashed_at) WHERE trashed_at IS NOT NULL;

CREATE TABLE IF NOT EXISTS vora_refs (
 asset_id text NOT NULL REFERENCES vora_assets,
 ref_type text NOT NULL, ref_id text NOT NULL, slot text NOT NULL,
 PRIMARY KEY(asset_id,ref_type,ref_id,slot)
);

CREATE TABLE IF NOT EXISTS vora_uploads (
 id text PRIMARY KEY, space text NOT NULL, owner_id text NOT NULL,
 request_id text NOT NULL DEFAULT '', skip_proof boolean NOT NULL DEFAULT false,
 name text NOT NULL, size bigint NOT NULL CHECK(size>0), part_size bigint NOT NULL,
 state text NOT NULL CHECK(state IN ('challenge','proving','uploading','verifying','done','failed','canceled')),
 nonce text NOT NULL, proof text NOT NULL DEFAULT '', candidate_blob text NOT NULL DEFAULT '', expected text NOT NULL DEFAULT '',
 -- Match exact retries after clearing the nonce and proof.
 proof_receipt text NOT NULL DEFAULT '',
 object_key text NOT NULL UNIQUE, upload_id text NOT NULL DEFAULT '',
 asset_id text NOT NULL DEFAULT '', error text NOT NULL DEFAULT '',
 created_at timestamptz NOT NULL DEFAULT now(), expires_at timestamptz NOT NULL,
 proof_at timestamptz, manifest jsonb, retryable boolean NOT NULL DEFAULT false
);
CREATE UNIQUE INDEX IF NOT EXISTS vora_upload_requests ON vora_uploads(space,owner_id,request_id)
 WHERE request_id <> '';
CREATE INDEX IF NOT EXISTS vora_uploads_expiry ON vora_uploads(expires_at)
 WHERE state IN ('done','failed','canceled') AND NOT retryable;
CREATE INDEX IF NOT EXISTS vora_active_expiry ON vora_uploads(expires_at)
 WHERE state IN ('challenge','uploading','proving') OR retryable;
CREATE INDEX IF NOT EXISTS vora_reservations ON vora_uploads(space,owner_id) INCLUDE (size)
 WHERE state IN ('challenge','proving','uploading','verifying') OR retryable;
CREATE INDEX IF NOT EXISTS vora_proof_budget ON vora_uploads(space,owner_id,proof_at) INCLUDE (size) WHERE proof_at IS NOT NULL;
CREATE INDEX IF NOT EXISTS vora_proving_blob ON vora_uploads(candidate_blob) WHERE state='proving';

CREATE TABLE IF NOT EXISTS vora_jobs (
 id text PRIMARY KEY, kind text NOT NULL, target text NOT NULL,
 profile text NOT NULL DEFAULT '', multipart_id text NOT NULL DEFAULT '',
 task_id text NOT NULL, phase text NOT NULL DEFAULT 'send',
 run_at timestamptz NOT NULL DEFAULT now(), lease text NOT NULL DEFAULT '',
 attempt integer NOT NULL DEFAULT 0, failures integer NOT NULL DEFAULT 0,
 started_at timestamptz NOT NULL DEFAULT now(), finished_at timestamptz,
 error text NOT NULL DEFAULT '', elapsed_ms bigint NOT NULL DEFAULT 0,
 input_bytes bigint NOT NULL DEFAULT 0, output_bytes bigint NOT NULL DEFAULT 0,
 CHECK ((kind = 'abort') = (multipart_id <> '')),
 CHECK ((kind = 'transcode') = (profile <> ''))
);
-- Standalone installations also need the separate multipart identifier.
SELECT multipart_id FROM vora_jobs LIMIT 0;
CREATE INDEX IF NOT EXISTS vora_queue ON vora_jobs(run_at) WHERE finished_at IS NULL;
CREATE INDEX IF NOT EXISTS vora_job_target ON vora_jobs(target) WHERE finished_at IS NULL;
CREATE INDEX IF NOT EXISTS vora_proof_jobs ON vora_jobs(kind) WHERE kind='prove' AND finished_at IS NULL;
CREATE INDEX IF NOT EXISTS vora_jobs_history ON vora_jobs(finished_at) WHERE finished_at IS NOT NULL;
