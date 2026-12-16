package aliyun

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss"
	"github.com/go-wheels/vora/internal/protocol"
)

// The database and jobs use relative keys. Apply the private prefix once,
// at the OSS boundary, after validating each operation's allowed key shape.
func (c *Client) objectKey(key string) *string {
	return oss.Ptr(c.prefix + key)
}

func ossMissing(err error, code string) bool {
	var e *oss.ServiceError
	return errors.As(err, &e) && e.StatusCode == http.StatusNotFound && e.Code == code
}

func (c *Client) Initiate(ctx context.Context, key string) (string, error) {
	if _, ok := protocol.OriginalID(key); !ok {
		return "", errors.New("aliyun: invalid upload key")
	}
	res, err := c.store.InitiateMultipartUpload(ctx, &oss.InitiateMultipartUploadRequest{
		Bucket: &c.bucket, Key: c.objectKey(key), ForbidOverwrite: oss.Ptr("true"),
		ContentType: oss.Ptr("application/octet-stream"), ContentDisposition: oss.Ptr("attachment"),
	})
	if err != nil {
		return "", err
	}
	if oss.ToString(res.Bucket) != c.bucket || oss.ToString(res.Key) != c.prefix+key {
		return "", errors.New("aliyun: mismatched multipart target")
	}
	if oss.ToString(res.UploadId) == "" {
		return "", errors.New("aliyun: missing upload ID")
	}
	return *res.UploadId, nil
}

func (c *Client) SignPart(ctx context.Context, key, uploadID string, number int, size int64, ttl time.Duration) (protocol.SignedPart, error) {
	if _, ok := protocol.OriginalID(key); !ok || uploadID == "" || number < 1 || number > 10000 ||
		size <= 0 || size > 5<<30 || ttl < time.Second || ttl > 7*24*time.Hour {
		return protocol.SignedPart{}, errors.New("aliyun: invalid upload part")
	}
	res, err := c.signer.Presign(ctx, &oss.UploadPartRequest{
		Bucket: &c.bucket, Key: c.objectKey(key), UploadId: &uploadID, PartNumber: int32(number),
		ContentLength: &size, RequestCommon: oss.RequestCommon{
			Headers: map[string]string{"Content-Type": "application/octet-stream"},
		},
	}, oss.PresignExpires(ttl))
	if err != nil {
		return protocol.SignedPart{}, err
	}
	// A browser must generate Content-Length from the Blob, not set it from JS.
	if res.SignedHeaders["Content-Length"] != strconv.FormatInt(size, 10) {
		return protocol.SignedPart{}, errors.New("aliyun: unsigned part length")
	}
	delete(res.SignedHeaders, "Content-Length")
	return protocol.SignedPart{Number: number, URL: res.URL, Headers: res.SignedHeaders}, nil
}

func (c *Client) Parts(ctx context.Context, key, uploadID string) ([]protocol.Part, error) {
	if _, ok := protocol.OriginalID(key); !ok || uploadID == "" {
		return nil, errors.New("aliyun: invalid upload")
	}
	req := &oss.ListPartsRequest{Bucket: &c.bucket, Key: c.objectKey(key), UploadId: &uploadID, MaxParts: 1000}
	parts := make([]protocol.Part, 0)
	for {
		page, err := c.store.ListParts(ctx, req)
		if err != nil {
			return nil, err
		}
		if oss.ToString(page.Bucket) != c.bucket || oss.ToString(page.Key) != *req.Key ||
			oss.ToString(page.UploadId) != uploadID {
			return nil, errors.New("aliyun: mismatched multipart listing")
		}
		// A resumed upload can have gaps. Strict ordering across page
		// boundaries also caps the accumulated list at 10,000 entries.
		last := req.PartNumberMarker
		for _, p := range page.Parts {
			if p.PartNumber <= last || p.PartNumber > 10000 {
				return nil, errors.New("aliyun: invalid part sequence")
			}
			if p.Size < 1 || p.Size > 5<<30 || strings.TrimSpace(oss.ToString(p.ETag)) == "" {
				return nil, errors.New("aliyun: invalid part metadata")
			}
			last = p.PartNumber
			parts = append(parts, protocol.Part{
				Number: int(p.PartNumber), ETag: oss.ToString(p.ETag), Size: p.Size,
			})
		}
		if !page.IsTruncated {
			return parts, nil
		}
		if len(page.Parts) == 0 || page.NextPartNumberMarker < last || page.NextPartNumberMarker >= 10000 {
			return nil, errors.New("aliyun: invalid part pagination marker")
		}
		req.PartNumberMarker = page.NextPartNumberMarker
	}
}

