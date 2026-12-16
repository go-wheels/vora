package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	"github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss"
	"github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss/credentials"
	"github.com/go-wheels/vora/internal/protocol"
)

func TestSingleBucketConfig(t *testing.T) {
	t.Setenv("VORA_REGION", "cn-hangzhou")
	t.Setenv("VORA_BUCKET", "assets")
	t.Setenv("VORA_PREFIX", "")
	t.Setenv("VORA_MAX_MEDIA_SECONDS", "")
	t.Setenv("VORA_PROFILE", "")
	for _, mode := range []string{"verify", "transcode"} {
		t.Setenv("VORA_MODE", mode)
		worker, err := New()
		if err != nil {
			t.Fatalf("single bucket configuration for %s: %v", mode, err)
		}
		if worker.(handler).prefix != "vora/" {
			t.Fatalf("missing default storage prefix for %s", mode)
		}
	}
	t.Setenv("VORA_PREFIX", "team_a/media-1")
	worker, err := New()
	if err != nil || worker.(handler).prefix != "team_a/media-1/" {
		t.Fatalf("custom prefix: %v", err)
	}
	for _, bucket := range []string{"", "assets/task"} {
		t.Setenv("VORA_BUCKET", bucket)
		if _, err := New(); err == nil {
			t.Errorf("accepted invalid bucket %q", bucket)
		}
	}
	t.Setenv("VORA_BUCKET", "assets")
	t.Setenv("VORA_PREFIX", "../other")
	if _, err := New(); err == nil {
		t.Fatal("accepted invalid storage prefix")
	}
}

func TestMediaDurationConfig(t *testing.T) {
	t.Setenv("VORA_PROFILE", "")
	t.Setenv("VORA_REGION", "cn-hangzhou")
	t.Setenv("VORA_BUCKET", "assets")
	t.Setenv("VORA_MODE", "transcode")
	t.Setenv("VORA_PREFIX", "")
	for _, value := range []string{"-1", "2h", "1.5", "2147483648"} {
		t.Setenv("VORA_MAX_MEDIA_SECONDS", value)
		if _, err := New(); err == nil {
			t.Errorf("accepted invalid duration %q", value)
		}
	}
	for value, want := range map[string]durationLimit{"": 7200, "0": 0, "90": 90} {
		t.Setenv("VORA_MAX_MEDIA_SECONDS", value)
		w, err := New()
		if err != nil || w.(handler).maxSeconds != want {
			t.Fatalf("duration %q: %v", value, err)
		}
	}
}

func TestProfileConfig(t *testing.T) {
	t.Setenv("VORA_REGION", "cn-hangzhou")
	t.Setenv("VORA_BUCKET", "assets")
	t.Setenv("VORA_MODE", "transcode")
	t.Setenv("VORA_PREFIX", "")
	t.Setenv("VORA_MAX_MEDIA_SECONDS", "")
	for value, want := range map[string]string{"": protocol.DefaultProfile, "recipe-3": "recipe-3"} {
		t.Setenv("VORA_PROFILE", value)
		w, err := New()
		if err != nil || w.(handler).profile != want {
			t.Fatalf("profile %q: %v", value, err)
		}
	}
	for _, value := range []string{"  ", strings.Repeat("a", 129)} {
		t.Setenv("VORA_PROFILE", value)
		if _, err := New(); err == nil {
			t.Errorf("invalid profile %q", value)
		}
	}
}

