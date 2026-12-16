package vora

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
)

type endpoint func(*http.Request) (any, error)

func decode[T any](r *http.Request) (T, error) {
	var data T
	d := json.NewDecoder(r.Body)
	d.DisallowUnknownFields()
	d.UseNumber()
	if err := d.Decode(&data); err != nil || d.Decode(new(any)) != io.EOF {
		return data, errInvalid
	}
	return data, nil
}
func (m *Media) respond(fn endpoint) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "private, no-store")
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		r.Body = http.MaxBytesReader(w, r.Body, 4<<20)
		val, err := fn(r)
		if err != nil {
			var e *Error
			if !errors.As(err, &e) {
				m.cfg.Logger.Error("vora request failed", "route", r.Pattern, "type", fmt.Sprintf("%T", err))
				e = problem(500, "internal", "internal error")
			}
			w.WriteHeader(e.Status)
			_ = json.NewEncoder(w).Encode(e)
			return
		}
		if val == nil {
			w.WriteHeader(204)
			return
		}
		_ = json.NewEncoder(w).Encode(val)
	}
}

// Handler uses the host's context and does not establish an identity itself.
// Wrap it in authentication, CSRF and origin middleware appropriate for your app.
func (m *Media) Handler() http.Handler {
	mux := http.NewServeMux()
	route := func(pattern string, fn endpoint) {
		method, path, _ := strings.Cut(pattern, " ")
		mux.HandleFunc(method+" "+m.cfg.BasePath+path, m.respond(fn))
	}
	route("POST /uploads", func(r *http.Request) (any, error) {
		v, err := decode[UploadRequest](r)
		if err != nil {
			return nil, err
		}
		return m.StartUpload(r.Context(), v)
	})
	route("DELETE /upload-requests/{id}", func(r *http.Request) (any, error) { return nil, m.CancelUploadRequest(r.Context(), r.PathValue("id")) })
	route("GET /uploads/{id}", func(r *http.Request) (any, error) { return m.GetUpload(r.Context(), r.PathValue("id")) })
	route("DELETE /uploads/{id}", func(r *http.Request) (any, error) { return nil, m.CancelUpload(r.Context(), r.PathValue("id")) })
	route("POST /uploads/{id}/retry", func(r *http.Request) (any, error) { return m.RetryUpload(r.Context(), r.PathValue("id")) })
	route("POST /uploads/{id}/proof", func(r *http.Request) (any, error) {
		v, err := decode[UploadProof](r)
		if err != nil {
			return nil, err
		}
		return m.ProveUpload(r.Context(), r.PathValue("id"), v)
	})
	route("GET /uploads/{id}/parts", func(r *http.Request) (any, error) { return m.ListParts(r.Context(), r.PathValue("id")) })
	route("POST /uploads/{id}/parts", func(r *http.Request) (any, error) {
		v, err := decode[struct {
			Numbers []int `json:"numbers"`
		}](r)
		if err != nil {
			return nil, err
		}
		return m.SignParts(r.Context(), r.PathValue("id"), v.Numbers)
	})
	route("POST /uploads/{id}/complete", func(r *http.Request) (any, error) {
		v, err := decode[struct {
			Parts []Part `json:"parts"`
		}](r)
		if err != nil {
			return nil, err
		}
		return m.CompleteUpload(r.Context(), r.PathValue("id"), v.Parts)
	})
	route("GET /usage", func(r *http.Request) (any, error) { return m.Usage(r.Context()) })
	route("GET /assets", func(r *http.Request) (any, error) {
		q := r.URL.Query()
		limit, err := strconv.Atoi(q.Get("limit"))
		if err != nil && q.Has("limit") {
			return nil, errInvalid
		}
		offset, err := strconv.Atoi(q.Get("offset"))
		if err != nil && q.Has("offset") {
			return nil, errInvalid
		}
		filter := AssetQuery{Q: q.Get("q"), State: q.Get("state"), Kind: MediaKind(q.Get("kind")), Limit: limit, Offset: offset}
		if q.Has("cursor") {
			if q.Has("offset") || len(q["cursor"]) != 1 {
				return nil, errInvalid
			}
			return m.Browse(r.Context(), filter, q.Get("cursor"))
		}
		return m.List(r.Context(), filter)
	})
	route("GET /assets/{id}", func(r *http.Request) (any, error) { return m.Get(r.Context(), r.PathValue("id")) })
	route("PATCH /assets/{id}", func(r *http.Request) (any, error) {
		v, err := decode[AssetChanges](r)
		if err != nil {
			return nil, err
		}
		return m.Update(r.Context(), r.PathValue("id"), v)
	})
	route("GET /assets/{id}/refs", func(r *http.Request) (any, error) { return m.References(r.Context(), r.PathValue("id")) })
	route("DELETE /assets/{id}", func(r *http.Request) (any, error) {
		return nil, m.Purge(r.Context(), r.PathValue("id"))
	})
	route("POST /assets/{id}/{op}", func(r *http.Request) (any, error) {
		ctx, assetID, op := r.Context(), r.PathValue("id"), Action(r.PathValue("op"))
		switch op {
		case ActionBind, ActionUnbind:
			v, err := decode[Reference](r)
			if err != nil {
				return nil, err
			}
			if op == ActionBind {
				return nil, m.Bind(ctx, assetID, v)
			}
			return nil, m.Unbind(ctx, assetID, v)
		case ActionPlay, ActionDownload, ActionCover:
			return m.Authorize(ctx, assetID, op)
		case ActionReuse:
			return m.Reuse(ctx, assetID)
		case ActionOffline:
			return m.Offline(ctx, assetID)
		case ActionPublish:
			return m.Publish(ctx, assetID)
		case ActionTrash:
			return m.Trash(ctx, assetID)
		case ActionRestore:
			return m.Restore(ctx, assetID)
		case ActionRetry:
			return m.RetryTranscode(ctx, assetID)
		case ActionTranscode:
			return m.Transcode(ctx, assetID)
		default:
			return nil, errNotFound
		}
	})
	return mux
}
