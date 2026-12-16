package aliyun

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss"
	osscred "github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss/credentials"
	"github.com/aliyun/credentials-go/credentials"
	"github.com/go-wheels/vora/internal/protocol"
)

const (
	source        = "original/0123456789abcdef0123456789abcdef"
	testTaskID    = "abcdef0123456789abcdef0123456789"
	prefix        = "vod/1234567890abcdef1234567890abcdef/"
	storedVersion = "vora/" + prefix
)

// Run both SDKs with in-memory transports. No requests leave the process.
type transport http.HandlerFunc

func (f transport) RoundTrip(r *http.Request) (*http.Response, error) {
	w := httptest.NewRecorder()
	f(w, r)
	res := w.Result()
	res.Request = r
	return res, nil
}

func (f transport) Call(r *http.Request, _ *http.Transport) (*http.Response, error) {
	// The Tea SDK sets lowercase map keys directly. Normalize as an HTTP
	// server would before using Header.Get.
	headers := make(http.Header)
	for k, values := range r.Header {
		headers[http.CanonicalHeaderKey(k)] = values
	}
	r.Header = headers
	return f.RoundTrip(r)
}

func testCredential(t *testing.T) credentials.Credential {
	t.Helper()
	cred, err := credentials.NewCredential(&credentials.Config{
		Type: oss.Ptr("sts"), AccessKeyId: oss.Ptr("TEST"), AccessKeySecret: oss.Ptr("test-secret"),
		SecurityToken: oss.Ptr("temp/token"),
	})
	if err != nil {
		t.Fatal(err)
	}
	return cred
}

func mockClient(t *testing.T, handler transport) *Client {
	t.Helper()
	return clientAt(t, "", handler)
}

func clientAt(t *testing.T, root string, handler transport) *Client {
	t.Helper()
	c, err := New(OSSConfig{
		Region: "cn-hangzhou", Bucket: "media-bucket", Prefix: root,
		UploadEndpoint: "https://upload.example.com", Credential: testCredential(t),
	}, FCConfig{Endpoint: "fc.example.com"})
	if err != nil {
		t.Fatal(err)
	}
	c.store = oss.NewClient(oss.LoadDefaultConfig().WithRegion("cn-hangzhou").
		WithCredentialsProvider(osscred.NewStaticCredentialsProvider("TEST", "test-secret")).
		WithUseInternalEndpoint(true).WithHttpClient(&http.Client{Transport: handler}).
		WithRetryMaxAttempts(1))
	c.functions.HttpClient = handler
	return c
}

func TestRegionalEndpoint(t *testing.T) {
	c, err := New(OSSConfig{
		Region: "ap-southeast-5", Bucket: "media-bucket",
		Credential: testCredential(t),
	}, FCConfig{})
	if err != nil {
		t.Fatal(err)
	}
	if host := oss.ToString(c.functions.Endpoint); host != "fcv3.ap-southeast-5.aliyuncs.com" {
		t.Fatalf("unexpected FC endpoint %q", host)
	}
}

func TestSharedBucketIsolation(t *testing.T) {
	const dir = "apps/team-a/"
	const cover = "cover/0123456789abcdef0123456789abcdef.jpg"
	wantDeletes := map[string]bool{"/" + dir + source: true, "/" + dir + cover: true}
	c := clientAt(t, dir, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "DELETE" || !wantDeletes[r.URL.Path] {
			t.Fatalf("unexpected request in shared bucket: %s %s", r.Method, r.URL.Path)
		}
		delete(wantDeletes, r.URL.Path)
		w.WriteHeader(http.StatusNoContent)
	})
	ctx := t.Context()
	signed, err := c.SignPart(ctx, source, "session", 1, 123, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(signed.URL)
	if err != nil || u.Path != "/"+dir+source {
		t.Fatal("upload URL outside configured directory")
	}
	for _, key := range []string{source, cover} {
		if err := c.Delete(ctx, key); err != nil {
			t.Fatal(err)
		}
	}
	if len(wantDeletes) != 0 {
		t.Fatal("expected scoped deletes")
	}
	for _, key := range []string{dir + source, "apps/team-b/" + source, "../" + source, "/" + source, "original/../" + source, source + ".mp4"} {
		if _, err := c.SignPart(ctx, key, "session", 1, 123, time.Minute); err == nil || c.Delete(ctx, key) == nil {
			t.Fatalf("accepted non-relative or invalid key %q", key)
		}
	}
}

