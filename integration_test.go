package vora

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-wheels/vora/internal/aliyun"
	"github.com/go-wheels/vora/internal/protocol"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type who struct{}
type testPolicy struct{}

func (testPolicy) Principal(ctx context.Context) (Principal, error) {
	p, _ := ctx.Value(who{}).(Principal)
	return p, nil
}
func (testPolicy) Allow(_ context.Context, p Principal, action Action, t Target) bool {
	return p.ID != "no" && (t.Reference == nil || action != "refs" || t.Reference.Slot != "hidden")
}

type memoryCloud struct {
	mu                               sync.Mutex
	file                             []byte
	tasks                            map[string]protocol.Task
	keys                             map[string]int64
	deleted                          []string
	kind                             MediaKind
	failSubmit, failTask, failEncode bool
	submissions                      []string
}

func (c *memoryCloud) Initiate(context.Context, string) (string, error) { return id(), nil }
func (c *memoryCloud) SignPart(_ context.Context, key, u string, n int, size int64, d time.Duration) (SignedPart, error) {
	return SignedPart{Number: n, URL: "https://upload.example.com/" + key, Headers: map[string]string{}}, nil
}
func (c *memoryCloud) Parts(context.Context, string, string) ([]Part, error) {
	return []Part{{Number: 1, Size: int64(len(c.file)), ETag: "\"etag\""}}, nil
}
func (c *memoryCloud) Complete(_ context.Context, key, u string, p []Part) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, exists := c.keys[key]; exists {
		return errors.New("NoSuchUpload")
	}
	for _, part := range p {
		c.keys[key] += part.Size
	}
	return nil
}
func (c *memoryCloud) Head(_ context.Context, key string) (int64, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.keys[key], nil
}
func (c *memoryCloud) Abort(context.Context, string, string) error { return nil }
func (c *memoryCloud) Delete(_ context.Context, key string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.deleted = append(c.deleted, key)
	delete(c.keys, key)
	return nil
}
func (c *memoryCloud) DeleteResult(context.Context, string) error { return nil }
func (c *memoryCloud) Submit(_ context.Context, task protocol.Task) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.submissions = append(c.submissions, task.ID)
	c.tasks[task.ID] = task
	if c.failSubmit {
		c.failSubmit = false
		return context.DeadlineExceeded
	}
	return nil
}
func (c *memoryCloud) Poll(_ context.Context, task protocol.Task) (*protocol.Result, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if task.Kind == "prove" && task.Key == "" {
		task = c.tasks[task.ID] // draining a canceled task by ID only
	}
	if c.tasks[task.ID] != task {
		return nil, errors.New("payload changed")
	}
	if c.failTask {
		c.failTask = false
		return nil, aliyun.ErrTaskFailed
	}
	r := &protocol.Result{ID: task.ID, Size: task.Size, MIME: "application/octet-stream", ElapsedMS: 30}
	switch task.Kind {
	case "verify":
		r.SHA256, r.Secret, _ = protocol.Fingerprint(bytes.NewReader(c.file), task.Size)
		r.Kind = c.kind
		switch c.kind {
		case KindAudio:
			r.MIME = "audio/mpeg"
			r.Duration, r.SampleRate, r.Channels = 130, 44100, 1
		case KindVideo:
			r.MIME = "video/mp4"
			r.Width = 1280
			r.Height = 720
			r.Duration = 20
		}
	case "prove":
		r.Valid, _ = protocol.Prove(bytes.NewReader(c.file), task.Size, task.Nonce, task.Proof)
	case "transcode":
		r.Kind = task.MediaKind
		if c.failEncode {
			r.Error = "bad_media"
		} else {
			r.OutputBytes = 800
		}
	}
	return r, nil
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
func testMedia(t *testing.T) (*Media, *memoryCloud, context.Context) {
	t.Helper()
	return testMediaWithPool(t, nil)
}

func testMediaWithMaxConns(t *testing.T, maxConns int32) (*Media, *memoryCloud, context.Context) {
	t.Helper()
	return testMediaWithPool(t, func(cfg *pgxpool.Config) { cfg.MaxConns = maxConns })
}

func testMediaWithPool(t *testing.T, configure func(*pgxpool.Config)) (*Media, *memoryCloud, context.Context) {
	t.Helper()
	dsn := os.Getenv("VORA_TEST_DSN")
	if dsn == "" {
		t.Skip("set VORA_TEST_DSN for PostgreSQL tests")
	}
	ctx := context.WithValue(t.Context(), who{}, Principal{"space1", "u1"})
	cfg, err := pgxpool.ParseConfig(dsn)
	must(t, err)
	name := "vora_test_" + id()
	cfg.ConnConfig.RuntimeParams["search_path"] = name
	cfg.MaxConns = 12
	if configure != nil {
		configure(cfg)
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	must(t, err)
	t.Cleanup(pool.Close)
	_, err = pool.Exec(ctx, "CREATE SCHEMA "+name)
	must(t, err)
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, e := pool.Exec(cleanup, "DROP SCHEMA "+name+" CASCADE")
		if e != nil {
			t.Error(e)
		}
	})
	c := &memoryCloud{file: []byte("vora-content"), kind: KindFile, tasks: map[string]protocol.Task{}, keys: map[string]int64{}}
	m, err := newMedia(Config{DB: pool, Authorizer: testPolicy{}, PollInterval: time.Microsecond, CDN: CDNConfig{Host: "cdn.example.com", KeyID: "a", Secret: random(32)}}, c)
	must(t, err)
	must(t, InitSchema(ctx, pool))
	return m, c, ctx
}

