package worker

import (
	"bytes"
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-wheels/vora/internal/protocol"
)

// Uploads are synchronous. The caller may reuse data once put returns.
type upload func(ctx context.Context, key, mime string, data []byte) error
type receiveFile func(ctx context.Context, variant int, file string, data []byte) error

var singleRange = regexp.MustCompile(`^bytes=([0-9]+)-([0-9]*)$`)

func (s source) serve(w http.ResponseWriter, r *http.Request, fail context.CancelCauseFunc) {
	start, end := int64(0), s.size
	status := http.StatusOK
	if h := r.Header.Get("Range"); h != "" {
		m := singleRange.FindStringSubmatch(h)
		if m != nil {
			start, _ = strconv.ParseInt(m[1], 10, 64)
			if m[2] != "" {
				last, _ := strconv.ParseInt(m[2], 10, 64)
				end = min(last, s.size-1) + 1
			}
		}
		if m == nil || start >= end {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", s.size))
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		status = http.StatusPartialContent
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end-1, s.size))
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Accept-Ranges", "bytes")
	w.Header().Set("Content-Length", strconv.FormatInt(end-start, 10))
	if r.Method == http.MethodHead {
		w.WriteHeader(status)
		return
	}
	body, err := s.stream(r.Context(), start, end)
	if err != nil {
		if r.Context().Err() == nil {
			fail(err)
		}
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	defer body.Close()
	w.WriteHeader(status)
	// Seeking frequently cancels an earlier request. Only a failed upstream
	// read should fail the job, never a write to a player that already left.
	buf := make([]byte, 64<<10)
	for left := end - start; left > 0; {
		n, err := body.Read(buf[:min(int64(len(buf)), left)])
		left -= int64(n)
		if _, writeErr := w.Write(buf[:n]); writeErr != nil {
			return
		}
		if err != nil {
			if err != io.EOF && r.Context().Err() == nil {
				fail(err)
			}
			return
		}
	}
}

// Serialize HLS muxer PUTs so one buffer serves all segments for this job.
// Wait for the handlers even if the muxer exits first.
func relay(ctx context.Context, src source, receive receiveFile, run func(context.Context, string) error) error {
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancelCause(ctx)
	prefix := "/" + rand.Text() + "/"
	var write sync.Mutex
	var segment bytes.Buffer
	handler := func(w http.ResponseWriter, r *http.Request) {
		name, ok := strings.CutPrefix(r.URL.Path, prefix)
		if !ok || r.URL.RawQuery != "" || r.URL.RawPath != "" {
			http.NotFound(w, r)
			return
		}
		switch {
		case (r.Method == "GET" || r.Method == "HEAD") && name == "source":
			src.serve(w, r, cancel)
		case r.Method == "PUT" && receive != nil:
			variant, file, ok := protocol.ParseVariantFile(name)
			if !ok {
				http.NotFound(w, r)
				return
			}
			// Apply backpressure before allocating a segment if OSS is slow.
			write.Lock()
			defer write.Unlock()
			if ctx.Err() != nil {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			segment.Reset()
			_, e := segment.ReadFrom(http.MaxBytesReader(w, r.Body, 16<<20))
			if _, oversized := e.(*http.MaxBytesError); oversized {
				e = rejected("output_limit")
			}
			if e == nil {
				e = receive(ctx, variant, file, segment.Bytes())
			}
			if e != nil {
				cancel(e)
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}
	// Shutdown can return as soon as the job is canceled. Close interrupts
	// network I/O but does not wait for handlers releasing OSS resources.
	var connections sync.WaitGroup
	server := http.Server{
		Handler: http.HandlerFunc(handler), ReadHeaderTimeout: 5 * time.Second,
		BaseContext: func(net.Listener) context.Context { return ctx },
		ConnState: func(_ net.Conn, state http.ConnState) {
			switch state {
			case http.StateNew:
				connections.Add(1)
			case http.StateClosed:
				connections.Done()
			}
		},
	}
	defer func() {
		cancel(nil)
		server.Close()
		connections.Wait()
	}()
	go func() {
		if err := server.Serve(l); err != http.ErrServerClosed {
			cancel(err)
		}
	}()
	err = run(ctx, "http://"+l.Addr().String()+prefix)
	drain, stop := context.WithTimeout(ctx, 90*time.Second)
	defer stop()
	if e := server.Shutdown(drain); e != nil {
		cancel(e)
	}
	if cause := context.Cause(ctx); cause != nil {
		return cause
	}
	return err
}