func TestV4PartSignature(t *testing.T) {
	c := mockClient(t, nil)
	part, err := c.SignPart(t.Context(), source, "session", 7, 12345, 10*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(part.URL)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	if part.Number != 7 || u.Host != "upload.example.com" || u.Path != "/vora/"+source || u.Scheme != "https" ||
		q.Get("partNumber") != "7" || q.Get("uploadId") != "session" || q.Get("x-oss-security-token") != "temp/token" ||
		q.Get("x-oss-additional-headers") != "content-length" || q.Get("x-oss-signature-version") != "OSS4-HMAC-SHA256" ||
		q.Get("x-oss-expires") != "600" && q.Get("x-oss-expires") != "599" ||
		len(part.Headers) != 1 || part.Headers["Content-Type"] != "application/octet-stream" {
		t.Fatalf("unexpected signed part: %+v", part)
	}

	// Reconstruct the canonical request independently of the SDK. In particular,
	// an altered length must not yield the original signature.
	signature := q.Get("x-oss-signature")
	q.Del("x-oss-signature")
	stamp := q.Get("x-oss-date")
	scope := stamp[:8] + "/cn-hangzhou/oss/aliyun_v4_request"
	mac := func(key []byte, input string) []byte {
		h := hmac.New(sha256.New, key)
		io.WriteString(h, input)
		return h.Sum(nil)
	}
	k := []byte("aliyun_v4test-secret")
	for _, step := range strings.Split(scope, "/") {
		k = mac(k, step)
	}
	check := func(size int) bool {
		text := fmt.Sprintf("PUT\n/media-bucket%s\n%s\ncontent-length:%d\ncontent-type:application/octet-stream\n\ncontent-length\nUNSIGNED-PAYLOAD", u.Path, q.Encode(), size)
		s := fmt.Sprintf("OSS4-HMAC-SHA256\n%s\n%s\n%x", stamp, scope, sha256.Sum256([]byte(text)))
		return signature == hex.EncodeToString(mac(k, s))
	}
	if !check(12345) || check(12346) {
		t.Fatal("incorrect V4 signature or length binding")
	}
	if _, err := c.SignPart(t.Context(), prefix+"index.m3u8", "session", 7, 1, time.Minute); err == nil {
		t.Fatal("signed delivery object for upload")
	}
}

func TestMultipartResumeAndAmbiguousCommit(t *testing.T) {
	c := clientAt(t, "apps/team-a", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/apps/team-a/"+source || r.URL.Host != "media-bucket.oss-cn-hangzhou-internal.aliyuncs.com" {
			t.Errorf("unexpected target %s", r.URL)
		}
		q := r.URL.Query()
		identity := "<EncodingType>url</EncodingType><Bucket>media-bucket</Bucket><Key>" + url.QueryEscape("apps/team-a/"+source) + "</Key><UploadId>session</UploadId>"
		switch {
		case r.Method == "POST" && q.Has("uploads"):
			if r.Header.Get("Content-Disposition") != "attachment" || r.Header.Get("Content-Type") != "application/octet-stream" {
				t.Errorf("unexpected shared object metadata: %v", r.Header)
			}
			io.WriteString(w, "<InitiateMultipartUploadResult>"+identity+"</InitiateMultipartUploadResult>")
		case r.Method == "GET" && q.Get("part-number-marker") == "":
			io.WriteString(w, "<ListPartsResult>"+identity+`<IsTruncated>true</IsTruncated><NextPartNumberMarker>1</NextPartNumberMarker><Part><PartNumber>1</PartNumber><Size>1048576</Size><ETag>"first"</ETag></Part></ListPartsResult>`)
		case r.Method == "GET" && q.Get("part-number-marker") == "1":
			io.WriteString(w, "<ListPartsResult>"+identity+`<Part><PartNumber>2</PartNumber><Size>1</Size><ETag>"last"</ETag></Part></ListPartsResult>`)
		case r.Method == "POST" && q.Get("uploadId") == "session":
			body, _ := io.ReadAll(r.Body)
			if !strings.Contains(string(body), "first") || !strings.Contains(string(body), "last") ||
				r.Header.Get("x-oss-forbid-overwrite") != "true" {
				t.Errorf("unexpected complete request: %s", body)
			}
			w.WriteHeader(404)
			io.WriteString(w, `<Error><Code>NoSuchUpload</Code></Error>`)
		case r.Method == "DELETE":
			w.WriteHeader(404)
			io.WriteString(w, `<Error><Code>NoSuchUpload</Code></Error>`)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL)
			w.WriteHeader(400)
		}
	})
	id, err := c.Initiate(t.Context(), source)
	if err != nil || id != "session" {
		t.Fatalf("initiate: %v %v", id, err)
	}
	parts, err := c.Parts(t.Context(), source, id)
	if err != nil || len(parts) != 2 || parts[1].ETag != `"last"` || parts[1].Size != 1 {
		t.Fatalf("parts: %v %v", parts, err)
	}
	if err := c.Complete(t.Context(), source, id, parts); !ossMissing(err, "NoSuchUpload") {
		t.Fatalf("expected host to reconcile completion, got %v", err)
	}
	if err := c.Abort(t.Context(), source, id); err != nil {
		t.Fatal(err)
	}
}