func TestHostTransactionReferences(t *testing.T) {
	m, c, ctx := testMediaWithMaxConns(t, 2)
	a := readyAsset(t, m, c, ctx)
	ref := Reference{"article", "42", "cover"}
	check := func(want int) {
		t.Helper()
		refs, err := m.References(ctx, a.ID)
		must(t, err)
		if len(refs) != want || want == 1 && refs[0] != ref {
			t.Fatalf("unexpected references: %v", refs)
		}
	}
	// Another pooled connection must only see the committed state.
	must(t, pgx.BeginFunc(ctx, m.cfg.DB, func(tx pgx.Tx) error {
		if err := m.WithTx(tx).Bind(ctx, a.ID, ref); err != nil {
			return err
		}
		check(0)
		return nil
	}))
	check(1)
	cancel := errors.New("host rolled back")
	err := pgx.BeginFunc(ctx, m.cfg.DB, func(tx pgx.Tx) error {
		if err := m.WithTx(tx).Unbind(ctx, a.ID, ref); err != nil {
			return err
		}
		check(1)
		return cancel
	})
	if !errors.Is(err, cancel) {
		t.Fatal(err)
	}
	check(1)
}

func TestAssetPatchAndFilters(t *testing.T) {
	m, c, ctx := testMedia(t)
	a := readyAsset(t, m, c, ctx)
	checkMetadataChanges(t, m, ctx, a)
	c.kind, c.file, c.failEncode = KindAudio, []byte("different"), true
	b := readyAsset(t, m, c, ctx)
	check := func(f AssetQuery, want string) {
		t.Helper()
		page, err := m.List(ctx, f)
		must(t, err)
		if page.Total != 1 || len(page.Items) != 1 || page.Items[0].ID != want {
			t.Fatalf("filter %+v: %+v", f, page)
		}
	}
	check(AssetQuery{Q: "%_"}, a.ID)
	check(AssetQuery{State: "failed", Kind: KindAudio}, b.ID)
	_, err := m.RetryTranscode(ctx, b.ID)
	must(t, err)
	check(AssetQuery{State: "processing"}, b.ID)
	_, err = m.Offline(ctx, a.ID)
	must(t, err)
	check(AssetQuery{State: "offline"}, a.ID)
	_, err = m.Trash(ctx, a.ID)
	must(t, err)
	check(AssetQuery{State: "trashed", Q: "test"}, a.ID)
	check(AssetQuery{}, b.ID)
}

func TestPGXJSONParameters(t *testing.T) {
	// These modes encode arguments without first asking Postgres for their types.
	for _, mode := range []pgx.QueryExecMode{pgx.QueryExecModeExec, pgx.QueryExecModeSimpleProtocol} {
		t.Run(mode.String(), func(t *testing.T) {
			m, c, ctx := testMediaWithPool(t, func(cfg *pgxpool.Config) {
				cfg.ConnConfig.DefaultQueryExecMode = mode
			})
			a := readyAsset(t, m, c, ctx) // persists and reloads the multipart manifest
			checkMetadataChanges(t, m, ctx, a)
		})
	}
}

