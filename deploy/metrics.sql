-- Run with the same PostgreSQL search_path as the host.
-- The queue retains 30 days of finished jobs. Never export proof material.
SELECT kind, count(*) AS jobs, sum(attempt) AS retries,
       count(*) FILTER (WHERE error<>'') AS failures,
       round(sum(elapsed_ms)/1000.0,2) AS worker_seconds,
       round(sum(output_bytes)/1048576.0,2) AS output_mib
FROM vora_jobs
WHERE finished_at > now()-interval '24 hours' AND kind IN ('seal','verify','prove','transcode')
GROUP BY kind;

SELECT kind, round(sum(elapsed_ms)*1073741824.0/1000/nullif(sum(input_bytes),0),3) AS seconds_per_gib
FROM vora_jobs
WHERE kind IN ('verify','prove') AND finished_at > now()-interval '24 hours' AND error=''
GROUP BY kind;

-- Compare audio and video separately. Only surviving source rows are included.
SELECT b.kind AS media_kind, j.profile, count(*) AS jobs, round((sum(b.duration)/60)::numeric,2) AS source_minutes,
       round((sum(j.elapsed_ms)*0.06/nullif(sum(b.duration),0))::numeric,3) AS seconds_per_source_minute,
       round((sum(j.output_bytes)*60.0/1048576/nullif(sum(b.duration),0))::numeric,3) AS mib_per_source_minute
FROM vora_jobs j JOIN vora_blobs b ON j.target=b.id
WHERE j.kind='transcode' AND j.finished_at > now()-interval '24 hours' AND j.error=''
GROUP BY b.kind, j.profile
ORDER BY b.kind, j.profile;

-- run_at is the next dispatch time or, while leased, the lease deadline.
-- Future cleanup jobs and pending FC polls are not a backlog.
SELECT kind, phase,
       count(*) FILTER (WHERE lease='' AND run_at<=now()) AS ready,
       count(*) FILTER (WHERE lease<>'' AND run_at<=now()) AS expired_leases,
       count(*) FILTER (WHERE lease<>'' AND run_at>now()) AS leased,
       count(*) FILTER (WHERE lease='' AND run_at>now()) AS scheduled,
       max(failures) AS max_transport_failures,
       coalesce(floor(extract(epoch FROM now()-min(run_at) FILTER (WHERE run_at<=now())))::bigint,0) AS overdue_seconds
FROM vora_jobs WHERE finished_at IS NULL GROUP BY kind, phase ORDER BY kind, phase;

-- Drain old recipes before retiring a worker configuration.
SELECT profile, phase, count(*) AS outstanding, min(started_at) AS oldest
FROM vora_jobs WHERE kind='transcode' AND finished_at IS NULL
GROUP BY profile, phase ORDER BY profile, phase;