func TestListPartsPageBoundaries(t *testing.T) {
	const identity = "<Bucket>media-bucket</Bucket><Key>vora/" + source + "</Key><UploadId>session</UploadId>"
	const part = "<Part><PartNumber>%d</PartNumber><ETag>etag</ETag><Size>100</Size></Part>"
	const more = "<IsTruncated>true</IsTruncated><NextPartNumberMarker>%d</NextPartNumberMarker>"
	first := fmt.Sprintf(part+part, 1, 7)
	for _, tc := range []struct {
		name, first, second string
		ok                  bool
	}{
		{"sparse", first + fmt.Sprintf(more, 7), fmt.Sprintf(part, 10000), true},
		{"repeated across pages", first + fmt.Sprintf(more, 7), fmt.Sprintf(part, 7), false},
		{"out of order", first + fmt.Sprintf(part, 2), "", false},
		{"out of range", fmt.Sprintf(part, 10001), "", false},
		{"overlapping cursor", first + fmt.Sprintf(more, 1), "", false},
		{"empty truncated page", fmt.Sprintf(more, 7), "", false},
		{"empty ETag", strings.Replace(first, "etag", "", 1), "", false},
		{"empty part", strings.Replace(first, "100", "0", 1), "", false},
		{"oversized part", strings.Replace(first, "100", "5368709121", 1), "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			page := 0
			c := mockClient(t, func(w http.ResponseWriter, r *http.Request) {
				content := tc.first
				if page > 0 {
					if tc.second == "" || page > 1 || r.URL.Query().Get("part-number-marker") != "7" {
						t.Fatal("unexpected continuation")
					}
					content = tc.second
				}
				page++
				fmt.Fprintf(w, "<ListPartsResult>%s%s</ListPartsResult>", identity, content)
			})
			parts, err := c.Parts(t.Context(), source, "session")
			if tc.ok {
				if err != nil || len(parts) != 3 || parts[1].Number != 7 || parts[2].Number != 10000 {
					t.Fatalf("failed to handle sparse parts: %+v %v", parts, err)
				}
			} else if err == nil || parts != nil {
				t.Fatalf("invalid listing returned %+v %v", parts, err)
			}
		})
	}
}

func TestMultipartRequiresIdentity(t *testing.T) {
	const (
		bucket  = "<Bucket>media-bucket</Bucket>"
		key     = "<Key>vora/" + source + "</Key>"
		session = "<UploadId>session</UploadId>"
	)
	for name, identity := range map[string]string{
		"missing bucket": key + session,
		"missing key":    bucket + session,
		"missing upload": bucket + key,
		"foreign bucket": "<Bucket>other</Bucket>" + key + session,
		"foreign prefix": bucket + "<Key>other/" + source + "</Key>" + session,
		"foreign upload": bucket + key + "<UploadId>other</UploadId>",
	} {
		t.Run(name, func(t *testing.T) {
			c := mockClient(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method == "POST" {
					fmt.Fprintf(w, "<InitiateMultipartUploadResult>%s</InitiateMultipartUploadResult>", identity)
					return
				}
				fmt.Fprintf(w, "<ListPartsResult>%s</ListPartsResult>", identity)
			})
			if name != "foreign upload" {
				if id, err := c.Initiate(t.Context(), source); err == nil || id != "" {
					t.Error("accepted an unverified upload target")
				}
			}
			if parts, err := c.Parts(t.Context(), source, "session"); err == nil || parts != nil {
				t.Error("accepted an unverified listing")
			}
		})
	}
}