func TestPrivateInvoke(t *testing.T) {
	h := handler{prefix: "team/media/", mode: "verify"}
	const id = "00000000000000000000000000000001"
	task := protocol.Task{ID: id, Kind: "verify", Prefix: h.prefix, Key: "original/" + id, Size: 9}
	if !h.accepts(task) {
		t.Fatal("expected valid task")
	}
	task.MediaKind = protocol.KindAudio
	if h.accepts(task) {
		t.Fatal("caller selected type before verification")
	}
	task.MediaKind = ""
	for _, invalid := range []string{"", "1234", id[:31], id + "0", "A" + id[1:], "g" + id[1:], "../" + id, "vora-" + id} {
		other := task
		other.ID = invalid
		if h.accepts(other) {
			t.Errorf("accepted task ID %q", invalid)
		}
	}
	for _, prefix := range []string{"", "team/", "team/media", "team/media2/", "team/media/extra/", "team/media/../other/"} {
		other := task
		other.Prefix = prefix
		payload, err := json.Marshal(other)
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest("POST", "/invoke", bytes.NewReader(payload))
		req.Header.Set("X-Fc-Control-Path", "/invoke")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("prefix %q reached credential lookup", prefix)
		}
	}
	payload, _ := json.Marshal(task)
	req := httptest.NewRequest("POST", "/invoke", bytes.NewReader(payload))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != 404 {
		t.Fatal("accepted public invocation")
	}
	for path, status := range map[string]int{"/invoke?other": 404, "/invoke": 500} {
		req := httptest.NewRequest("POST", path, bytes.NewReader(payload))
		req.Header.Set("X-Fc-Control-Path", "/invoke")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != status || (status == 500 && strings.TrimSpace(w.Body.String()) != "missing FC role") {
			t.Fatalf("%s without a role: %d %q", path, w.Code, w.Body.String())
		}
	}
	task.Kind = "prove"
	task.Nonce = strings.Repeat("a", 64)
	if h.accepts(task) {
		t.Fatal("accepted missing proof")
	}
	task.Proof = strings.Repeat("b", 64)
	if !h.accepts(task) {
		t.Fatal("rejected proof task")
	}
	task.Kind = "transcode"
	task.Profile = protocol.DefaultProfile
	task.MediaKind = protocol.KindVideo
	task.Version = id
	task.Proof, task.Nonce = "", ""
	if h.accepts(task) {
		t.Fatal("wrong function")
	}
	h.mode = "transcode"
	h.profile = protocol.DefaultProfile
	for _, kind := range []protocol.MediaKind{"", protocol.KindFile, "image", protocol.KindAudio, protocol.KindVideo} {
		task.MediaKind = kind
		if h.accepts(task) != (kind == protocol.KindAudio || kind == protocol.KindVideo) {
			t.Fatalf("unexpected transcode acceptance for %q", kind)
		}
	}
	task.Version = strings.Repeat("b", 32)
	if h.accepts(task) {
		t.Fatal("accepted another attempt's output directory")
	}
	task.Version = id
	for _, s := range []string{
		"https://invalid.example", "original/../other", "original/" + id + "?version", "/original/" + id, "original/",
		h.prefix + "original/" + id, "task/" + id + ".json", "vod/" + id + "/master.m3u8", "cover/" + id + ".jpg",
	} {
		task.Key = s
		if h.accepts(task) {
			t.Errorf("unexpected key %q", s)
		}
	}
}

func TestProfileMismatchIsTerminal(t *testing.T) {
	h := handler{bucket: "assets", prefix: "vora/", mode: "transcode", profile: protocol.DefaultProfile}
	const id = "00000000000000000000000000000003"
	task := protocol.Task{ID: id, Version: id, Kind: "transcode", MediaKind: protocol.KindVideo, Profile: "other", Prefix: h.prefix, Key: protocol.OriginalKey(id), Size: 9}
	if !h.accepts(task) {
		t.Fatal("deployment mismatch rejected as an invalid event")
	}
	var writes atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "PUT" || r.URL.Path != "/assets/vora/task/"+id+".json" || r.Header.Get("X-Oss-Forbid-Overwrite") != "true" {
			t.Errorf("unexpected media access %s %s", r.Method, r.URL.Path)
			http.Error(w, "unexpected", 403)
			return
		}
		var result protocol.Result
		if err := json.NewDecoder(r.Body).Decode(&result); err != nil || result.ID != id || result.Error != "profile_mismatch" || result.OutputBytes != 0 {
			t.Error("missing terminal failure")
		}
		writes.Add(1)
	}))
	defer srv.Close()
	client := oss.NewClient(oss.LoadDefaultConfig().WithRegion("cn-hangzhou").WithUsePathStyle(true).
		WithEndpoint(srv.URL).WithCredentialsProvider(credentials.NewStaticCredentialsProvider("test", "test", "test")))
	if err := h.execute(t.Context(), client, task); err != nil || writes.Load() != 1 {
		t.Fatalf("expected a single terminal result: %v", err)
	}
}

type slowResultStore struct{}

func (slowResultStore) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method == http.MethodHead {
		// The source changed just before the processing budget ran out.
		deadline, ok := r.Context().Deadline()
		if !ok {
			return nil, errors.New("missing processing deadline")
		}
		time.Sleep(time.Until(deadline) - time.Second)
		w := httptest.NewRecorder()
		w.Header().Set("Content-Length", "1")
		return w.Result(), nil
	}
	if r.Method != http.MethodPut {
		return nil, errors.New("unexpected request")
	}
	defer r.Body.Close()
	select {
	case <-r.Context().Done():
		return nil, r.Context().Err()
	case <-time.After(time.Minute):
		return nil, errors.New("result stalled past invocation limit")
	}
}