func checkMetadataChanges(t *testing.T, m *Media, ctx context.Context, a Asset) {
	t.Helper()
	name := "Test %_音频"
	updated, err := m.Update(ctx, a.ID, AssetChanges{Metadata: map[string]any{"title": "音频", "tag": nil}})
	must(t, err)
	if updated.Name != a.Name || updated.Metadata["title"] != "音频" {
		t.Fatal("metadata-only update lost fields", updated)
	}
	updated, err = m.Update(ctx, a.ID, AssetChanges{Name: &name})
	must(t, err)
	if updated.Name != name || len(updated.Metadata) != 2 || updated.Metadata["title"] != "音频" {
		t.Fatal("rename lost JSONB metadata", updated)
	}
	updated, err = m.Update(ctx, a.ID, AssetChanges{Metadata: map[string]any{}})
	must(t, err)
	if updated.Metadata == nil || len(updated.Metadata) != 0 {
		t.Fatal("empty object must clear metadata", updated.Metadata)
	}
}

func TestInitSchemaRejectsMissingMediaColumns(t *testing.T) {
	for _, column := range []string{"kind", "sample_rate", "channels"} {
		t.Run(column, func(t *testing.T) {
			m, _, ctx := testMedia(t)
			_, err := m.cfg.DB.Exec(ctx, "ALTER TABLE vora_blobs RENAME COLUMN "+column+" TO missing_column")
			must(t, err)
			err = InitSchema(ctx, m.cfg.DB)
			var pg interface{ SQLState() string }
			if !errors.As(err, &pg) || pg.SQLState() != "42703" {
				t.Fatalf("expected undefined column %s, got %v", column, err)
			}
		})
	}
}

func TestInitSchemaPreservesData(t *testing.T) {
	m, c, ctx := testMedia(t)
	c.kind = KindVideo
	a := readyAsset(t, m, c, ctx)
	// Schema initialization must not infer retirement from the absence of
	// references. Only the asset lifecycle owns the collection schedule.
	_, err := m.cfg.DB.Exec(ctx, `INSERT INTO vora_renditions(blob_id,profile,version)
 VALUES($1,'unused',$2)`, a.blob, id())
	must(t, err)
	must(t, InitSchema(ctx, m.cfg.DB))

	var retiring bool
	must(t, m.cfg.DB.QueryRow(ctx, `SELECT collect_at IS NOT NULL FROM vora_renditions
 WHERE blob_id=$1 AND profile='unused'`, a.blob).Scan(&retiring))
	if retiring {
		t.Fatal("schema initialization scheduled an existing rendition for collection")
	}
	got, err := m.Get(ctx, a.ID)
	must(t, err)
	if got.version != a.version || got.State != "ready" {
		t.Fatal("schema initialization changed a published asset")
	}
}

func request(t *testing.T, m *Media, ctx context.Context, method, path, body string, status int, out any) {
	t.Helper()
	req := httptest.NewRequest(method, "/media"+path, strings.NewReader(body)).WithContext(ctx)
	rr := httptest.NewRecorder()
	m.Handler().ServeHTTP(rr, req)
	if status != rr.Code {
		t.Fatalf("%s %s: %d %s", method, path, rr.Code, rr.Body.String())
	}
	if out != nil {
		must(t, json.Unmarshal(rr.Body.Bytes(), out))
	}
}
func runJobs(t *testing.T, m *Media, ctx context.Context) {
	t.Helper()
	for range 80 {
		ok, err := m.RunOnce(ctx)
		must(t, err)
		if !ok {
			return
		}
	}
	t.Fatal("queue did not drain")
}
func start(t *testing.T, m *Media, c *memoryCloud, ctx context.Context, skip bool) Upload {
	t.Helper()
	u, err := m.StartUpload(ctx, UploadRequest{Name: "test", Size: int64(len(c.file)), SkipProof: skip})
	must(t, err)
	return u
}
func upload(t *testing.T, m *Media, ctx context.Context, u Upload) {
	t.Helper()
	signed, err := m.SignParts(ctx, u.ID, []int{1})
	must(t, err)
	if len(signed) != 1 {
		t.Fatal(signed)
	}
	_, err = m.CompleteUpload(ctx, u.ID, []Part{{Number: 1, ETag: "etag", Size: u.Size}})
	must(t, err)
}
func done(t *testing.T, m *Media, ctx context.Context, u Upload) Asset {
	t.Helper()
	runJobs(t, m, ctx)
	u, err := m.GetUpload(ctx, u.ID)
	must(t, err)
	if u.State != "done" {
		t.Fatal(u)
	}
	a, err := m.Get(ctx, u.AssetID)
	must(t, err)
	return a
}
func mac(key, body []byte) []byte {
	h := hmac.New(sha256.New, key)
	h.Write(body)
	return h.Sum(nil)
}
func evidence(u Upload, file []byte, forge bool) UploadProof {
	_, secret, _ := protocol.Fingerprint(bytes.NewReader(file), u.Size)
	k, _ := hex.DecodeString(secret)
	n, _ := hex.DecodeString(u.Nonce)
	p := mac(n, file)
	if forge {
		p[2] ^= 1
	}
	return UploadProof{protocol.Index(secret), hex.EncodeToString(p), hex.EncodeToString(mac(k, append(n, p...)))}
}

