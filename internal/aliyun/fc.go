package aliyun

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	fc "github.com/alibabacloud-go/fc-20230330/v4/client"
	"github.com/alibabacloud-go/tea/dara"
	"github.com/alibabacloud-go/tea/tea"
	"github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss"
	"github.com/go-wheels/vora/internal/protocol"
)

// FC task IDs must start with a letter or underscore and fit in 128 bytes.
const taskPrefix = "vora-"

// ErrTaskFailed means FC finished and OSS confirmed that the result is absent.
// Only then may the host retry with a new task ID and discard the old output.
var ErrTaskFailed = errors.New("aliyun: FC task failed")

// Tea's default transport rewrites a shared http.Client.Timeout on each
// request, racing concurrent polls. Keep the SDK's TLS and proxy settings
// but initialize a single connection pool per FC endpoint.
type fcHTTP struct {
	once   sync.Once
	client http.Client
}

func (h *fcHTTP) Call(req *http.Request, transport *http.Transport) (*http.Response, error) {
	h.once.Do(func() {
		transport.MaxIdleConnsPerHost = 4
		transport.IdleConnTimeout = 90 * time.Second
		h.client.Transport = transport
		h.client.Timeout = 20 * time.Second
		h.client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	})
	res, err := h.client.Do(req)
	// A signed call is valid for its original endpoint only. The SDK would
	// otherwise treat a 3xx response as an accepted asynchronous invocation.
	if err == nil && res.StatusCode >= 300 && res.StatusCode < 400 {
		res.Body.Close()
		return nil, errors.New("aliyun: unexpected FC redirect")
	}
	return res, err
}

func fcStatus(err error, status int) bool {
	var e *tea.SDKError
	return errors.As(err, &e) && tea.IntValue(e.StatusCode) == status
}

func (c *Client) function(t protocol.Task) (string, error) {
	if !protocol.ValidID(t.ID) {
		return "", errors.New("aliyun: invalid task ID")
	}
	switch t.Kind {
	case "verify", "prove":
		return c.verify, nil
	case "transcode":
		return c.transcode, nil
	default:
		return "", errors.New("aliyun: unknown task kind")
	}
}

func (c *Client) Submit(ctx context.Context, t protocol.Task) error {
	name, err := c.function(t)
	if err != nil {
		return err
	}
	if !t.ValidInput() {
		return errors.New("aliyun: invalid task input")
	}
	t.Prefix = c.prefix
	body, err := json.Marshal(t)
	if err != nil {
		return err
	}
	res, err := c.functions.InvokeFunctionWithContext(ctx, &name,
		&fc.InvokeFunctionRequest{Body: bytes.NewReader(body)},
		&fc.InvokeFunctionHeaders{
			XFcInvocationType: oss.Ptr("Async"), XFcAsyncTaskId: oss.Ptr(taskPrefix + t.ID),
		}, &dara.RuntimeOptions{})
	if err != nil {
		// A duplicate task ID returns 409. Confirm that this function actually
		// has the task before treating a conflict as an accepted delivery.
		if fcStatus(err, http.StatusConflict) {
			_, err = c.taskStatus(ctx, name, t.ID)
		}
		return err
	}
	if body, ok := res.Body.(io.Closer); ok {
		return body.Close()
	}
	return nil
}

func (c *Client) taskStatus(ctx context.Context, name, id string) (string, error) {
	task := taskPrefix + id
	res, err := c.functions.GetAsyncTaskWithContext(ctx, &name, &task,
		&fc.GetAsyncTaskRequest{}, nil, &dara.RuntimeOptions{})
	if err != nil {
		return "", err
	}
	if res.Body == nil || oss.ToString(res.Body.Status) == "" {
		return "", errors.New("aliyun: missing FC task status")
	}
	if oss.ToString(res.Body.TaskId) != task {
		return "", errors.New("aliyun: mismatched FC task ID")
	}
	return *res.Body.Status, nil
}

func (c *Client) Poll(ctx context.Context, t protocol.Task) (*protocol.Result, error) {
	name, err := c.function(t)
	if err != nil {
		return nil, err
	}
	status, err := c.taskStatus(ctx, name, t.ID)
	if err != nil {
		if fcStatus(err, http.StatusNotFound) {
			// FC task history may expire before the private result object.
			// A missing task alone does not prove a failed execution.
			return c.readResult(ctx, t.ID)
		}
		return nil, err
	}
	switch status {
	case "Enqueued", "Dequeued", "Running", "Retrying", "Stopping":
		return nil, nil
	case "Succeeded", "Failed", "Stopped", "Invalid", "Expired":
		// FC can report Succeeded for an event rejected by the container,
		// or Failed after a successful commit. The worker writes the result
		// before responding and OSS provides strong read-after-write consistency.
		// Only NoSuchKey confirms absence. A denied or interrupted read cannot.
		result, err := c.readResult(ctx, t.ID)
		if ossMissing(err, "NoSuchKey") {
			return nil, fmt.Errorf("%w: %s (%s)", ErrTaskFailed, t.ID, status)
		}
		return result, err
	default:
		return nil, fmt.Errorf("aliyun: unknown FC task status %q", status)
	}
}

func (c *Client) readResult(ctx context.Context, id string) (*protocol.Result, error) {
	res, err := c.store.GetObject(ctx, &oss.GetObjectRequest{
		Bucket: &c.bucket, Key: c.objectKey(protocol.ResultKey(id)),
	})
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	const maxResult = 64 << 10
	body, err := io.ReadAll(io.LimitReader(res.Body, maxResult+1))
	if err != nil {
		return nil, err
	}
	if len(body) > maxResult {
		return nil, errors.New("aliyun: oversized FC result")
	}
	var result protocol.Result
	if err := json.Unmarshal(body, &result); err != nil {
		return nil, err
	}
	if result.ID != id {
		return nil, errors.New("aliyun: mismatched FC result ID")
	}
	return &result, nil
}

func (c *Client) DeleteResult(ctx context.Context, id string) error {
	if !protocol.ValidID(id) {
		return errors.New("aliyun: invalid result ID")
	}
	return c.deleteObject(ctx, protocol.ResultKey(id))
}
