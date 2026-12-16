package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestInvalidDatabaseURLKeepsSecretsOutOfLogs(t *testing.T) {
	t.Setenv("VORA_DATABASE_URL", "postgres://localhost/vora?password=private-value&pool_max_conns=invalid")
	if _, err := demoDBConfig(); err == nil || strings.Contains(err.Error(), "private-value") {
		t.Fatal("unsafe database configuration error")
	}
}

func TestDemoDatabaseTLS(t *testing.T) {
	for _, tc := range []struct {
		name, dsn, mode string
		tls             bool
	}{
		{"default", "postgres://localhost/vora", "", true},
		{"environment", "host=localhost dbname=vora", "disable", false},
		{"local", "postgres://localhost/vora?sslmode=disable", "", false},
		{"dsn overrides environment", "host=localhost sslmode=require", "disable", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("VORA_DATABASE_URL", tc.dsn)
			t.Setenv("PGSSLMODE", tc.mode)
			cfg, err := demoDBConfig()
			if err != nil {
				t.Fatal(err)
			}
			if (cfg.ConnConfig.TLSConfig != nil) != tc.tls || len(cfg.ConnConfig.Fallbacks) != 0 {
				t.Fatal("unexpected TLS setting or fallback connection")
			}
		})
	}
}

func TestDemoOrigin(t *testing.T) {
	const host = "127.0.0.1:17890"
	const origin = "http://" + host
	handler := demoHandler(host, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	for _, tc := range []struct {
		method, host, origin, site string
		want                       int
	}{
		{"GET", host, "", "none", 204},
		{"POST", host, origin, "same-origin", 204},
		{"POST", host, "", "same-origin", 403},
		{"POST", host, "null", "", 403},
		{"POST", host, "http://127.0.0.1:17891", "", 403},
		{"GET", host, "", "same-site", 403},
		{"GET", host, "", "cross-site", 403},
		{"GET", "other.example", "", "", 403},
	} {
		req := httptest.NewRequest(tc.method, origin+"/media/assets", nil)
		req.Host = tc.host
		req.Header.Set("Origin", tc.origin)
		req.Header.Set("Sec-Fetch-Site", tc.site)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != tc.want {
			t.Errorf("%+v: got %d", tc, rec.Code)
		}
	}
}

func TestDemoStaticFiles(t *testing.T) {
	t.Chdir(t.TempDir())
	for _, path := range []string{"web/example/index.html", "web/example/.env", "web/dist/index.js", "web/dist/private.json"} {
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(path), 0600); err != nil {
			t.Fatal(err)
		}
	}
	const host = "127.0.0.1:17890"
	handler := demoHandler(host, http.NotFoundHandler())
	for path, want := range map[string]int{
		"/": 200, "/dist/index.js": 200, "/.env": 404, "/%2eenv": 404, "/dist/": 404, "/dist/private.json": 404,
	} {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest("GET", "http://"+host+path, nil))
		if rec.Code != want || rec.Header().Get("Cross-Origin-Resource-Policy") != "same-origin" {
			t.Errorf("%s: got %d %v", path, rec.Code, rec.Header())
		}
	}
}
