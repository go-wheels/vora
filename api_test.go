package vora

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

func TestUploadAuthorizationBeforeConnection(t *testing.T) {
	m, c, ctx := testMediaWithMaxConns(t, 1)
	m.cfg.Authorizer = conditionalPolicy{allow: func(action Action, _ Target) bool {
		if action != ActionUpload {
			return false
		}
		check, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		if err := m.cfg.DB.Ping(check); err != nil {
			t.Errorf("upload policy blocked by transaction: %v", err)
			return false
		}
		return true
	}}
	u := start(t, m, c, ctx, false)
	_, err := m.ProveUpload(ctx, u.ID, evidence(u, c.file, false))
	must(t, err)
	upload(t, m, ctx, u)
	_, err = m.RetryUpload(ctx, u.ID)
	must(t, err)
	other := start(t, m, c, ctx, true)
	must(t, m.CancelUpload(ctx, other.ID))
}

func TestMetadataRoundTrip(t *testing.T) {
	m, c, ctx := testMedia(t)
	a := readyAsset(t, m, c, ctx)
	path := "/assets/" + a.ID
	const number = "9007199254740993"
	var patched struct{ Metadata map[string]json.RawMessage }
	request(t, m, ctx, "PATCH", path, `{"metadata":{"nested":[`+number+`],"literal":"\\u0000"}}`, 200, &patched)
	if string(patched.Metadata["nested"]) != "["+number+"]" {
		t.Fatalf("PATCH lost precision: %s", patched.Metadata["nested"])
	}
	for _, body := range []string{
		`{"name":"bad","metadata":{"bad":"\u0000"}}`,
		`{"metadata":{"\u0000":true}}`,
		`{"metadata":{"value":1e1000000}}`,
		`{"metadata":{"value":1e-17000}}`,
		`{"metadata":{"value":` + strings.Repeat("[", 64) + `0` + strings.Repeat("]", 64) + `}}`,
		`{"metadata":{"value":"` + strings.Repeat("a", 32<<10) + `"}}`,
	} {
		request(t, m, ctx, "PATCH", path, body, 400, nil)
	}
	got, err := m.Get(ctx, a.ID)
	must(t, err)
	if got.Name != a.Name || got.Metadata["nested"].([]any)[0] != json.Number(number) || got.Metadata["literal"] != `\u0000` {
		t.Fatalf("bad stored metadata: %+v", got)
	}
	body, err := json.Marshal(AssetChanges{Metadata: map[string]any{}})
	must(t, err)
	var cleared Asset
	request(t, m, ctx, "PATCH", path, string(body), 200, &cleared)
	if cleared.Metadata == nil || len(cleared.Metadata) != 0 {
		t.Fatalf("clear returned %+v", cleared)
	}
}

func TestCheckSchema(t *testing.T) {
	m, _, ctx := testMedia(t)
	must(t, CheckSchema(ctx, m.cfg.DB))
	_, err := m.cfg.DB.Exec(ctx, "ALTER TABLE vora_jobs RENAME COLUMN multipart_id TO missing_column")
	must(t, err)
	for _, check := range []func(context.Context, *pgxpool.Pool) error{CheckSchema, InitSchema} {
		if check(ctx, nil) == nil {
			t.Fatal("nil pool accepted")
		}
		var pg interface{ SQLState() string }
		err := check(ctx, m.cfg.DB)
		if !errors.As(err, &pg) || pg.SQLState() != "42703" {
			t.Fatalf("missing job column accepted: %v", err)
		}
	}
}

func TestJobArguments(t *testing.T) {
	m, _, ctx := testMedia(t)
	for _, args := range [][3]string{{"abort", "multipart", ""}, {"transcode", "", "profile"}, {"delete", "", "multipart"}} {
		_, err := m.cfg.DB.Exec(ctx, "INSERT INTO vora_jobs(id,kind,target,task_id,profile,multipart_id) VALUES($1,$2,$3,$4,$5,$6)", id(), args[0], id(), id(), args[1], args[2])
		var pg interface{ SQLState() string }
		if !errors.As(err, &pg) || pg.SQLState() != "23514" {
			t.Errorf("invalid %s arguments: %v", args[0], err)
		}
	}
}

func TestHTTPMountPath(t *testing.T) {
	m, _, ctx := testMedia(t)
	for _, tt := range []struct{ base, ok, missing string }{
		{"", "/media/assets", "/assets"},
		{"/api/videos/", "/api/videos/assets", "/assets"},
		{"/", "/assets", "/media/assets"},
	} {
		cfg := m.cfg
		cfg.BasePath = tt.base
		mounted, err := newMedia(cfg, m.cloud)
		must(t, err)
		handler := mounted.Handler()
		for path, status := range map[string]int{tt.ok: 200, tt.missing: 404} {
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, httptest.NewRequest("GET", path, nil).WithContext(ctx))
			if w.Code != status {
				t.Errorf("mount %q: GET %s got %d, want %d", tt.base, path, w.Code, status)
			}
		}
	}
}

func TestInvalidConfig(t *testing.T) {
	cfg := Config{DB: &pgxpool.Pool{}, Authorizer: testPolicy{}, CDN: CDNConfig{Host: "cdn.example.com", KeyID: "a", Secret: random(32)}}
	if _, err := newMedia(cfg, &memoryCloud{}); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"relative", "//", "/a//", "/a/../b", "/{id}", "/a b", "/a%2fb", "/a?b", "/bad\x00path"} {
		opt := cfg
		opt.BasePath = path
		if _, err := newMedia(opt, &memoryCloud{}); err == nil {
			t.Errorf("accepted base path %q", path)
		}
	}
	for _, profile := range []string{" ", "a\x00b", "\xff", strings.Repeat("x", 129)} {
		opt := cfg
		opt.Profile = profile
		if _, err := newMedia(opt, &memoryCloud{}); err == nil {
			t.Errorf("accepted profile %q", profile)
		}
	}
}
