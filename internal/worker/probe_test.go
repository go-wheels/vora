package worker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-wheels/vora/internal/protocol"
)

func TestRawAudioHints(t *testing.T) {
	if testing.Short() {
		t.Skip("external media probe")
	}
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe unavailable")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	task := protocol.Task{Kind: "verify"}
	for _, header := range []string{"\xff\xfb\x90\x00", "\xff\xf1\x00\x00\x00\x00\x00"} {
		content := append([]byte(header), bytes.Repeat([]byte{13, 70, 0, 1}, 512)...)
		src := memory(content)
		var r protocol.Result
		if err := (handler{}).process(ctx, task, src, nil, &r); err != nil {
			t.Fatal(err)
		}
		hash, secret, _ := protocol.Fingerprint(bytes.NewReader(content), src.size)
		if r.Kind != protocol.KindFile || r.MIME != "application/octet-stream" || r.SHA256 != hash || r.Secret != secret {
			t.Fatal("frame-like prefix changed attachment identity")
		}
		// Outside the invocation cache, a probe still needs its own OSS
		// request. A raw frame hint must not hide storage errors there.
		src = memory(append([]byte(header), make([]byte, maxCachedSource)...))
		open := src.open
		var read atomic.Bool
		src.open = func(ctx context.Context, start, end int64) (io.ReadCloser, error) {
			if read.Swap(true) {
				return nil, io.ErrUnexpectedEOF
			}
			return open(ctx, start, end)
		}
		if err := (handler{}).process(ctx, task, src, nil, &protocol.Result{}); !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("lost probe read failure: %v", err)
		}
	}
	if err := (handler{}).process(ctx, task, memory([]byte("0000ftypM4A ")), nil, &protocol.Result{}); err == nil {
		t.Fatal("broken container accepted as a generic attachment")
	}
}

func TestAudioSniff(t *testing.T) {
	for _, header := range []string{
		"ID3\x04\x00\x00\x00\x00\x00\x00",
		"\xff\xfb\x90\x00", "\xff\xf2\x60\x00", "\xff\xe3\x08\x00", // Layer III, MPEG-1/2/2.5
		"\xff\xf1\x50\x80\x00\xe0\xfc", // ADTS
		"RIFF\x00\x00\x00\x00WAVE", "fLaC", "OggS\x00", "0000ftypM4A ",
		"\x1a\x45\xdf\xa3webm",
	} {
		if _, hint := sniff([]byte(header)); hint == skipProbe {
			t.Errorf("unrecognized audio candidate %x", header)
		}
	}
	for _, header := range []string{
		"", "\xff", "\xff\xf1", "\xff\xfb\xfc\x00", "\xff\xd8\xff",
		"RIFF\x00\x00\x00\x00WEBPVP8 ", "0000ftypavif", "0000ftypheic",
		"%PDF-1.7", "audio/mpeg", "#EXTM3U\nhttps://invalid.example/1.mp3",
	} {
		if _, hint := sniff([]byte(header)); hint != skipProbe {
			t.Errorf("unexpected media candidate %x", header)
		}
	}
}

func TestMediaMIME(t *testing.T) {
	const mov = "mov,mp4,m4a,3gp,3g2,mj2"
	const mkv = "matroska,webm"
	for _, tc := range []struct{ format, hint, video, audio string }{
		{mov, "video/mp4", "video/mp4", "audio/mp4"},
		{mov, "video/quicktime", "video/quicktime", "audio/quicktime"},
		{mkv, "video/webm", "video/webm", "audio/webm"},
		{mkv, "video/x-matroska", "video/x-matroska", "audio/x-matroska"},
		{mkv, "video/quicktime", "video/x-matroska", "audio/x-matroska"},
		{"asf", "video/x-ms-asf", "video/x-ms-asf", "audio/x-ms-wma"},
		{"ogg", "application/ogg", "video/ogg", "audio/ogg"},
	} {
		m := mediaInfo{format: tc.format, width: 320, channels: 2}
		if got := m.mediaMIME(tc.hint); got != tc.video {
			t.Errorf("%s with %s: got %s, want %s", tc.format, tc.hint, got, tc.video)
		}
		m.width = 0
		if got := m.mediaMIME(tc.hint); got != tc.audio {
			t.Errorf("%s with %s: got %s, want %s", tc.format, tc.hint, got, tc.audio)
		}
	}
}