func TestResultCommitDeadline(t *testing.T) {
	for kind, limit := range map[string]time.Duration{"prove": 2 * time.Minute, "verify": time.Hour, "transcode": 24 * time.Hour} {
		t.Run(kind, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := handler{bucket: "assets", prefix: "vora/"}
				const id = "00000000000000000000000000000003"
				task := protocol.Task{ID: id, Kind: kind, Prefix: h.prefix, Key: protocol.OriginalKey(id), Size: 9}
				client := oss.NewClient(oss.LoadDefaultConfig().WithRegion("cn-hangzhou").WithRetryMaxAttempts(1).
					WithHttpClient(&http.Client{Transport: slowResultStore{}}).
					WithCredentialsProvider(credentials.NewStaticCredentialsProvider("test", "test", "test")))
				start := time.Now()
				err := h.execute(t.Context(), client, task)
				if elapsed := time.Since(start); !errors.Is(err, context.DeadlineExceeded) || elapsed >= limit {
					t.Fatalf("result commit took %v of %v: %v", elapsed, limit, err)
				}
			})
		})
	}
}

func TestResultCommit(t *testing.T) {
	h := handler{bucket: "assets", prefix: "vora/", mode: "verify"}
	const id = "00000000000000000000000000000003"
	task := protocol.Task{ID: id, Kind: "verify", Prefix: h.prefix, Key: "original/" + id, Size: 9}
	outputs := map[string]string{
		"application/json": "task/" + id + ".json",
		"video/mp2t":       "vod/" + id + "/v0/000000.ts",
		playlistMIME:       "vod/" + id + "/master.m3u8",
		"image/jpeg":       "cover/" + id + ".jpg",
	}
	for _, code := range []string{"FileAlreadyExists", "FileImmutable"} {
		t.Run(code, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == "HEAD" {
					// A changed source produces a deterministic terminal result.
					w.Header().Set("Content-Length", "1")
					return
				}
				want := outputs[r.Header.Get("Content-Type")]
				if r.Method != "PUT" || want == "" || r.URL.Path != "/assets/vora/"+want || r.Header.Get("X-Oss-Forbid-Overwrite") != "true" {
					t.Errorf("unexpected write %s %s", r.Method, r.URL.Path)
				}
				w.Header().Set("Content-Type", "application/xml")
				w.WriteHeader(http.StatusConflict)
				io.WriteString(w, "<Error><Code>"+code+"</Code><Message>conflict</Message><RequestId>1</RequestId></Error>")
			}))
			defer srv.Close()
			client := oss.NewClient(oss.LoadDefaultConfig().WithRegion("cn-hangzhou").WithUsePathStyle(true).
				WithEndpoint(srv.URL).WithCredentialsProvider(credentials.NewStaticCredentialsProvider("test", "test", "test")))
			if err := h.execute(t.Context(), client, task); (err == nil) != (code == "FileAlreadyExists") {
				t.Fatalf("unexpected result error %v", err)
			}
			for mime, key := range outputs {
				if mime != "application/json" && h.writer(client)(t.Context(), key, mime, []byte("media")) == nil {
					t.Fatalf("ignored conflict on %s", key)
				}
			}
		})
	}
}

type trackedBody struct {
	io.Reader
	closed bool
}

func (b *trackedBody) Close() error {
	b.closed = true
	return nil
}

func TestVerifyClosesSourceBeforeProbe(t *testing.T) {
	for _, readErr := range []error{nil, io.ErrUnexpectedEOF} {
		body := &trackedBody{Reader: strings.NewReader("0000ftyp")}
		if readErr != nil {
			body.Reader = iotest.ErrReader(readErr)
		}
		src := source{size: 8, open: func(context.Context, int64, int64) (io.ReadCloser, error) {
			return body, nil
		}}
		hint, err := verify(t.Context(), protocol.Task{Kind: "verify"}, &src, &protocol.Result{})
		if !body.closed || !errors.Is(err, readErr) || (hint == probeContainer) != (readErr == nil) {
			t.Fatalf("closed=%t hint=%v err=%v", body.closed, hint, err)
		}
	}
}