func TestBoundedDelete(t *testing.T) {
	var deleted int
	keys := []string{storedVersion + "master.m3u8", storedVersion + "v1/000001.ts"}
	c := mockClient(t, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		switch {
		case r.Method == "HEAD" && r.URL.Path == "/vora/"+source:
			w.WriteHeader(404)
		case r.Method == "GET" && q.Get("prefix") == storedVersion:
			if q.Get("continuation-token") == "" {
				fmt.Fprintf(w, "<ListBucketResult><IsTruncated>true</IsTruncated><NextContinuationToken>next</NextContinuationToken><Contents><Key>%s</Key></Contents><Contents><Key>%sother.txt</Key></Contents></ListBucketResult>", keys[0], storedVersion)
			} else {
				fmt.Fprintf(w, "<ListBucketResult><Contents><Key>%s</Key></Contents></ListBucketResult>", keys[1])
			}
		case r.Method == "POST" && q.Has("delete"):
			b, _ := io.ReadAll(r.Body)
			key := keys[deleted]
			if strings.Count(string(b), "<Key>") != 1 || !strings.Contains(string(b), "<Key>"+key+"</Key>") {
				t.Errorf("unexpected deletion %s", b)
			}
			fmt.Fprintf(w, "<DeleteResult><Deleted><Key>%s</Key></Deleted></DeleteResult>", key)
			deleted++
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL)
			w.WriteHeader(400)
		}
	})
	if n, err := c.Head(t.Context(), source); n != -1 || err != nil {
		t.Fatalf("missing object: %d %v", n, err)
	}
	if err := c.Delete(t.Context(), "vod/"); err == nil {
		t.Fatal("accepted broad prefix")
	}
	if err := c.Delete(t.Context(), prefix); err != nil || deleted != 2 {
		t.Fatalf("delete: %v (%d batches)", err, deleted)
	}
}

func TestDeleteVersionFailureAndRetry(t *testing.T) {
	const first = storedVersion + "v2/index.m3u8"
	const second = storedVersion + "v2/000000.ts"
	var submitted int
	c := mockClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case "GET":
			io.WriteString(w, "<ListBucketResult>")
			if submitted == 0 {
				fmt.Fprintf(w, "<Contents><Key>%s</Key></Contents>", first)
			}
			if submitted < 2 {
				fmt.Fprintf(w, "<Contents><Key>%s</Key></Contents>", second)
			}
			io.WriteString(w, "</ListBucketResult>")
		case "POST":
			submitted++
			if submitted == 1 {
				// The second object was never acknowledged.
				fmt.Fprintf(w, "<DeleteResult><Deleted><Key>%s</Key></Deleted><Deleted><Key>%s</Key></Deleted></DeleteResult>", first, first)
			} else {
				b, _ := io.ReadAll(r.Body)
				if strings.Contains(string(b), first) || !strings.Contains(string(b), second) {
					t.Errorf("unexpected retry %s", b)
				}
				fmt.Fprintf(w, "<DeleteResult><Deleted><Key>%s</Key></Deleted></DeleteResult>", second)
			}
		default:
			t.Fatalf("unexpected method %s", r.Method)
		}
	})
	if err := c.Delete(t.Context(), prefix); err == nil {
		t.Fatal("partial delete reported success")
	}
	for range 2 {
		if err := c.Delete(t.Context(), prefix); err != nil || submitted != 2 {
			t.Fatalf("retry: %v (%d batches)", err, submitted)
		}
	}
}

func TestOSSKeyBoundaries(t *testing.T) {
	c := mockClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.URL.Query().Get("prefix") != storedVersion {
			t.Fatalf("unexpected request %s %s", r.Method, r.URL)
		}
		fmt.Fprintf(w, "<ListBucketResult><Contents><Key>%smaster.m3u8</Key></Contents><Contents><Key>other/%smaster.m3u8</Key></Contents></ListBucketResult>", storedVersion, prefix)
	})
	ctx := t.Context()
	key := prefix + "master.m3u8"
	if _, err := c.Parts(ctx, key, "session"); err == nil {
		t.Fatal("listed parts outside original/")
	}
	if _, err := c.Head(ctx, key); err == nil {
		t.Fatal("accepted a rendition as a source")
	}
	if c.Abort(ctx, key, "session") == nil || c.Abort(ctx, source, "") == nil ||
		c.DeleteResult(ctx, "../other") == nil || c.Delete(ctx, prefix) == nil {
		t.Fatal("accepted an unsafe cleanup request")
	}
}