func TestUploadProofAndLifecycle(t *testing.T) {
	m, c, ctx := testMedia(t)
	c.kind = KindVideo
	other := context.WithValue(ctx, who{}, Principal{"space2", "u2"})
	request(t, m, t.Context(), "GET", "/assets", "", 403, nil)
	request(t, m, ctx, "POST", "/uploads", `{"name":"a","size":42,"space":"bad"}`, 400, nil)
	var u Upload
	request(t, m, ctx, "POST", "/uploads", fmt.Sprintf(`{"name":"file","size":%d}`, len(c.file)), 200, &u)
	request(t, m, other, "GET", "/uploads/"+u.ID, "", 404, nil)
	ev := evidence(u, c.file, false)
	u, err := m.ProveUpload(ctx, u.ID, ev)
	must(t, err)
	if u.State != "uploading" {
		t.Fatal(u)
	}
	_, err = m.SignParts(ctx, u.ID, []int{2})
	if err == nil {
		t.Fatal("bad number")
	}
	_, err = m.SignParts(ctx, u.ID, []int{1})
	must(t, err)
	_, err = m.CompleteUpload(ctx, u.ID, []Part{{Number: 1, ETag: "other", Size: u.Size}})
	if err == nil {
		t.Fatal("etag")
	}
	upload(t, m, ctx, u)
	a := done(t, m, ctx, u)
	if a.State != "ready" || a.Kind != KindVideo {
		t.Fatal(a)
	}
	request(t, m, other, "GET", "/assets/"+a.ID, "", 404, nil)
	attack := start(t, m, c, other, false)
	attack, err = m.ProveUpload(other, attack.ID, ev)
	must(t, err)
	if attack.State != "uploading" {
		t.Fatal("nonce replay")
	}
	forged := start(t, m, c, other, false)
	forged, err = m.ProveUpload(other, forged.ID, evidence(forged, c.file, true))
	must(t, err)
	if forged.State != "proving" {
		t.Fatal("expected second gate")
	}
	runJobs(t, m, ctx)
	forged, err = m.GetUpload(other, forged.ID)
	must(t, err)
	if forged.State != "uploading" || forged.AssetID != "" {
		t.Fatal("bad full proof accepted")
	}
	v := start(t, m, c, other, false)
	valid := evidence(v, c.file, false)
	_, err = m.ProveUpload(other, v.ID, valid)
	must(t, err)
	_, err = m.ProveUpload(other, v.ID, valid)
	must(t, err)
	b := done(t, m, other, v)
	if b.ID == a.ID || b.blob != a.blob || b.version != a.version {
		t.Fatal("expected independent assets and shared physical content")
	}
	var ticket Ticket
	request(t, m, ctx, "POST", "/assets/"+a.ID+"/play", "", 200, &ticket)
	if !strings.HasPrefix(ticket.URL, "https://cdn.example.com/vora/v1/a/") || !strings.HasSuffix(ticket.URL, "/master.m3u8") {
		t.Fatal(ticket)
	}
	var updated Asset
	request(t, m, ctx, "PATCH", "/assets/"+a.ID, `{"name":"changed","metadata":{"hello":1}}`, 200, &updated)
	if updated.Name != "changed" || len(updated.Metadata) != 1 {
		t.Fatal(updated)
	}
	request(t, m, ctx, "GET", "/assets?q=cha&state=ready&limit=10", "", 200, nil)
	tx, err := m.cfg.DB.Begin(ctx)
	must(t, err)
	defer tx.Rollback(ctx)
	ref := Reference{"post", "123", "hidden"}
	must(t, m.WithTx(tx).Bind(ctx, a.ID, ref))
	must(t, tx.Rollback(ctx))
	must(t, m.Bind(ctx, a.ID, ref))
	var conflict Error
	request(t, m, ctx, "POST", "/assets/"+a.ID+"/trash", "", 409, &conflict)
	if len(conflict.References) > 0 || conflict.Code != "in_use" {
		t.Fatal("leaked hidden reference")
	}
	must(t, m.Unbind(ctx, a.ID, ref))
	for _, op := range []string{"offline", "trash", "restore"} {
		request(t, m, ctx, "POST", "/assets/"+a.ID+"/"+op, "", 200, nil)
	}
	request(t, m, ctx, "POST", "/assets/"+a.ID+"/play", "", 409, nil)
	for _, op := range []string{"publish", "trash"} {
		request(t, m, ctx, "POST", "/assets/"+a.ID+"/"+op, "", 200, nil)
	}
	request(t, m, ctx, "DELETE", "/assets/"+a.ID, "", 204, nil)
	must(t, m.Sweep(ctx))
	request(t, m, other, "POST", "/assets/"+b.ID+"/play", "", 200, nil)
	request(t, m, other, "POST", "/assets/"+b.ID+"/trash", "", 200, nil)
	_, err = m.cfg.DB.Exec(ctx, "UPDATE vora_assets SET trashed_at=now()-interval '31 days'")
	must(t, err)
	must(t, m.Sweep(ctx))
	_, err = m.cfg.DB.Exec(ctx, "UPDATE vora_blobs SET collect_at=now()")
	must(t, err)
	must(t, m.Sweep(ctx))
	runJobs(t, m, ctx)
	if len(c.deleted) != 3 || len(c.keys) != 0 {
		t.Fatal(c.deleted)
	}
}

