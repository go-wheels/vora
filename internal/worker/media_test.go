package worker

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image/jpeg"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-wheels/vora/internal/protocol"
)

func memory(data []byte) source {
	return source{int64(len(data)), func(ctx context.Context, start, end int64) (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(data[start:end])), nil
	}}
}

func TestVerification(t *testing.T) {
	data := []byte("#EXTM3U\nhttps://invalid.example/track.ts\n")
	src := memory(data)
	var result protocol.Result
	if err := (handler{}).process(t.Context(), protocol.Task{Kind: "verify"}, src, nil, &result); err != nil {
		t.Fatal(err)
	}
	if result.Kind != protocol.KindFile || result.SHA256 != fmt.Sprintf("%x", sha256.Sum256(data)) || result.Secret == "" || result.Size != src.size {
		t.Fatalf("unexpected attachment %+v", result)
	}
	nonce := bytes.Repeat([]byte{0x12}, 32)
	m := hmac.New(sha256.New, nonce)
	m.Write(data)
	task := protocol.Task{Kind: "prove", Nonce: hex.EncodeToString(nonce), Proof: hex.EncodeToString(m.Sum(nil))}
	if err := (handler{}).process(t.Context(), task, src, nil, &result); err != nil || !result.Valid {
		t.Errorf("proof rejected: %v", err)
	}
	data[0] ^= 1
	if err := (handler{}).process(t.Context(), task, src, nil, &result); err != nil || result.Valid {
		t.Errorf("changed file accepted: %v", err)
	}
}