func TestPrivateResultIsNotMedia(t *testing.T) {
	c := mockClient(t, func(_ http.ResponseWriter, r *http.Request) {
		t.Fatalf("media operation reached OSS: %s %s", r.Method, r.URL.Path)
	})
	ctx := t.Context()
	const key = "task/0123456789abcdef0123456789abcdef.json"
	if _, err := c.Initiate(ctx, key); err == nil {
		t.Fatal("initiated multipart upload for a private result")
	}
	if _, err := c.SignPart(ctx, key, "session", 1, 1024, time.Minute); err == nil {
		t.Fatal("issued an upload URL for a private result")
	}
	if c.Delete(ctx, key) == nil || c.DeleteResult(ctx, source) == nil {
		t.Fatal("cleanup crossed the media/result boundary")
	}
}

func TestOSSDeleteErrors(t *testing.T) {
	for _, code := range []string{"NoSuchKey", "NoSuchBucket", "AccessDenied"} {
		t.Run(code, func(t *testing.T) {
			c := mockClient(t, func(w http.ResponseWriter, r *http.Request) {
				if code == "AccessDenied" {
					w.WriteHeader(403)
				} else {
					w.WriteHeader(404)
				}
				fmt.Fprintf(w, "<Error><Code>%s</Code></Error>", code)
			})
			for _, err := range []error{c.Delete(t.Context(), source), c.DeleteResult(t.Context(), testTaskID)} {
				if (err == nil) != (code == "NoSuchKey") {
					t.Fatalf("delete: %v", err)
				}
			}
			if c.Abort(t.Context(), source, "session") == nil {
				t.Fatal("ignored unexpected abort error")
			}
		})
	}
}

func TestFCTaskBoundaries(t *testing.T) {
	c := mockClient(t, func(_ http.ResponseWriter, r *http.Request) {
		t.Fatalf("invalid task reached cloud: %s %s", r.Method, r.URL.Path)
	})
	ctx := t.Context()
	for _, id := range []string{
		"", "1234", testTaskID[:31], testTaskID + "0", strings.ToUpper(testTaskID),
		"g" + testTaskID[1:], "-" + testTaskID[1:], "../" + testTaskID, "vora-" + testTaskID,
	} {
		task := protocol.Task{ID: id, Kind: "verify", Key: source, Size: 42}
		if c.Submit(ctx, task) == nil || c.DeleteResult(ctx, id) == nil {
			t.Errorf("accepted task ID %q for submission or cleanup", id)
		}
		if _, err := c.Poll(ctx, task); err == nil {
			t.Errorf("accepted task ID %q for polling", id)
		}
	}
	for _, task := range []protocol.Task{
		{ID: testTaskID, Kind: "verify", Key: "task/" + testTaskID + ".json", Size: 42},
		{ID: testTaskID, Kind: "verify", Key: "vora/" + source, Size: 42},
		{ID: testTaskID, Kind: "verify", Key: source, Size: 42, MediaKind: protocol.KindAudio},
		{ID: testTaskID, Kind: "transcode", Profile: "custom-v1", Key: source, Size: 42, Version: testTaskID},
		{ID: testTaskID, Kind: "transcode", Key: source, Size: 42, Version: testTaskID, MediaKind: protocol.KindVideo},
		{ID: testTaskID, Kind: "transcode", Profile: "custom-v1", Key: source, Size: 42, Version: testTaskID, MediaKind: protocol.KindFile},
		{ID: testTaskID, Kind: "transcode", Profile: "custom-v1", Key: source, Size: 42, Version: strings.Repeat("0", 32), MediaKind: protocol.KindVideo},
	} {
		if c.Submit(ctx, task) == nil {
			t.Errorf("accepted task with invalid source or output: %+v", task)
		}
	}
}