func TestOSSAndResult(t *testing.T) {
	h := handler{bucket: "assets", prefix: "team/media/", mode: "verify"}
	const id = "00000000000000000000000000000002"
	task := protocol.Task{ID: id, Kind: "verify", Prefix: h.prefix, Key: "original/" + id, Size: 9}
	results := make(chan protocol.Result, 2)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case "HEAD", "GET":
			if r.URL.Path != "/assets/team/media/"+task.Key {
				t.Errorf("unexpected read %s", r.URL.Path)
			}
			w.Header().Set("ETag", `"source-tag"`)
			if r.Method == "HEAD" {
				w.Header().Set("Content-Length", "9")
				return
			}
			if r.Header.Get("If-Match") != `"source-tag"` {
				t.Errorf("unexpected ETag %q", r.Header.Get("If-Match"))
			}
			switch r.Header.Get("Range") {
			case "":
				io.WriteString(w, "123456789")
			case "bytes=3-5":
				w.Header().Set("Content-Range", "bytes 3-5/9")
				w.WriteHeader(206)
				io.WriteString(w, "456")
			default:
				w.WriteHeader(412)
			}
		case "PUT":
			if r.URL.Path != "/assets/team/media/task/"+id+".json" || r.Header.Get("Content-Type") != "application/json" || r.Header.Get("X-Oss-Forbid-Overwrite") != "true" {
				t.Errorf("unexpected result write %s", r.URL.Path)
			}
			var value protocol.Result
			if err := json.NewDecoder(r.Body).Decode(&value); err != nil {
				t.Error(err)
			}
			results <- value
		default:
			w.WriteHeader(403)
		}
	}))
	defer srv.Close()
	client := oss.NewClient(oss.LoadDefaultConfig().WithRegion("cn-hangzhou").WithUsePathStyle(true).
		WithEndpoint(srv.URL).WithCredentialsProvider(credentials.NewStaticCredentialsProvider("test", "test", "test")))
	ctx := t.Context()
	src, err := h.open(ctx, client, task)
	if err != nil {
		t.Fatal(err)
	}
	reader, err := src.open(ctx, 3, 6)
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(reader)
	reader.Close()
	if err != nil || string(got) != "456" {
		t.Fatalf("range %q %v", got, err)
	}
	if err := h.execute(ctx, client, task); err != nil {
		t.Fatal(err)
	}
	if result := <-results; result.ID != task.ID || result.Size != task.Size || result.Kind != protocol.KindFile || result.Secret == "" || result.Error != "" {
		t.Fatal("invalid verification result")
	}
	task.Size++
	if err := h.execute(ctx, client, task); err != nil {
		t.Fatal(err)
	}
	if result := <-results; result.Error != "source_changed" || result.Secret != "" {
		t.Fatal("invalid size accepted")
	}
}

func TestOSSReadResume(t *testing.T) {
	for _, tc := range []struct {
		name  string
		reads int32
		want  error
	}{
		{"interrupted", 2, nil},
		{"changed", 2, rejected("source_changed")},
		{"wrong_tag", 2, rejected("source_changed")},
		{"truncated", 3, io.ErrUnexpectedEOF},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var reads atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("ETag", `"pinned"`)
				if r.Method == http.MethodHead {
					w.Header().Set("Content-Length", "9")
					return
				}
				n := reads.Add(1)
				want := "bytes=3-7"
				if n == 1 {
					want = "bytes=1-7"
				}
				if r.Header.Get("If-Match") != `"pinned"` || r.Header.Get("Range") != want {
					t.Errorf("GET %d: missing ETag or wrong range %q", n, r.Header.Get("Range"))
				}
				if n > 1 && tc.name == "changed" {
					http.Error(w, "changed", http.StatusPreconditionFailed)
					return
				}
				if n == 1 {
					w.Header().Set("Content-Range", "bytes 1-7/9")
					w.Header().Set("Content-Length", "7")
					w.WriteHeader(http.StatusPartialContent)
					io.WriteString(w, "12") // break the connection after two bytes
					return
				}
				if tc.name == "wrong_tag" {
					w.Header().Set("ETag", `"other"`)
				}
				w.Header().Set("Content-Range", "bytes 3-7/9")
				w.Header().Set("Content-Length", "5")
				w.WriteHeader(http.StatusPartialContent)
				if tc.name != "truncated" {
					io.WriteString(w, "34567")
				}
			}))
			defer srv.Close()
			client := oss.NewClient(oss.LoadDefaultConfig().WithRegion("cn-hangzhou").WithUsePathStyle(true).
				WithEndpoint(srv.URL).WithCredentialsProvider(credentials.NewStaticCredentialsProvider("test", "test", "test")))
			h := handler{bucket: "assets", prefix: "vora/"}
			src, err := h.open(t.Context(), client, protocol.Task{Key: "original/" + strings.Repeat("a", 32), Size: 9})
			if err != nil {
				t.Fatal(err)
			}
			r, err := src.stream(t.Context(), 1, 8)
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			got, err := io.ReadAll(r)
			if !errors.Is(err, tc.want) || reads.Load() != tc.reads || (err == nil && string(got) != "1234567") {
				t.Fatalf("reads=%d data=%q err=%v", reads.Load(), got, err)
			}
		})
	}
}