func TestConcurrentDedupAndVersion(t *testing.T) {
	for _, kind := range []MediaKind{KindAudio, KindVideo} {
		t.Run(string(kind), func(t *testing.T) {
			testConcurrentDedupAndVersion(t, kind)
		})
	}
}

func testConcurrentDedupAndVersion(t *testing.T, kind MediaKind) {
	m, c, ctx := testMedia(t)
	c.kind = kind
	var sessions []Upload
	for range 8 {
		u := start(t, m, c, ctx, true)
		upload(t, m, ctx, u)
		sessions = append(sessions, u)
	}
	var wg sync.WaitGroup
	for range 5 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				ok, err := m.RunOnce(ctx)
				if err != nil {
					t.Error(err)
					return
				}
				if !ok {
					return
				}
			}
		}()
	}
	wg.Wait()
	runJobs(t, m, ctx)
	var version string
	var a Asset
	for _, u := range sessions {
		a = done(t, m, ctx, u)
		if a.State != "ready" || a.Kind != kind || a.version == "" || version != "" && a.version != version {
			t.Fatal(a)
		}
		version = a.version
	}
	encodes := 0
	for _, task := range c.tasks {
		if task.Kind == "transcode" {
			encodes++
		}
	}
	if encodes != 1 || len(c.keys) != 1 {
		t.Fatalf("%d encodes, %d files", encodes, len(c.keys))
	}
	c.failEncode = true
	_, err := m.Transcode(ctx, a.ID)
	must(t, err)
	runJobs(t, m, ctx)
	a, err = m.Get(ctx, a.ID)
	must(t, err)
	if a.State != "ready" || a.Error == "" || a.version != version {
		t.Fatal("old version lost", a)
	}
	c.failEncode = false
	_, err = m.RetryTranscode(ctx, a.ID)
	must(t, err)
	runJobs(t, m, ctx)
	a, err = m.Get(ctx, a.ID)
	must(t, err)
	if a.version == version || a.State != "ready" {
		t.Fatal(a)
	}
}
func TestRetryAndCancel(t *testing.T) {
	m, c, ctx := testMedia(t)
	c.failSubmit = true
	c.failTask = true
	u := start(t, m, c, ctx, true)
	upload(t, m, ctx, u)
	for range 3 {
		runJobs(t, m, ctx)
		_, err := m.cfg.DB.Exec(ctx, "UPDATE vora_jobs SET run_at=now() WHERE finished_at IS NULL")
		must(t, err)
	}
	a := done(t, m, ctx, u)
	if a.Kind != KindFile || a.State != "ready" || len(c.submissions) != 3 || c.submissions[0] != c.submissions[1] || c.submissions[2] == c.submissions[1] {
		t.Fatal(a, c.submissions)
	}
	request(t, m, ctx, "POST", "/assets/"+a.ID+"/play", "", 409, nil)
	request(t, m, ctx, "POST", "/assets/"+a.ID+"/download", "", 200, nil)
	cancel := start(t, m, c, ctx, true)
	upload(t, m, ctx, cancel)
	must(t, m.CancelUpload(ctx, cancel.ID))
	runJobs(t, m, ctx)
	cancel, err := m.GetUpload(ctx, cancel.ID)
	must(t, err)
	if cancel.State != "canceled" || cancel.AssetID != "" {
		t.Fatal(cancel)
	}
}