func TestFCAsync(t *testing.T) {
	task := protocol.Task{ID: testTaskID, Kind: "prove", Key: source, Size: 42, Nonce: strings.Repeat("a", 64), Proof: strings.Repeat("b", 64)}
	want := task
	want.Prefix = "apps/team-a/"
	status, code := "Running", 202
	c := clientAt(t, "apps/team-a", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Host == "fc.example.com" && !strings.HasPrefix(r.Header.Get("Authorization"), "ACS3-HMAC-SHA256 ") {
			t.Error("missing FC signature")
		}
		switch r.URL.Path {
		case "/2023-03-30/functions/vora-verify/invocations":
			if r.Header.Get("x-fc-async-task-id") != "vora-"+testTaskID || r.Header.Get("x-fc-invocation-type") != "Async" {
				t.Errorf("unexpected invocation headers %v", r.Header)
			}
			var actual protocol.Task
			if err := json.NewDecoder(r.Body).Decode(&actual); err != nil || actual != want {
				t.Errorf("unexpected event %+v %v", actual, err)
			}
			w.WriteHeader(code)
			if code >= 400 {
				io.WriteString(w, `{"Code":"Conflict","Message":"conflict"}`)
			}
		case "/2023-03-30/functions/vora-verify/async-tasks/vora-" + testTaskID:
			fmt.Fprintf(w, `{"status":%q,"taskId":"vora-%s"}`, status, testTaskID)
		case "/apps/team-a/task/" + testTaskID + ".json":
			if r.URL.Host != "media-bucket.oss-cn-hangzhou-internal.aliyuncs.com" {
				t.Errorf("unexpected result endpoint %v", r.URL)
			}
			if r.Method == "DELETE" {
				w.WriteHeader(204)
			} else {
				fmt.Fprintf(w, `{"id":%q,"valid":true}`, testTaskID)
			}
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL)
			w.WriteHeader(400)
		}
	})
	for _, code = range []int{202, 409, 403} {
		if err := c.Submit(t.Context(), task); (err != nil) != (code == 403) {
			t.Fatalf("submit (HTTP %d): %v", code, err)
		}
	}
	if res, err := c.Poll(t.Context(), task); err != nil || res != nil {
		t.Fatalf("running: %v %v", res, err)
	}
	status = "Succeeded"
	if res, err := c.Poll(t.Context(), task); err != nil || res == nil || !res.Valid || res.ID != task.ID {
		t.Fatalf("succeeded: %v %v", res, err)
	}
	if err := c.DeleteResult(t.Context(), task.ID); err != nil {
		t.Fatal(err)
	}
}