func TestCanceledReadDoesNotResume(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var reads int
	body := &trackedBody{Reader: iotest.ErrReader(io.ErrUnexpectedEOF)}
	src := source{size: 1, open: func(context.Context, int64, int64) (io.ReadCloser, error) {
		reads++
		cancel()
		return body, nil
	}}
	_, err := verify(ctx, protocol.Task{Kind: "verify"}, &src, &protocol.Result{})
	if !errors.Is(err, context.Canceled) || !body.closed || reads != 1 {
		t.Fatalf("reads=%d closed=%t error=%v", reads, body.closed, err)
	}
}

func TestRelay(t *testing.T) {
	src := memory([]byte("0123456789"))
	putErr := errors.New("OSS unavailable")
	put := func(_ context.Context, variant int, file string, data []byte) error {
		if variant != 1 || file != "000000.ts" || string(data) != "x" {
			t.Error("unexpected muxer output", variant, file)
		}
		return putErr
	}
	err := relay(t.Context(), src, put, func(ctx context.Context, base string) error {
		client := http.Client{Transport: &http.Transport{}}
		defer client.CloseIdleConnections()
		request := func(method, url, byteRange string, code int, want string) {
			t.Helper()
			// The client plays FFmpeg, which does not share the relay's context.
			r, _ := http.NewRequestWithContext(t.Context(), method, url, strings.NewReader("x"))
			r.Header.Set("Range", byteRange)
			res, err := client.Do(r)
			if err != nil {
				t.Error(err)
				return
			}
			defer res.Body.Close()
			data, err := io.ReadAll(res.Body)
			if err != nil || res.StatusCode != code || (want != "" && string(data) != want) {
				t.Errorf("%s got %s %q", method, res.Status, data)
			}
		}
		request("GET", base+"source", "bytes=5-7", 206, "567")
		request("GET", base+"source", "bytes=8-", 206, "89")
		request("GET", base+"source", "bytes=0-0,3-4", 416, "")
		request("GET", base+"source", "bytes="+strconv.Itoa(int(src.size))+"-", 416, "")
		request("GET", base+"source?other", "", 404, "")
		for _, name := range []string{"source", "master.m3u8", "v3/index.m3u8", "v1/123.ts", "v1/000000.ts?other"} {
			request("PUT", base+name, "", 404, "")
		}
		request("PUT", base+"v1/000000.ts", "", 502, "")
		return nil
	})
	if !errors.Is(err, putErr) {
		t.Fatalf("lost OSS failure: %v", err)
	}
}

func TestRelayCancellationDrainsUpload(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	started, finished := make(chan struct{}), make(chan struct{})
	clientDone := make(chan struct{})
	put := func(ctx context.Context, _ int, _ string, _ []byte) error {
		close(started)
		<-ctx.Done()
		// Simulate an OSS call releasing its resources after the muxer exits.
		time.Sleep(20 * time.Millisecond)
		close(finished)
		return ctx.Err()
	}
	err := relay(ctx, source{}, put, func(ctx context.Context, base string) error {
		r, err := http.NewRequestWithContext(ctx, "PUT", base+"v0/000000.ts", strings.NewReader("x"))
		if err != nil {
			return err
		}
		go func() {
			defer close(clientDone)
			if res, err := http.DefaultClient.Do(r); err == nil {
				res.Body.Close()
			}
		}()
		select {
		case <-started:
			cancel()
			return nil
		case <-clientDone:
			return errors.New("upload did not start")
		}
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("lost cancellation: %v", err)
	}
	select {
	case <-finished:
	default:
		t.Error("relay returned with an active upload")
	}
	<-clientDone
}

func TestRelayOversizedSegment(t *testing.T) {
	put := func(context.Context, int, string, []byte) error {
		t.Error("uploaded an oversized segment")
		return nil
	}
	err := relay(t.Context(), source{}, put, func(ctx context.Context, base string) error {
		client := http.Client{Transport: &http.Transport{}}
		defer client.CloseIdleConnections()
		// Hide the length so the server must bound the actual bytes read.
		body := io.NopCloser(bytes.NewReader(make([]byte, (16<<20)+1)))
		req, err := http.NewRequestWithContext(t.Context(), "PUT", base+"v0/000000.ts", body)
		if err != nil {
			return err
		}
		res, err := client.Do(req)
		if err == nil {
			res.Body.Close()
		}
		return err
	})
	if err != rejected("output_limit") {
		t.Fatalf("expected a permanent failure, got %v", err)
	}
}
