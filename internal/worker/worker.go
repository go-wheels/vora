// Package worker implements the private InvokeFunction endpoint for the
// verification and transcoding functions. It never connects to the host's DB.
package worker

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"time"
	"unicode/utf8"

	"github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss"
	"github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss/credentials"
	"github.com/go-wheels/vora/internal/protocol"
)

var region = regexp.MustCompile(`^[a-z0-9-]+$`)

type handler struct {
	region, bucket, prefix, mode, profile string
	maxSeconds                            durationLimit
}

type durationLimit int

func (limit durationLimit) exceeded(seconds float64) bool {
	// Allow AAC encoder delay and frame rounding at an exact boundary.
	return limit > 0 && seconds > float64(limit)+0.1
}

func New() (http.Handler, error) {
	prefix, err := protocol.NormalizePrefix(os.Getenv("VORA_PREFIX"))
	if err != nil {
		return nil, err
	}
	h := handler{
		region: os.Getenv("VORA_REGION"), bucket: os.Getenv("VORA_BUCKET"),
		prefix: prefix, mode: os.Getenv("VORA_MODE"), maxSeconds: 7200,
	}
	if h.mode == "transcode" {
		h.profile = os.Getenv("VORA_PROFILE")
		if h.profile == "" {
			h.profile = protocol.DefaultProfile
		}
		if !protocol.ValidProfile(h.profile) {
			return nil, errors.New("invalid VORA_PROFILE")
		}
	}
	if value := os.Getenv("VORA_MAX_MEDIA_SECONDS"); value != "" {
		seconds, err := strconv.ParseUint(value, 10, 31)
		if err != nil {
			return nil, errors.New("invalid VORA_MAX_MEDIA_SECONDS")
		}
		h.maxSeconds = durationLimit(seconds)
	}
	if !region.MatchString(h.region) || !oss.IsValidBucketName(&h.bucket) || (h.mode != "verify" && h.mode != "transcode") {
		return nil, errors.New("invalid region, bucket or mode")
	}
	return h, nil
}

func (h handler) accepts(t protocol.Task) bool {
	// The event can confirm the configured prefix, never choose a storage path.
	if t.Prefix != h.prefix || !t.ValidInput() {
		return false
	}
	return h.mode == "verify" && (t.Kind == "verify" || t.Kind == "prove") ||
		h.mode == "transcode" && t.Kind == "transcode"
}