func TestID3PrefixedMPEGTS(t *testing.T) {
	if testing.Short() {
		t.Skip("external media probe")
	}
	for _, tool := range []string{"ffprobe", "ffmpeg"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip(tool + " unavailable")
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	for _, tc := range []struct {
		input, codec string
		kind         protocol.MediaKind
		mime         string
	}{
		{"testsrc2=s=320x240:r=25:d=2", "libx264", protocol.KindVideo, "video/mp2t"},
		{"sine=f=440:r=48000:d=2", "aac", protocol.KindAudio, "audio/mp2t"},
	} {
		data, err := exec.CommandContext(ctx, "ffmpeg", "-v", "error", "-nostdin", "-f", "lavfi",
			"-i", tc.input, "-c", tc.codec, "-f", "mpegts", "pipe:1").Output()
		if err != nil {
			t.Fatal(err)
		}
		src := memory(append([]byte("ID3\x04\x00\x00\x00\x00\x00\x00"), data...))
		var r protocol.Result
		if err := (handler{}).process(ctx, protocol.Task{Kind: "verify"}, src, nil, &r); err != nil {
			t.Fatal(err)
		}
		if r.Kind != tc.kind || r.MIME != tc.mime {
			t.Errorf("ID3-prefixed %s TS: got %s %s, want %s %s", tc.codec, r.Kind, r.MIME, tc.kind, tc.mime)
		}
	}
}

func TestProbeStreamSelection(t *testing.T) {
	const cover = `{"codec_type":"video","width":512,"height":512,"disposition":{"attached_pic":1}}`
	const audio = `{"codec_type":"audio","sample_rate":"44100","channels":2,"duration":"3.25"}`
	const other = `{"codec_type":"audio","sample_rate":"48000","channels":1}`
	const video = `{"codec_type":"video","width":320,"height":180,"duration":"2.5"}`
	for _, tc := range []struct {
		streams        string
		kind           protocol.MediaKind
		duration       float64
		rate, channels int
	}{
		{cover, protocol.KindFile, 0, 0, 0},
		{cover + "," + audio, protocol.KindAudio, 3.25, 44100, 2},
		{other + "," + audio, protocol.KindAudio, 6, 48000, 1},
		{audio + "," + video, protocol.KindVideo, 2.5, 44100, 2},
		{video + "," + audio, protocol.KindVideo, 2.5, 44100, 2},
	} {
		input := fmt.Sprintf(`{"format":{"duration":"6"},"streams":[%s]}`, tc.streams)
		got, err := parseProbe([]byte(input))
		if err != nil || got.kind() != tc.kind || got.duration != tc.duration || got.sampleRate != tc.rate || got.channels != tc.channels {
			t.Errorf("stream selection %s: %+v, %v", input, got, err)
		}
		if tc.kind != protocol.KindVideo && (got.width != 0 || got.height != 0) {
			t.Error("cover treated as motion video")
		}
	}
}

func TestProbeAudioBounds(t *testing.T) {
	for _, fields := range []string{
		`"sample_rate":"-1","channels":1,"duration":"1"`,
		`"sample_rate":"384001","channels":1,"duration":"1"`,
		`"sample_rate":"48000","channels":0,"duration":"1"`,
		`"sample_rate":"48000","channels":33,"duration":"1"`,
		`"sample_rate":"44100","channels":1,"duration":"0"`,
		`"sample_rate":"44100","channels":1,"duration":"NaN"`,
		`"sample_rate":"44100","channels":1,"duration":"Inf"`,
		`"sample_rate":"44100","channels":1,"duration":"invalid"`,
	} {
		input := `{"streams":[{"codec_type":"audio",` + fields + `}]}`
		if _, err := parseProbe([]byte(input)); err == nil {
			t.Errorf("invalid audio accepted: %s", input)
		}
	}
}

func TestPacketTimeline(t *testing.T) {
	// One attached picture, one selected audio stream and out-of-order video PTS.
	m := mediaInfo{videoIndex: 2, audioIndex: 1, fps: 4, channels: 1}
	input := "0,0,300\n1,-0.5,1\n2,0.25,N/A\n2,0,0.25\n1,0.5,1,\n"
	if err := m.readTimeline(strings.NewReader(input)); err != nil || m.duration != 0.5 || m.audioDuration != 2 {
		t.Fatalf("unexpected track lengths: %+v, %v", m, err)
	}
	for _, bad := range []string{"", "2,0,1\n", "1,0,2\n", "1,0,2\n2,NaN,1", "1,0,2\n2,0,Inf", "1,0,2\n2,0,-1"} {
		if err := m.readTimeline(strings.NewReader(bad)); err != rejected("invalid_duration") {
			t.Errorf("accepted %q: %v", bad, err)
		}
	}
}

func TestWebMVideoRecording(t *testing.T) {
	if testing.Short() {
		t.Skip("external encoder integration")
	}
	for _, tool := range []string{"ffprobe", "ffmpeg"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip(tool + " unavailable")
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	encoders, err := exec.CommandContext(ctx, "ffmpeg", "-v", "error", "-encoders").Output()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(encoders, []byte("libvpx-vp9")) {
		t.Skip("fixture encoder unavailable: libvpx-vp9")
	}
	for _, withAudio := range []bool{false, true} {
		args := []string{"-v", "error", "-nostdin", "-f", "lavfi", "-i", "testsrc2=s=320x180:r=15:d=2"}
		if withAudio {
			if !bytes.Contains(encoders, []byte("libopus")) {
				continue
			}
			args = append(args, "-f", "lavfi", "-i", "sine=f=440:r=48000:d=2", "-c:a", "libopus")
		}
		args = append(args, "-c:v", "libvpx-vp9", "-deadline", "realtime", "-speed", "8", "-live", "1", "-f", "webm", "pipe:1")
		data, err := exec.CommandContext(ctx, "ffmpeg", args...).Output()
		if err != nil {
			t.Fatal(err)
		}
		h := handler{maxSeconds: 2}
		src := memory(data)
		var result protocol.Result
		if err := h.process(ctx, protocol.Task{Kind: "verify"}, src, nil, &result); err != nil {
			t.Fatal(err)
		}
		if result.Kind != protocol.KindVideo || result.MIME != "video/webm" || result.Duration < 1.9 || result.Duration > 2.1 || (result.Channels > 0) != withAudio {
			t.Fatalf("unexpected recording: kind %s, MIME %s, duration %.3f, channels %d", result.Kind, result.MIME, result.Duration, result.Channels)
		}
		task := protocol.Task{Kind: "transcode", MediaKind: result.Kind, Version: strings.Repeat("a", 32)}
		put := func(context.Context, string, string, []byte) error { return nil }
		if err := h.process(ctx, task, src, put, &protocol.Result{}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestTranscodeRejectsKindMismatch(t *testing.T) {
	if testing.Short() {
		t.Skip("external media probe")
	}
	for _, tool := range []string{"ffprobe", "ffmpeg"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip(tool + " unavailable")
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	src := fixture(t, ctx, "320x180", 12, true, false, "1")
	task := protocol.Task{Kind: "transcode", MediaKind: protocol.KindAudio, Version: strings.Repeat("a", 32)}
	put := func(context.Context, string, string, []byte) error {
		t.Error("uploaded before verifying the media type")
		return nil
	}
	if err := (handler{}).process(ctx, task, src, put, &protocol.Result{}); err != rejected("media_kind_mismatch") {
		t.Fatalf("type mismatch: %v", err)
	}
}