func (c *Client) Complete(ctx context.Context, key, uploadID string, parts []protocol.Part) error {
	if _, ok := protocol.OriginalID(key); !ok || uploadID == "" || len(parts) == 0 || len(parts) > 10000 {
		return errors.New("aliyun: invalid upload")
	}
	list := make([]oss.UploadPart, len(parts))
	for i, p := range parts {
		if p.Number != i+1 || p.ETag == "" || p.Size < 1 || p.Size > 5<<30 {
			return errors.New("aliyun: incomplete upload parts")
		}
		list[i] = oss.UploadPart{PartNumber: int32(p.Number), ETag: &p.ETag}
	}
	_, err := c.store.CompleteMultipartUpload(ctx, &oss.CompleteMultipartUploadRequest{
		Bucket: &c.bucket, Key: c.objectKey(key), UploadId: &uploadID, ForbidOverwrite: oss.Ptr("true"),
		CompleteMultipartUpload: &oss.CompleteMultipartUpload{Parts: list},
	})
	// The host reconciles all completions with a single HEAD.
	return err
}

func (c *Client) Head(ctx context.Context, key string) (int64, error) {
	if _, ok := protocol.OriginalID(key); !ok {
		return -1, errors.New("aliyun: invalid source key")
	}
	res, err := c.store.HeadObject(ctx, &oss.HeadObjectRequest{Bucket: &c.bucket, Key: c.objectKey(key)})
	if err != nil {
		var e *oss.ServiceError
		if errors.As(err, &e) && e.StatusCode == http.StatusNotFound && e.Code != "NoSuchBucket" {
			return -1, nil
		}
		return -1, err
	}
	return res.ContentLength, nil
}

func (c *Client) Abort(ctx context.Context, key, uploadID string) error {
	if _, ok := protocol.OriginalID(key); !ok || uploadID == "" {
		return errors.New("aliyun: invalid upload")
	}
	_, err := c.store.AbortMultipartUpload(ctx, &oss.AbortMultipartUploadRequest{
		Bucket: &c.bucket, Key: c.objectKey(key), UploadId: &uploadID,
	})
	if ossMissing(err, "NoSuchUpload") {
		return nil
	}
	return err
}

func (c *Client) deleteObject(ctx context.Context, key string) error {
	_, err := c.store.DeleteObject(ctx, &oss.DeleteObjectRequest{Bucket: &c.bucket, Key: c.objectKey(key)})
	if ossMissing(err, "NoSuchKey") {
		return nil
	}
	return err
}

func (c *Client) Delete(ctx context.Context, key string) error {
	scope, _, ok := protocol.ParseMediaKey(key)
	if !ok {
		return errors.New("aliyun: invalid media cleanup key")
	}
	if scope == protocol.VOD {
		return c.deleteVersion(ctx, c.prefix+key)
	}
	return c.deleteObject(ctx, key)
}

func (c *Client) deleteVersion(ctx context.Context, prefix string) error {
	req := &oss.ListObjectsV2Request{Bucket: &c.bucket, Prefix: &prefix, MaxKeys: 1000}
	for {
		page, err := c.store.ListObjectsV2(ctx, req)
		if err != nil {
			return err
		}
		objects := make([]oss.ObjectIdentifier, 0, len(page.Contents))
		pending := make(map[string]struct{}, len(page.Contents))
		for _, object := range page.Contents {
			key := oss.ToString(object.Key)
			file, ok := strings.CutPrefix(key, prefix)
			if !ok {
				return errors.New("aliyun: unexpected object outside delete prefix")
			}
			if !protocol.ValidVODFile(file) {
				continue
			}
			pending[key] = struct{}{}
			objects = append(objects, oss.ObjectIdentifier{Key: object.Key})
		}
		if len(objects) != 0 {
			res, err := c.store.DeleteMultipleObjects(ctx, &oss.DeleteMultipleObjectsRequest{
				Bucket: &c.bucket, Delete: &oss.Delete{Objects: objects},
			})
			if err != nil {
				return err
			}
			// OSS returns only the keys it deleted, even on HTTP 200.
			for _, deleted := range res.DeletedObjects {
				delete(pending, oss.ToString(deleted.Key))
			}
			if len(pending) != 0 {
				return errors.New("aliyun: partial OSS batch deletion")
			}
		}
		if !page.IsTruncated {
			return nil
		}
		if oss.ToString(page.NextContinuationToken) == "" ||
			oss.ToString(page.NextContinuationToken) == oss.ToString(req.ContinuationToken) {
			return errors.New("aliyun: invalid object pagination token")
		}
		req.ContinuationToken = page.NextContinuationToken
	}
}
