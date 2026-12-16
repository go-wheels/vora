package vora

import (
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
)

func TestOperationsMetrics(t *testing.T) {
	m, c, ctx := testMedia(t)
	c.kind = KindAudio
	readyAsset(t, m, c, ctx)
	sql, err := os.ReadFile("deploy/metrics.sql")
	must(t, err)
	_, err = m.cfg.DB.Exec(ctx, `
		INSERT INTO vora_jobs(id,kind,target,task_id,lease,run_at,failures,finished_at,error) VALUES
		('new','seal','x','a','',now()-interval '2 minutes',0,null,''),
		('expired','seal','x','b','lost',now()-interval '4 minutes',0,null,''),
		('busy','seal','x','c','active',now()+interval '1 minute',0,null,''),
		('backoff','seal','x','d','',now()+interval '1 minute',4,null,'transport'),
		('late','delete','x','e','',now()+interval '26 hours',0,null,''),
		('done','seal','x','f','',now()-interval '1 day',8,now(),'failed')`)
	must(t, err)
	tx, err := m.cfg.DB.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	must(t, err)
	defer tx.Rollback(ctx)
	var results [][]map[string]any
	for stmt := range strings.SplitSeq(string(sql), ";") {
		if strings.TrimSpace(stmt) == "" {
			continue
		}
		rows, err := tx.Query(ctx, stmt)
		must(t, err)
		data, err := pgx.CollectRows(rows, pgx.RowToMap)
		must(t, err)
		results = append(results, data)
	}
	if len(results) != 5 || len(results[2]) != 1 || results[2][0]["media_kind"] != "audio" || len(results[3]) != 2 {
		t.Fatalf("unexpected reports: %v", results)
	}
	var failures any
	for _, row := range results[0] {
		if row["kind"] == "seal" {
			failures = row["failures"]
		}
	}
	if failures != int64(1) {
		t.Errorf("seal failures = %v, want 1", failures)
	}
	future, seal := results[3][0], results[3][1]
	if future["scheduled"] != int64(1) || future["overdue_seconds"] != int64(0) {
		t.Errorf("scheduled deletion counted as backlog: %v", future)
	}
	for _, column := range []string{"ready", "expired_leases", "leased", "scheduled"} {
		if seal[column] != int64(1) {
			t.Errorf("bad %s: %v", column, seal)
		}
	}
	if seal["max_transport_failures"] != int32(4) || seal["overdue_seconds"].(int64) < 240 {
		t.Errorf("lost retries or overdue lease: %v", seal)
	}
}
