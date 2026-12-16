package worker

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
)

// Each invocation exposes exactly one immutable object to the subprocess.
// No credentials, presigned URLs, local files or client paths reach FFmpeg.
type source struct {
	size int64
	open func(ctx context.Context, start, end int64) (io.ReadCloser, error) // [start, end)
}

// Keep small media in the invocation only. The hash pass, probe, packet
// scan and encoder can each request the same bytes or seek within them.
const maxCachedSource = 8 << 20

func (s *source) cache(r io.Reader) (io.Reader, error) {
	var buf bytes.Buffer
	buf.Grow(int(s.size) + bytes.MinRead)
	n, err := buf.ReadFrom(io.LimitReader(r, s.size+1))
	if err != nil {
		return nil, err
	}
	if n != s.size {
		return nil, io.ErrUnexpectedEOF
	}
	data := buf.Bytes()
	s.open = func(_ context.Context, start, end int64) (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(data[start:end])), nil
	}
	return bytes.NewReader(data), nil
}

func (s source) stream(ctx context.Context, start, end int64) (io.ReadCloser, error) {
	body, err := s.open(ctx, start, end)
	if err != nil {
		return nil, err
	}
	return &sourceReader{ctx: ctx, src: s, body: body, pos: start, end: end}, nil
}

// The SDK retries opening a GET, but a dropped response body is already
// owned by the caller. Resume the exact suffix using the original If-Match.
type sourceReader struct {
	ctx      context.Context
	src      source
	body     io.ReadCloser
	pos, end int64
	resumes  int
}

func (r *sourceReader) Close() error {
	if r.body == nil {
		return nil
	}
	err := r.body.Close()
	r.body = nil
	return err
}

func (r *sourceReader) Read(p []byte) (int, error) {
	for {
		if r.body == nil {
			return 0, io.ErrClosedPipe
		}
		if err := r.ctx.Err(); err != nil {
			return 0, err
		}
		n, err := r.body.Read(p)
		r.pos += int64(n)
		if err == nil || r.pos >= r.end {
			return n, err
		}
		if err == io.EOF {
			err = io.ErrUnexpectedEOF
		}
		var network net.Error
		if r.resumes >= 2 || (!errors.Is(err, io.ErrUnexpectedEOF) && !errors.As(err, &network)) {
			return n, err
		}
		r.Close()
		if err := r.ctx.Err(); err != nil {
			return n, err
		}
		r.resumes++
		r.body, err = r.src.open(r.ctx, r.pos, r.end)
		if err != nil || n != 0 {
			return n, err
		}
	}
}
