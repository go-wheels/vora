package vora

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Exercise the actual SDK, Worker, HTTP routes, SQL and scheduler. Only the
// cloud services are simulated, including a separate HTTP origin for PUTs.
func TestSDKContract(t *testing.T) {
	if os.Getenv("VORA_TEST_SDK") != "1" {
		t.Skip("build web/ and set VORA_TEST_SDK=1")
	}
	if os.Getenv("VORA_TEST_DSN") == "" {
		t.Fatal("VORA_TEST_SDK requires VORA_TEST_DSN")
	}
	m, c, ctx := testMedia(t)
	c.file = bytes.Repeat([]byte{0x56}, 307201)
	c.kind = KindAudio
	m.cfg.SpaceQuotaBytes = int64(len(c.file))
	m.cfg.MaxOpenUploads = 1
	m.cfg.PartSize = 100 << 10
	m.cfg.Profile = "contract-v3"
	m.cfg.PollInterval = 20 * time.Millisecond
	store := &sdkStorage{memoryCloud: c, parts: make(map[string][]Part)}
	oss := httptest.NewServer(http.HandlerFunc(store.put))
	defer oss.Close()
	store.url = oss.URL
	m.cloud = store
	var lost atomic.Bool
	api := m.Handler()
	host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		space := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if space != "one" && space != "two" {
			w.WriteHeader(403)
			return
		}
		r = r.WithContext(context.WithValue(r.Context(), who{}, Principal{Space: space, ID: "owner"}))
		if r.Method == "POST" && r.URL.Path == "/media/uploads" && lost.CompareAndSwap(false, true) {
			// The transaction commits, but a proxy returns 503 before the ID reaches the SDK.
			rr := httptest.NewRecorder()
			api.ServeHTTP(rr, r)
			if rr.Code != 200 {
				t.Errorf("first creation returned %d", rr.Code)
			}
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		api.ServeHTTP(w, r)
	}))
	defer host.Close()
	ctx, stop := context.WithTimeout(ctx, 45*time.Second)
	finished := make(chan struct{})
	go func() { defer close(finished); _ = m.Run(ctx) }()
	defer func() { stop(); <-finished }()
	cmd := exec.CommandContext(ctx, "node", "web/test/contract.mjs", host.URL+"/media")
	// The browser process needs no database credentials.
	cmd.Env = append(os.Environ(), "VORA_TEST_DSN=")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("SDK contract: %v\n%s", err, out)
	}
	var sessions, canceled, proofs, transcodes int
	must(t, m.cfg.DB.QueryRow(ctx, `SELECT (SELECT count(*) FROM vora_uploads),
 (SELECT count(*) FROM vora_uploads WHERE state='canceled'),
 count(*) FILTER (WHERE kind='prove'), count(*) FILTER (WHERE kind='transcode') FROM vora_jobs`).Scan(&sessions, &canceled, &proofs, &transcodes))
	if !lost.Load() || sessions != 3 || canceled != 1 || proofs != 1 || transcodes != 1 || store.puts.Load() != 4 {
		t.Fatalf("sessions %d canceled %d proofs %d transcodes %d PUTs %d", sessions, canceled, proofs, transcodes, store.puts.Load())
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, task := range c.tasks {
		if !task.ValidInput() || (task.Kind == "transcode" && task.Profile != m.cfg.Profile) {
			t.Fatalf("invalid %s task or unexpected profile", task.Kind)
		}
	}
}

type sdkStorage struct {
	*memoryCloud
	url     string
	puts    atomic.Int32
	partsMu sync.Mutex
	parts   map[string][]Part
}

func (s *sdkStorage) SignPart(_ context.Context, _ string, upload string, n int, _ int64, _ time.Duration) (SignedPart, error) {
	return SignedPart{Number: n, URL: fmt.Sprintf("%s/%s/%d", s.url, upload, n), Headers: map[string]string{"Content-Type": "application/octet-stream"}}, nil
}

func (s *sdkStorage) Parts(_ context.Context, _ string, upload string) ([]Part, error) {
	s.partsMu.Lock()
	defer s.partsMu.Unlock()
	return append([]Part(nil), s.parts[upload]...), nil
}

func (s *sdkStorage) put(w http.ResponseWriter, r *http.Request) {
	upload, part, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	n, err := strconv.Atoi(part)
	if err != nil || n < 1 || n > 4 || r.Method != "PUT" || r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
		w.WriteHeader(400)
		return
	}
	const size = 100 << 10
	start := (n - 1) * size
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, size))
	if err != nil || !bytes.Equal(data, s.file[start:min(start+size, len(s.file))]) {
		w.WriteHeader(400)
		return
	}
	tag := fmt.Sprintf("\"part-%d\"", n)
	s.partsMu.Lock()
	s.parts[upload] = append(s.parts[upload], Part{Number: n, ETag: tag, Size: int64(len(data))})
	s.partsMu.Unlock()
	s.puts.Add(1)
	w.Header().Set("ETag", tag)
	w.WriteHeader(200)
}
