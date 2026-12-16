package worker

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/go-wheels/vora/internal/protocol"
)

// Exercise a chunked PUT as emitted by the HLS muxer. Exclude OSS and the
// encoder to isolate loopback allocations and throughput per segment.
func BenchmarkSegmentRelay(b *testing.B) {
	data := bytes.Repeat([]byte{0x47}, 3<<20)
	b.SetBytes(int64(len(data)))
	b.ReportAllocs()
	put := func(_ context.Context, _ int, _ string, got []byte) error {
		if !bytes.Equal(got, data) {
			b.Error("segment changed")
		}
		return nil
	}
	err := relay(b.Context(), source{}, put, func(ctx context.Context, base string) error {
		client := http.Client{Transport: &http.Transport{}}
		defer client.CloseIdleConnections()
		for b.Loop() {
			req, err := http.NewRequestWithContext(ctx, "PUT", base+"v0/000000.ts", io.NopCloser(bytes.NewReader(data)))
			if err != nil {
				return err
			}
			res, err := client.Do(req)
			if err != nil {
				return err
			}
			res.Body.Close()
			if res.StatusCode != http.StatusOK {
				b.Fatalf("unexpected response: %s", res.Status)
			}
		}
		return nil
	})
	if err != nil {
		b.Fatal(err)
	}
}

// Local wall time includes probing and, for video, JPEG extraction. This is a CPU
// reference measurement, not an estimate of billed FC or CDN charges.
func TestMinute(t *testing.T) {
	if os.Getenv("VORA_TEST_MINUTE") != "1" {
		t.Skip("set VORA_TEST_MINUTE=1 for one minute each of audio and 1080p video")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	t.Run("audio", func(t *testing.T) {
		measureMinute(t, ctx, toneWAV(t, ctx, "60"), protocol.KindAudio)
	})
	t.Run("video", func(t *testing.T) {
		measureMinute(t, ctx, fixture(t, ctx, "1920x1080", 12, true, false, "60"), protocol.KindVideo)
	})
}

func measureMinute(t *testing.T, ctx context.Context, src source, kind protocol.MediaKind) {
	t.Helper()
	var r protocol.Result
	var n, segments int
	put := func(_ context.Context, key, mime string, data []byte) error {
		n += len(data)
		if strings.HasSuffix(key, ".ts") {
			segments++
		}
		return nil
	}
	start := time.Now()
	if err := (handler{}).process(ctx, protocol.Task{Kind: "transcode", MediaKind: kind, Version: strings.Repeat("b", 32)}, src, put, &r); err != nil {
		t.Fatal(err)
	}
	// AAC encoder delay can add a short final segment at the minute boundary.
	if r.Kind != kind || int64(n) != r.OutputBytes || (kind == protocol.KindVideo && segments != 30) ||
		(kind == protocol.KindAudio && segments != 10 && segments != 11) {
		t.Fatalf("segments=%d size=%d result=%d", segments, n, r.OutputBytes)
	}
	t.Logf("%s / 60 seconds: wall=%s input=%d bytes output=%d bytes segments=%d", kind, time.Since(start), src.size, n, segments)
}
