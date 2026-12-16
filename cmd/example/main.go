// Command example is a loopback-only integration demo. It uses real Alibaba
// Cloud resources and a single demo identity. Never expose this policy online.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/go-wheels/vora"
	"github.com/jackc/pgx/v5/pgxpool"
)

type demoPolicy struct{}

func (demoPolicy) Principal(context.Context) (vora.Principal, error) {
	return vora.Principal{Space: "local-demo", ID: "demo"}, nil
}
func (demoPolicy) Allow(_ context.Context, p vora.Principal, action vora.Action, t vora.Target) bool {
	if p.Space != "local-demo" || p.ID != "demo" || t.OwnerID != "" && t.OwnerID != p.ID {
		return false
	}
	switch action {
	case vora.ActionUpload, vora.ActionUsage, vora.ActionList, vora.ActionRead,
		vora.ActionUpdate, vora.ActionReuse, vora.ActionRefs, vora.ActionBind, vora.ActionUnbind,
		vora.ActionPlay, vora.ActionCover, vora.ActionDownload, vora.ActionOffline, vora.ActionPublish,
		vora.ActionTrash, vora.ActionRestore, vora.ActionPurge, vora.ActionRetry, vora.ActionTranscode:
		return true
	default:
		return false
	}
}

func demoHandler(addr string, media http.Handler) http.Handler {
	mux := http.NewServeMux()
	mux.Handle("/media/", media)
	// Serve only the demo and its modules. Directory listings, dotfiles and
	// local configuration in the working tree must stay private.
	file := func(route, path string) {
		mux.HandleFunc("GET "+route, func(w http.ResponseWriter, r *http.Request) {
			http.ServeFile(w, r, path)
		})
	}
	file("/{$}", "web/example/index.html")
	file("/index.html", "web/example/index.html")
	file("/demo.css", "web/example/demo.css")
	file("/demo.js", "web/example/demo.js")
	for _, name := range []string{"index.js", "assets.js", "core.js", "player.js", "upload.js",
		"checkpoint.js", "transfer.js", "hash-worker.js", "demo-hls.mjs"} {
		file("/dist/"+name, "web/dist/"+name)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin, site := r.Header.Get("Origin"), r.Header.Get("Sec-Fetch-Site")
		if r.Host != addr || (origin != "" && origin != "http://"+addr) ||
			(site != "" && site != "same-origin" && site != "none") ||
			(r.Method != "GET" && r.Method != "HEAD" && origin == "") {
			http.Error(w, "local browser requests only", http.StatusForbidden)
			return
		}
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Cross-Origin-Resource-Policy", "same-origin")
		mux.ServeHTTP(w, r)
	})
}

func main() {
	initSchema := flag.Bool("init-schema", false, "create Vora tables and indexes, then exit")
	port := flag.Int("port", 17890, "loopback HTTP port")
	flag.Parse()
	if *port < 1 || *port > 65535 {
		log.Fatal("invalid port")
	}
	if err := run(*initSchema, fmt.Sprintf("127.0.0.1:%d", *port)); err != nil {
		log.Fatal(err)
	}
}

func demoDBConfig() (*pgxpool.Config, error) {
	dsn := os.Getenv("VORA_DATABASE_URL")
	if dsn == "" {
		return nil, errors.New("set VORA_DATABASE_URL")
	}
	// Only the demo process sets this default. An explicit DSN takes
	// precedence, including sslmode=disable for local development.
	if os.Getenv("PGSSLMODE") == "" {
		if err := os.Setenv("PGSSLMODE", "require"); err != nil {
			return nil, err
		}
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		// pgx parse errors may echo credentials from a malformed DSN.
		return nil, errors.New("invalid VORA_DATABASE_URL or PostgreSQL environment")
	}
	return cfg, nil
}

func demoCDNConfig() (vora.CDNConfig, error) {
	env := os.Getenv
	cfg := vora.CDNConfig{
		Host: env("VORA_CDN_HOST"), KeyID: env("VORA_CDN_KEY_ID"), Secret: env("VORA_CDN_SECRET"),
		TypeAKey: env("VORA_CDN_TYPE_A_KEY"),
	}
	if value := env("VORA_CDN_TYPE_A_TTL"); value != "" {
		ttl, err := time.ParseDuration(value)
		if err != nil || ttl <= 0 || ttl%time.Second != 0 {
			return vora.CDNConfig{}, errors.New("set VORA_CDN_TYPE_A_TTL to a positive whole-second duration such as 30m")
		}
		cfg.TypeATTL = ttl
	}
	return cfg, nil
}

func run(initSchema bool, addr string) error {
	cfg, err := demoDBConfig()
	if err != nil {
		return err
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	cfg.MaxConns = 12
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return err
	}
	defer pool.Close()
	if initSchema {
		return vora.InitSchema(ctx, pool)
	}
	cdn, err := demoCDNConfig()
	if err != nil {
		return err
	}
	env := os.Getenv
	media, err := vora.New(vora.Config{
		DB: pool, Authorizer: demoPolicy{},
		OSS: vora.OSSConfig{
			Region: env("VORA_REGION"), Bucket: env("VORA_BUCKET"), Prefix: env("VORA_PREFIX"),
			Endpoint: env("VORA_OSS_ENDPOINT"), UploadEndpoint: env("VORA_UPLOAD_ENDPOINT"),
		},
		FC:      vora.FCConfig{Endpoint: env("VORA_FC_ENDPOINT")},
		Profile: env("VORA_PROFILE"),
		CDN:     cdn,
	})
	if err != nil {
		return err
	}
	if err = vora.CheckSchema(ctx, pool); err != nil {
		return errors.New("check database access and schema.sql. For a fresh schema run go run ./cmd/example -init-schema")
	}
	srv := http.Server{Addr: addr, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 30 * time.Second, IdleTimeout: 60 * time.Second,
		Handler: demoHandler(addr, media.Handler())}
	stopped := make(chan struct{})
	go func() { defer close(stopped); _ = media.Run(ctx) }()
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		<-ctx.Done()
		grace, done := context.WithTimeout(context.Background(), 8*time.Second)
		defer done()
		if err := srv.Shutdown(grace); err != nil {
			_ = srv.Close()
		}
	}()
	log.Printf("Vora demo http://%s (real OSS, FC and CDN)", addr)
	err = srv.ListenAndServe()
	cancel()
	<-drained
	<-stopped
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}