func fixture(t *testing.T, ctx context.Context, size string, fps int, audio, rotate bool, duration string) source {
	t.Helper()
	run := func(args ...string) {
		t.Helper()
		out, err := exec.CommandContext(ctx, "ffmpeg", append([]string{"-v", "error", "-nostdin"}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %s", err, out)
		}
	}
	path := filepath.Join(t.TempDir(), "input.mp4")
	args := []string{"-f", "lavfi", "-i", fmt.Sprintf("testsrc2=s=%s:r=%d", size, fps)}
	if audio {
		args = append(args, "-f", "lavfi", "-i", "sine=f=440:r=48000", "-c:a", "aac")
	}
	run(append(args, "-t", duration, "-c:v", "libx264", "-preset", "ultrafast", path)...)
	if rotate {
		rotated := filepath.Join(t.TempDir(), "rotated.mp4")
		help, _ := exec.CommandContext(ctx, "ffmpeg", "-hide_banner", "-h", "full").Output()
		if bytes.Contains(help, []byte("-display_rotation")) {
			run("-display_rotation:v:0", "90", "-i", path, "-c", "copy", rotated)
		} else {
			run("-i", path, "-c", "copy", "-metadata:s:v:0", "rotate=90", rotated)
		}
		path = rotated
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return memory(data)
}

func TestFFmpeg(t *testing.T) {
	if testing.Short() {
		t.Skip("external encoder integration")
	}
	for _, tool := range []string{"ffprobe", "ffmpeg"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip(tool + " unavailable")
		}
	}
	t.Run("low frame rate audio stays on segment boundaries", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
		defer cancel()
		src := fixture(t, ctx, "1280x720", 1, true, false, "24")
		task := protocol.Task{Kind: "transcode", MediaKind: protocol.KindVideo, Version: strings.Repeat("a", 32)}
		segments := make(map[string][]byte)
		put := func(_ context.Context, key, _ string, data []byte) error {
			if strings.HasSuffix(key, ".ts") {
				segments[key] = bytes.Clone(data)
			}
			return nil
		}
		if err := (handler{}).process(ctx, task, src, put, &protocol.Result{}); err != nil {
			t.Fatal(err)
		}
		if len(segments) != 8 {
			t.Fatalf("expected four segments in each of two variants, got %d", len(segments))
		}
		// Probe each TS independently. A continuous decode can hide misplaced
		// audio packets that are audible only after a seek or rendition switch.
		starts := make(map[string][2]float64)
		for key, data := range segments {
			cmd := exec.CommandContext(ctx, "ffprobe", "-v", "error", "-f", "mpegts",
				"-show_entries", "stream=codec_type,start_time", "-of", "json", "-i", "pipe:0")
			cmd.Stdin = bytes.NewReader(data)
			out, err := cmd.Output()
			var info struct {
				Streams []struct {
					Kind  string   `json:"codec_type"`
					Start *float64 `json:"start_time,string"`
				}
			}
			if err != nil || json.Unmarshal(out, &info) != nil || len(info.Streams) != 2 {
				t.Fatalf("cannot probe %s: %v", key, err)
			}
			video, audio := info.Streams[0], info.Streams[1]
			if video.Kind != "video" || audio.Kind != "audio" || video.Start == nil || audio.Start == nil {
				t.Fatalf("missing video or audio timestamps in %s", key)
			}
			if skew := math.Abs(*video.Start - *audio.Start); skew > 0.05 {
				t.Errorf("%s: audio and video start %.3fs apart", key, skew)
			}
			name := filepath.Base(key)
			pair := [2]float64{*video.Start, *audio.Start}
			if previous, ok := starts[name]; ok && previous != pair {
				t.Errorf("%s: variant start times differ: %v and %v", name, previous, pair)
			}
			starts[name] = pair
		}
	})
	for _, tc := range []struct {
		seconds int
		format  string
	}{
		{1, "mp4"}, {37, "mp4"}, {1, "mkv"}, {37, "mkv"}, {37, "recording"},
	} {
		seconds := tc.seconds
		t.Run(fmt.Sprintf("7s_video_%ds_audio_%s", seconds, tc.format), func(t *testing.T) {
			ctx, stop := context.WithTimeout(t.Context(), 30*time.Second)
			defer stop()
			path := filepath.Join(t.TempDir(), "mixed."+tc.format)
			args := []string{"-v", "error", "-nostdin",
				"-f", "lavfi", "-i", "testsrc2=s=320x180:r=12:d=7",
				"-f", "lavfi", "-i", fmt.Sprintf("sine=f=440:r=48000:d=%d", seconds),
				"-c:v", "libx264", "-preset", "ultrafast", "-c:a", "aac"}
			if tc.format == "recording" {
				args = append(args, "-f", "matroska", "-live", "1")
			}
			out, err := exec.CommandContext(ctx, "ffmpeg", append(args, path)...).CombinedOutput()
			if err != nil {
				t.Fatalf("mixed fixture: %v %s", err, out)
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			src := memory(data)
			task := protocol.Task{Kind: "transcode", MediaKind: protocol.KindVideo, Version: strings.Repeat("a", 32)}
			h := handler{maxSeconds: 7}
			if seconds > 7 {
				for _, input := range []protocol.Task{{Kind: "verify"}, task} {
					if err := h.process(ctx, input, src, nil, &protocol.Result{}); err != rejected("duration_limit") {
						t.Fatalf("%s accepted oversized soundtrack: %v", input.Kind, err)
					}
				}
				h.maxSeconds = 0
			}
			var metadata protocol.Result
			if err := h.process(ctx, protocol.Task{Kind: "verify"}, src, nil, &metadata); err != nil || metadata.Duration < 6.9 || metadata.Duration > 7.1 {
				t.Fatalf("wrong video duration %f, err %v", metadata.Duration, err)
			}
			var ts bytes.Buffer
			put := func(_ context.Context, key, _ string, b []byte) error {
				if strings.HasSuffix(key, ".ts") {
					ts.Write(b)
				}
				return nil
			}
			if err := h.process(ctx, task, src, put, &protocol.Result{}); err != nil {
				t.Fatal(err)
			}
			// EXTINF follows the video. Count the actual AAC-LC frames in the
			// TS payload to catch both early silence and audio beyond the end.
			cmd := exec.CommandContext(ctx, "ffprobe", "-v", "error", "-select_streams", "a:0",
				"-show_entries", "packet=pts_time", "-of", "json", "-i", "pipe:0")
			cmd.Stdin = &ts
			packets, err := cmd.Output()
			var info struct{ Packets []struct{} }
			if err != nil || json.Unmarshal(packets, &info) != nil {
				t.Fatalf("cannot read audio packets: %v", err)
			}
			if duration := float64(len(info.Packets)*1024) / 48000; duration < 6.9 || duration > 7.1 {
				t.Fatalf("7s video contains %.3fs of audio", duration)
			}
		})
	}
	t.Run("upload error leaves no master", func(t *testing.T) {
		ctx, stop := context.WithTimeout(t.Context(), 30*time.Second)
		defer stop()
		src := fixture(t, ctx, "320x240", 12, false, false, "1")
		fault := errors.New("interrupted upload")
		put := func(ctx context.Context, key, mime string, data []byte) error {
			if strings.HasSuffix(key, ".ts") {
				return fault
			}
			t.Errorf("publishing after failure: %s", key)
			return nil
		}
		err := (handler{}).process(ctx, protocol.Task{Kind: "transcode", MediaKind: protocol.KindVideo, Version: strings.Repeat("a", 32)}, src, put, &protocol.Result{})
		if !errors.Is(err, fault) {
			t.Errorf("unexpected error: %v", err)
		}
	})
	for _, tc := range []struct {
		input, duration, display string
		fps                      int
		audio, rotate            bool
		variants, segments       int
	}{
		{"1280x720", "7.25", "1280x720", 12, true, false, 2, 2},
		{"1920x1080", "1", "1920x1080", 60, false, false, 3, 1},
		{"640x360", "1", "360x640", 12, false, true, 1, 1},
	} {
		t.Run(tc.input, func(t *testing.T) {
			ctx, stop := context.WithTimeout(t.Context(), 90*time.Second)
			defer stop()
			src := fixture(t, ctx, tc.input, tc.fps, tc.audio, tc.rotate, tc.duration)
			var result protocol.Result
			if err := (handler{}).process(ctx, protocol.Task{Kind: "verify"}, src, nil, &result); err != nil {
				t.Fatal(err)
			}
			if result.Kind != protocol.KindVideo || result.Duration <= 0 || fmt.Sprintf("%dx%d", result.Width, result.Height) != tc.display {
				t.Fatalf("incorrect metadata %+v", result)
			}
			if tc.audio && (result.SampleRate != 48000 || result.Channels != 1) || !tc.audio && (result.SampleRate != 0 || result.Channels != 0) {
				t.Fatalf("incorrect audio metadata %+v", result)
			}
			const version = "0123456789abcdef0123456789abcdef"
			const prefix = "vod/" + version + "/"
			files := map[string][]byte{}
			put := func(ctx context.Context, key, mime string, data []byte) error {
				if mime == "" || files[key] != nil {
					return errors.New("invalid or duplicate output")
				}
				files[key] = bytes.Clone(data)
				return nil
			}
			task := protocol.Task{Kind: "transcode", MediaKind: protocol.KindVideo, Version: version}
			result = protocol.Result{}
			if err := (handler{}).process(ctx, task, src, put, &result); err != nil {
				t.Fatalf("encode: %v (%d outputs)", err, len(files))
			}
			if result.Kind != protocol.KindVideo {
				t.Fatalf("transcode kind %q", result.Kind)
			}
			master := string(files[prefix+"master.m3u8"])
			if strings.Count(master, "#EXT-X-STREAM-INF:") != tc.variants || !strings.Contains(master, "RESOLUTION="+tc.display) ||
				strings.Contains(master, "mp4a") != tc.audio || strings.Contains(master, "http:") {
				t.Fatal(master)
			}
			if _, err := jpeg.DecodeConfig(bytes.NewReader(files["cover/"+version+".jpg"])); err != nil {
				t.Fatal(err)
			}
			var total int64
			for _, data := range files {
				total += int64(len(data))
			}
			if total == 0 || total != result.OutputBytes {
				t.Fatalf("byte accounting got %d, want %d", result.OutputBytes, total)
			}
			for i := 0; i < tc.variants; i++ {
				dir := fmt.Sprintf("%sv%d/", prefix, i)
				playlist := string(files[dir+"index.m3u8"])
				if strings.Count(playlist, "#EXTINF:") != tc.segments || (tc.segments > 1 && !strings.Contains(playlist, "#EXTINF:6.000000")) {
					t.Fatal(playlist)
				}
				for j := 0; j < tc.segments; j++ {
					name := fmt.Sprintf("%06d.ts", j)
					cmd := exec.CommandContext(ctx, "ffprobe", "-v", "error", "-show_entries", "stream=codec_name,r_frame_rate", "-of", "csv=p=0", "-i", "pipe:0")
					cmd.Stdin = bytes.NewReader(files[dir+name])
					data, err := cmd.CombinedOutput()
					video := fmt.Sprintf("h264,%d/1", min(tc.fps, 30))
					if err != nil || !bytes.Contains(data, []byte(video)) || bytes.Contains(data, []byte("aac")) != tc.audio {
						t.Fatalf("%s%s: %s %v", dir, name, data, err)
					}
				}
			}
		})
	}
}