func (h handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" || r.URL.RequestURI() != "/invoke" || r.Header.Get("X-Fc-Control-Path") != "/invoke" {
		http.NotFound(w, r)
		return
	}
	var task protocol.Task
	payload, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 8<<10))
	if err != nil || !utf8.Valid(payload) || json.Unmarshal(payload, &task) != nil || !h.accepts(task) {
		http.Error(w, "invalid task", http.StatusBadRequest)
		return
	}
	ak, sk, token := r.Header.Get("X-Fc-Access-Key-Id"), r.Header.Get("X-Fc-Access-Key-Secret"), r.Header.Get("X-Fc-Security-Token")
	// FC injects the temporary role in the event headers. Never use ambient
	// process credentials to service a request that did not receive a role.
	if ak == "" || sk == "" || token == "" {
		http.Error(w, "missing FC role", http.StatusInternalServerError)
		return
	}
	client := oss.NewClient(oss.LoadDefaultConfig().WithRegion(h.region).WithUseInternalEndpoint(true).
		WithEnabledRedirect(false).WithProxyFromEnvironment(false).
		WithConnectTimeout(5 * time.Second).WithReadWriteTimeout(60 * time.Second).
		WithCredentialsProvider(credentials.NewStaticCredentialsProvider(ak, sk, token)))
	if err := h.execute(r.Context(), client, task); err != nil {
		// Do not log SDK errors, request bodies, FFmpeg input or role headers.
		http.Error(w, "processing failed", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (h handler) execute(ctx context.Context, client *oss.Client, task protocol.Task) error {
	start := time.Now()
	budget := 3590 * time.Second
	switch task.Kind {
	case "transcode":
		budget = 86370 * time.Second
	case "prove":
		budget = 110 * time.Second
	}
	job, stop := context.WithDeadline(ctx, start.Add(budget))
	defer stop()
	put := h.writer(client)
	result := protocol.Result{ID: task.ID}
	src, err := h.open(job, client, task)
	if err == nil {
		err = h.process(job, task, src, put, &result)
	}
	var code rejected
	if errors.As(err, &code) {
		result = protocol.Result{ID: task.ID, Error: string(code)}
	} else if err != nil {
		return err
	}
	result.ElapsedMS = time.Since(start).Milliseconds()
	data, err := json.Marshal(result)
	if err != nil {
		return err
	}
	// The FC request may have no deadline. Keep the final PUT and its retries
	// within the invocation window, even if processing spent its whole budget.
	commit, cancel := context.WithDeadline(ctx, start.Add(budget+5*time.Second))
	defer cancel()
	err = put(commit, protocol.ResultKey(task.ID), "application/json", data)
	// If the acknowledgement was lost, the first immutable result wins. Only
	// the final commit is idempotent this way. Never assume an existing media
	// segment is complete or interchangeable with one from another attempt.
	var svc *oss.ServiceError
	if errors.As(err, &svc) && svc.StatusCode == http.StatusConflict && svc.Code == "FileAlreadyExists" {
		return nil
	}
	return err
}

func (h handler) writer(client *oss.Client) upload {
	return func(ctx context.Context, key, mime string, data []byte) error {
		_, err := client.PutObject(ctx, &oss.PutObjectRequest{
			Bucket: &h.bucket, Key: oss.Ptr(h.prefix + key), ContentType: &mime, Body: bytes.NewReader(data),
			ForbidOverwrite: oss.Ptr("true"),
		})
		return err
	}
}

func (h handler) open(ctx context.Context, client *oss.Client, task protocol.Task) (source, error) {
	// Report a deployment mismatch as a terminal result, not a transport
	// failure. Never read or produce media for the wrong recipe.
	if task.Kind == "transcode" && task.Profile != h.profile {
		return source{}, rejected("profile_mismatch")
	}
	key := h.prefix + task.Key
	head, err := client.HeadObject(ctx, &oss.HeadObjectRequest{Bucket: &h.bucket, Key: &key})
	if err != nil {
		return source{}, err
	}
	if head.ContentLength != task.Size || head.ETag == nil || *head.ETag == "" {
		return source{}, rejected("source_changed")
	}
	return source{task.Size, func(ctx context.Context, start, end int64) (io.ReadCloser, error) {
		req := &oss.GetObjectRequest{Bucket: &h.bucket, Key: &key, IfMatch: head.ETag}
		if start != 0 || end != task.Size {
			req.Range = oss.Ptr(fmt.Sprintf("bytes=%d-%d", start, end-1))
			req.RangeBehavior = oss.Ptr("standard")
		}
		obj, err := client.GetObject(ctx, req)
		if err != nil {
			var svc *oss.ServiceError
			if errors.As(err, &svc) && svc.StatusCode == http.StatusPreconditionFailed {
				return nil, rejected("source_changed")
			}
			return nil, err
		}
		if obj.ETag != nil && *obj.ETag != *head.ETag {
			obj.Body.Close()
			return nil, rejected("source_changed")
		}
		if obj.ContentLength != end-start || (req.Range != nil && (obj.ContentRange == nil ||
			*obj.ContentRange != fmt.Sprintf("bytes %d-%d/%d", start, end-1, task.Size))) {
			obj.Body.Close()
			return nil, errors.New("OSS range mismatch")
		}
		return obj.Body, nil
	}}, nil
}

// Release the full-object stream before the probe opens its own range requests.
func verify(ctx context.Context, task protocol.Task, src *source, result *protocol.Result) (probeHint, error) {
	body, err := src.stream(ctx, 0, src.size)
	if err != nil {
		return skipProbe, err
	}
	defer body.Close()
	if task.Kind == "prove" {
		result.Valid, err = protocol.Prove(body, src.size, task.Nonce, task.Proof)
		return skipProbe, err
	}
	reader := bufio.NewReader(body)
	first, err := reader.Peek(512)
	if err != nil && err != io.EOF {
		return skipProbe, err
	}
	mime, hint := sniff(first)
	result.Kind, result.MIME, result.Size = protocol.KindFile, mime, src.size
	var input io.Reader = reader
	if hint != skipProbe && src.size <= maxCachedSource {
		input, err = src.cache(reader)
		if err != nil {
			return skipProbe, err
		}
	}
	result.SHA256, result.Secret, err = protocol.Fingerprint(input, src.size)
	return hint, err
}

func (h handler) process(ctx context.Context, task protocol.Task, src source, put upload, result *protocol.Result) error {
	var hint probeHint
	if task.Kind != "transcode" {
		var err error
		hint, err = verify(ctx, task, &src, result)
		if err != nil || hint == skipProbe {
			return err
		}
	} else if src.size <= maxCachedSource {
		body, err := src.stream(ctx, 0, src.size)
		if err != nil {
			return err
		}
		_, err = src.cache(body)
		body.Close()
		if err != nil {
			return err
		}
	}
	var m mediaInfo
	err := relay(ctx, src, nil, func(ctx context.Context, url string) error {
		var err error
		m, err = probe(ctx, url, task.Kind == "verify")
		return err
	})
	// Only an unconfirmed frame signature can fall back to the verified
	// attachment. I/O errors and rejected stream metadata still fail the task.
	if hint == probeRawFrame && err == rejected("ffprobe_failed") {
		return nil
	}
	if err != nil {
		return err
	}
	if h.maxSeconds.exceeded(max(m.duration, m.audioDuration)) {
		return rejected("duration_limit")
	}
	result.Kind = m.kind()
	if task.Kind == "transcode" {
		// A mismatch must fail before writing anything under this version.
		if !result.Kind.Playable() || result.Kind != task.MediaKind {
			return rejected("media_kind_mismatch")
		}
		result.OutputBytes, err = h.transcode(ctx, src, task.Version, m, put)
		return err
	}
	if result.Kind.Playable() {
		result.MIME = m.mediaMIME(result.MIME)
	}
	result.Duration, result.Width, result.Height = m.duration, m.width, m.height
	result.SampleRate, result.Channels = m.sampleRate, m.channels
	return nil
}