// Exercise the SDK's HTTP path, including connection reuse by concurrent
// schedulers. The in-memory transport used by other tests skips this path.
func TestConcurrentFCTransport(t *testing.T) {
	const base = "/2023-03-30/functions/vora-verify/"
	task := protocol.Task{ID: testTaskID, Kind: "verify", Key: source, Size: 42}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case base + "async-tasks/vora-" + testTaskID:
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"status":"Running","taskId":"vora-%s"}`, testTaskID)
		case base + "invocations":
			http.Redirect(w, r, "/redirected", http.StatusFound)
		default:
			t.Errorf("signed FC request followed redirect to %s", r.URL.Path)
			w.WriteHeader(http.StatusAccepted)
		}
	}))
	defer server.Close()
	c, err := New(OSSConfig{
		Region: "cn-hangzhou", Bucket: "media-bucket", Credential: testCredential(t),
	}, FCConfig{Endpoint: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	c.functions.NoProxy = c.functions.Endpoint
	c.functions.Ca = oss.Ptr(string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})))

	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for range 4 {
				if result, err := c.Poll(t.Context(), task); err != nil || result != nil {
					t.Errorf("poll: %v, %v", result, err)
					return
				}
			}
		})
	}
	wg.Wait()
	if err := c.Submit(t.Context(), task); err == nil {
		t.Fatal("FC redirect reported as an accepted task")
	}
}

func TestFCConflictRequiresExistingTask(t *testing.T) {
	task := protocol.Task{ID: testTaskID, Kind: "transcode", Profile: "custom-v1", Version: testTaskID, MediaKind: protocol.KindAudio, Key: source, Size: 42}
	const base = "/2023-03-30/functions/vora-transcode/"
	for _, tc := range []struct {
		code int
		body string
		ok   bool
	}{
		{404, `{"Code":"NotFound","Message":"not found"}`, false},
		{403, `{"Code":"Forbidden","Message":"denied"}`, false},
		{200, `{"status":"Running"}`, false},
		{200, `{"status":"Running","taskId":"vora-other"}`, false},
		{200, `{"status":"Succeeded","taskId":"vora-` + testTaskID + `"}`, true},
	} {
		c := mockClient(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case base + "invocations":
				w.WriteHeader(409)
				io.WriteString(w, `{"Code":"Conflict","Message":"conflict"}`)
			case base + "async-tasks/vora-" + testTaskID:
				w.WriteHeader(tc.code)
				io.WriteString(w, tc.body)
			default:
				t.Fatalf("unexpected request %s", r.URL)
			}
		})
		if err := c.Submit(t.Context(), task); (err == nil) != tc.ok || errors.Is(err, ErrTaskFailed) {
			t.Fatalf("conflict %s: %v", tc.body, err)
		}
	}
}

func TestFCResultReconciliation(t *testing.T) {
	task := protocol.Task{ID: testTaskID, Kind: "transcode", Profile: "custom-v1", Version: testTaskID, MediaKind: protocol.KindVideo, Key: source, Size: 42}
	const result = `{"id":"` + testTaskID + `","outputBytes":87}`
	const missing = `<Error><Code>NoSuchKey</Code></Error>`
	for _, tc := range []struct {
		status string
		code   int // Result object status, or zero if it must not be queried.
		body   string
		want   string
	}{
		{"Failed", 200, result, "done"},
		{"Stopped", 200, result, "done"},
		{"Invalid", 200, result, "done"},
		{"Expired", 200, result, "done"},
		{"404", 200, result, "done"},
		{"Failed", 404, missing, "failed"},
		{"Stopped", 404, missing, "failed"},
		{"Invalid", 404, missing, "failed"},
		{"Expired", 404, missing, "failed"},
		{"Succeeded", 200, result, "done"},
		{"Succeeded", 404, missing, "failed"},
		{"Succeeded", 404, "<Error><Code>NoSuchBucket</Code></Error>", "retry"},
		{"Succeeded", 403, "<Error><Code>AccessDenied</Code></Error>", "retry"},
		{"Succeeded", 500, "<Error><Code>InternalError</Code></Error>", "retry"},
		{"404", 404, missing, "retry"},
		{"403", 0, "", "retry"},
		{"missing-id", 0, "", "retry"},
		{"Unknown", 0, "", "retry"},
		{"Failed", 403, "<Error><Code>AccessDenied</Code></Error>", "retry"},
		{"Failed", 404, "<Error><Code>NoSuchBucket</Code></Error>", "retry"},
		{"Failed", 500, "<Error><Code>InternalError</Code></Error>", "retry"},
		{"Failed", 200, "invalid", "retry"},
		{"Failed", 200, `{"id":"other","outputBytes":87}`, "retry"},
		{"Succeeded", 200, `{"id":"other","outputBytes":87}`, "retry"},
		{"404", 200, strings.Repeat(" ", 64<<10) + result, "retry"},
	} {
		t.Run(fmt.Sprintf("%s-%d-%s", tc.status, tc.code, tc.want), func(t *testing.T) {
			var read bool
			c := mockClient(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "GET" {
					t.Fatalf("unexpected %s", r.Method)
				}
				switch r.URL.Path {
				case "/2023-03-30/functions/vora-transcode/async-tasks/vora-" + testTaskID:
					w.Header().Set("Content-Type", "application/json")
					switch tc.status {
					case "404":
						w.WriteHeader(404)
						io.WriteString(w, `{"Code":"NotFound","Message":"expired"}`)
					case "403":
						w.WriteHeader(403)
						io.WriteString(w, `{"Code":"Forbidden","Message":"denied"}`)
					case "missing-id":
						io.WriteString(w, `{"status":"Succeeded"}`)
					default:
						fmt.Fprintf(w, `{"status":%q,"taskId":"vora-%s"}`, tc.status, testTaskID)
					}
				case "/vora/task/" + testTaskID + ".json":
					if tc.code == 0 || read {
						t.Fatal("unexpected result request")
					}
					read = true
					w.WriteHeader(tc.code)
					io.WriteString(w, tc.body)
				default:
					t.Fatalf("unexpected request %s", r.URL)
				}
			})
			res, err := c.Poll(t.Context(), task)
			if read != (tc.code != 0) || errors.Is(err, ErrTaskFailed) != (tc.want == "failed") ||
				(err == nil) != (tc.want == "done") || (res != nil) != (tc.want == "done") ||
				res != nil && (res.ID != task.ID || res.OutputBytes != 87) {
				t.Fatalf("poll: %+v, %v, result read=%t", res, err, read)
			}
		})
	}
}
