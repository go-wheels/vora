package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-wheels/vora/internal/protocol"
)

func toneWAV(t *testing.T, ctx context.Context, duration string) source {
	t.Helper()
	path := filepath.Join(t.TempDir(), "tone.wav")
	if out, err := exec.CommandContext(ctx, "ffmpeg", "-v", "error", "-nostdin", "-f", "lavfi",
		"-i", "sine=f=440:r=44100:d="+duration, "-c:a", "pcm_s16le", path).CombinedOutput(); err != nil {
		t.Fatalf("WAV fixture: %v %s", err, out)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return memory(data)
}

func TestAudioFFmpeg(t *testing.T) {
	if testing.Short() {
		t.Skip("external audio integration")
	}
	for _, tool := range []string{"ffprobe", "ffmpeg"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip(tool + " unavailable")
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	t.Run("reject_long_audio_before_output", func(t *testing.T) {
		src := toneWAV(t, ctx, "7")
		h := handler{maxSeconds: 6}
		put := func(context.Context, string, string, []byte) error {
			t.Error("published part of an over-budget recording")
			return nil
		}
		for _, task := range []protocol.Task{
			{Kind: "verify"},
			{Kind: "transcode", MediaKind: protocol.KindAudio, Version: strings.Repeat("c", 32)},
		} {
			if err := h.process(ctx, task, src, put, &protocol.Result{}); err != rejected("duration_limit") {
				t.Fatalf("%s: %v", task.Kind, err)
			}
		}
	})
	t.Run("variable_bitrate_adts", func(t *testing.T) {
		// The initial silent frames use far fewer bytes than the rest.
		path := filepath.Join(t.TempDir(), "recording.aac")
		out, err := exec.CommandContext(ctx, "ffmpeg", "-v", "error", "-nostdin",
			"-f", "lavfi", "-i", "anullsrc=r=48000:cl=mono:d=10",
			"-f", "lavfi", "-i", "sine=f=430:r=48000:d=30",
			"-filter_complex", "[0:a][1:a]concat=n=2:v=0:a=1[out]", "-map", "[out]",
			"-c:a", "aac", "-b:a", "128k", path).CombinedOutput()
		if err != nil {
			t.Fatalf("ADTS fixture: %v %s", err, out)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var r protocol.Result
		h := handler{maxSeconds: 41}
		// Probing ADTS and measuring its duration both need the original.
		// Each invocation must fetch this small object from OSS only once.
		src := memory(data)
		var reads atomic.Int32
		open := src.open
		src.open = func(ctx context.Context, start, end int64) (io.ReadCloser, error) {
			reads.Add(1)
			return open(ctx, start, end)
		}
		if err = h.process(ctx, protocol.Task{Kind: "verify"}, src, nil, &r); err != nil {
			t.Fatal(err)
		}
		if n := reads.Swap(0); n != 1 {
			t.Fatalf("verification opened the original %d times", n)
		}
		if r.Kind != protocol.KindAudio || r.Duration < 39.9 || r.Duration > 40.1 {
			t.Fatalf("incorrect ADTS duration %f", r.Duration)
		}
		task := protocol.Task{Kind: "transcode", MediaKind: r.Kind, Version: strings.Repeat("a", 32)}
		put := func(context.Context, string, string, []byte) error { return nil }
		if err := h.process(ctx, task, src, put, &protocol.Result{}); err != nil {
			t.Fatalf("the ADTS bitrate estimate blocked valid audio: %v", err)
		}
		if n := reads.Load(); n != 1 {
			t.Fatalf("transcode opened the original %d times", n)
		}
	})
	t.Run("short_clip", func(t *testing.T) {
		src := toneWAV(t, ctx, "0.1")
		var playlist string
		put := func(_ context.Context, key, mime string, data []byte) error {
			if strings.HasSuffix(key, "/v0/index.m3u8") {
				playlist = string(data)
			}
			return nil
		}
		task := protocol.Task{Kind: "transcode", MediaKind: protocol.KindAudio, Version: strings.Repeat("b", 32)}
		if err := (handler{}).process(ctx, task, src, put, &protocol.Result{}); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(playlist, "#EXT-X-TARGETDURATION:1") || !strings.Contains(playlist, "#EXTINF:0.") {
			t.Fatal("invalid short clip playlist", playlist)
		}
	})
	out, err := exec.CommandContext(ctx, "ffmpeg", "-v", "error", "-encoders").Output()
	if err != nil {
		t.Fatal(err)
	}
	encoders := strings.Fields(string(out))
	t.Run("mp3_duration", func(t *testing.T) {
		if !slices.Contains(encoders, "libmp3lame") {
			t.Skip("fixture encoder unavailable: libmp3lame")
		}
		for _, tc := range []struct {
			name string
			args []string
			want float64
		}{
			{"unindexed", []string{
				"-f", "lavfi", "-i", "anullsrc=r=48000:cl=mono:d=10",
				"-f", "lavfi", "-i", "anoisesrc=r=48000:d=30:seed=1",
				"-filter_complex", "[0:a][1:a]concat=n=2:v=0:a=1[out]", "-map", "[out]",
				"-q:a", "0", "-write_xing", "0",
			}, 40},
			{"indexed_short", []string{"-f", "lavfi", "-i", "sine=r=8000:d=0.1", "-b:a", "16k"}, 0.1},
		} {
			t.Run(tc.name, func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "recording.mp3")
				args := append([]string{"-v", "error", "-nostdin"}, tc.args...)
				args = append(args, "-c:a", "libmp3lame", path)
				if out, err := exec.CommandContext(ctx, "ffmpeg", args...).CombinedOutput(); err != nil {
					t.Fatalf("MP3 fixture: %v %s", err, out)
				}
				data, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				h := handler{maxSeconds: 40}
				var r protocol.Result
				if err = h.process(ctx, protocol.Task{Kind: "verify"}, memory(data), nil, &r); err != nil {
					t.Fatal(err)
				}
				if r.Kind != protocol.KindAudio || r.Duration < tc.want-0.04 || r.Duration > tc.want+0.04 {
					t.Fatalf("incorrect MP3 duration %f", r.Duration)
				}
				task := protocol.Task{Kind: "transcode", MediaKind: r.Kind, Version: strings.Repeat("a", 32)}
				put := func(context.Context, string, string, []byte) error { return nil }
				if err := h.process(ctx, task, memory(data), put, &protocol.Result{}); err != nil {
					t.Fatalf("MP3 transcode rejected: %v", err)
				}
			})
		}
	})
	for _, tc := range []struct {
		file, encoder, mime string
		rate, channels      int
	}{
		{"tone.wav", "pcm_s16le", "audio/wav", 44100, 1},
		{"stereo.wav", "pcm_s16le", "audio/wav", 44100, 2},
		{"surround.wav", "pcm_s16le", "audio/wav", 44100, 6},
		{"tone.flac", "flac", "audio/flac", 44100, 1},
		{"tone.m4a", "aac", "audio/mp4", 44100, 1},
		{"cover.m4a", "aac", "audio/mp4", 44100, 1},
		{"tone.aac", "aac", "audio/aac", 44100, 1},
		{"bare.mp3", "libmp3lame", "audio/mpeg", 44100, 1},
		{"cover.mp3", "libmp3lame", "audio/mpeg", 44100, 1},
		{"tone.ogg", "libopus", "audio/ogg", 48000, 1},
		{"tone.webm", "libopus", "audio/webm", 48000, 1},
		{"recording.webm", "libopus", "audio/webm", 48000, 1},
	} {
		t.Run(tc.file, func(t *testing.T) {
			// The FC image decodes MP3 and Opus without their external encoders.
			if !slices.Contains(encoders, tc.encoder) {
				t.Skip("fixture encoder unavailable: " + tc.encoder)
			}
			path := filepath.Join(t.TempDir(), tc.file)
			args := []string{"-v", "error", "-nostdin", "-f", "lavfi", "-i", "sine=f=440:r=44100:d=7"}
			switch tc.file {
			case "recording.webm":
				// Like a browser recording, this object has no duration in its header.
				args = append(args, "-live", "1")
			case "bare.mp3":
				args = append(args, "-id3v2_version", "0", "-write_id3v1", "0")
			case "cover.mp3", "cover.m4a":
				args = append(args, "-f", "lavfi", "-i", "testsrc2=s=32x32:r=1:d=1",
					"-map", "0:a", "-map", "1:v", "-c:v", "mjpeg", "-disposition:v", "attached_pic")
			}
			args = append(args, "-c:a", tc.encoder, "-ar", fmt.Sprint(tc.rate), "-ac", fmt.Sprint(tc.channels), path)
			if out, err := exec.CommandContext(ctx, "ffmpeg", args...).CombinedOutput(); err != nil {
				t.Fatalf("fixture: %v %s", err, out)
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if tc.file == "bare.mp3" && bytes.HasPrefix(data, []byte("ID3")) ||
				tc.file == "cover.mp3" && !bytes.Contains(data, []byte("APIC")) ||
				tc.file == "cover.m4a" && !bytes.Contains(data, []byte("covr")) {
				t.Fatal("unexpected fixture tags")
			}
			src := memory(data)
			var r protocol.Result
			if err := (handler{}).process(ctx, protocol.Task{Kind: "verify"}, src, nil, &r); err != nil {
				t.Fatal(err)
			}
			if r.Kind != protocol.KindAudio || r.Width != 0 || r.Height != 0 || r.MIME != tc.mime ||
				r.Channels != tc.channels || r.SampleRate != tc.rate || r.Duration < 6 || r.Duration > 8 || r.Size != src.size {
				t.Fatalf("unexpected audio metadata %+v", r)
			}
			task := protocol.Task{Kind: "transcode", MediaKind: r.Kind, Version: strings.Repeat("a", 32)}
			if tc.file == "cover.m4a" {
				wrong := task
				wrong.MediaKind = protocol.KindVideo
				put := func(context.Context, string, string, []byte) error {
					return errors.New("cover accepted as video")
				}
				if err := (handler{}).process(ctx, wrong, src, put, &protocol.Result{}); err != rejected("media_kind_mismatch") {
					t.Fatalf("unexpected cover result: %v", err)
				}
			}
			if tc.file == "tone.wav" {
				t.Run("failed_publish", func(t *testing.T) {
					fault := errors.New("child playlist failed")
					put := func(_ context.Context, key, _ string, _ []byte) error {
						if strings.HasSuffix(key, "/v0/index.m3u8") {
							return fault
						}
						if !strings.HasSuffix(key, ".ts") {
							t.Errorf("unexpected publication: %s", key)
						}
						return nil
					}
					if err := (handler{}).process(ctx, task, src, put, &protocol.Result{}); !errors.Is(err, fault) {
						t.Fatalf("unexpected error: %v", err)
					}
				})
			}
			checkAudioHLS(t, ctx, src, task, min(tc.channels, 2))
		})
	}
}

func checkAudioHLS(t *testing.T, ctx context.Context, src source, task protocol.Task, wantChannels int) {
	t.Helper()
	prefix := "vod/" + task.Version + "/"
	files := map[string][]byte{}
	var total int64
	put := func(_ context.Context, key, mime string, data []byte) error {
		name, ok := strings.CutPrefix(key, prefix)
		if !ok || len(data) == 0 || files[name] != nil || files["master.m3u8"] != nil {
			return fmt.Errorf("unexpected audio output %q", key)
		}
		if strings.HasSuffix(name, ".ts") && mime != "video/mp2t" ||
			strings.HasSuffix(name, ".m3u8") && mime != playlistMIME {
			return fmt.Errorf("invalid MIME %s for %q", mime, key)
		}
		files[name] = bytes.Clone(data)
		total += int64(len(data))
		return nil
	}
	var result protocol.Result
	if err := (handler{}).process(ctx, task, src, put, &result); err != nil {
		t.Fatal(err)
	}
	if result.Kind != protocol.KindAudio || result.OutputBytes != total || len(files) != 4 {
		t.Fatalf("got %d files, %d bytes, result %+v", len(files), total, result)
	}
	master := string(files["master.m3u8"])
	if strings.Count(master, "#EXT-X-STREAM-INF:BANDWIDTH=") != 1 || strings.Contains(master, "RESOLUTION") ||
		!strings.HasSuffix(master, "CODECS=\"mp4a.40.2\"\nv0/index.m3u8\n") {
		t.Fatalf("unexpected master %q", master)
	}
	child := strings.ReplaceAll(string(files["v0/index.m3u8"]), "\r\n", "\n")
	if strings.Count(child, "#EXTINF:") != 2 || !strings.Contains(child, "#EXT-X-PLAYLIST-TYPE:VOD") ||
		!strings.HasSuffix(strings.TrimSpace(child), "#EXT-X-ENDLIST") {
		t.Fatalf("unexpected playlist %q", child)
	}
	for _, name := range []string{"000000.ts", "000001.ts"} {
		if !strings.Contains(child, "\n"+name+"\n") {
			t.Fatalf("missing %s in %q", name, child)
		}
		cmd := exec.CommandContext(ctx, "ffprobe", "-v", "error", "-show_entries", "stream=codec_name,profile,sample_rate,channels", "-of", "json", "-i", "pipe:0")
		cmd.Stdin = bytes.NewReader(files["v0/"+name])
		out, err := cmd.CombinedOutput()
		var probe struct {
			Streams []struct {
				Codec      string `json:"codec_name"`
				Profile    string
				SampleRate string `json:"sample_rate"`
				Channels   int
			}
		}
		if err != nil || json.Unmarshal(out, &probe) != nil || len(probe.Streams) != 1 {
			t.Fatalf("%s: %v %s", name, err, out)
		}
		s := probe.Streams[0]
		if s.Codec != "aac" || s.Profile != "LC" || s.SampleRate != "48000" || s.Channels != wantChannels {
			t.Fatalf("%s: got %+v, want AAC-LC at 48 kHz with %d channel(s)", name, s, wantChannels)
		}
	}
}
