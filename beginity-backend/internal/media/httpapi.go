package media

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/beginity/backend/internal/transport/httpmiddleware"
)

type API struct {
	Svc     *Service
	Log     *slog.Logger
	Metrics *Metrics
	Origins []string
	Ready   func(ctx context.Context) error
}

func (a *API) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/uploads", a.createUpload)
	mux.HandleFunc("POST /v1/uploads/{id}/parts", a.signParts)
	mux.HandleFunc("GET /v1/uploads/{id}", a.status)
	mux.HandleFunc("POST /v1/uploads/{id}/complete", a.complete)
	mux.HandleFunc("DELETE /v1/uploads/{id}", a.abort)
	mux.HandleFunc("GET /v1/assets/{id}/playback", a.playback)
	mux.HandleFunc("PUT /v1/assets/{id}/progress", a.progress)
	mux.HandleFunc("DELETE /v1/assets/{id}", a.deleteAsset)
	mux.HandleFunc("GET /v1/assets/{id}/review", a.review)
	mux.HandleFunc("GET /v1/img/{id}/{variant}", a.image)
	mux.HandleFunc("GET /v1/hls/{asset}/master.m3u8", a.hls)
	mux.HandleFunc("GET /v1/hls/{asset}/{rendition}/{file}", a.hls)
	mux.HandleFunc("GET /health/live", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) })
	mux.HandleFunc("GET /health/ready", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 1500*time.Millisecond)
		defer cancel()
		if a.Ready != nil && a.Ready(ctx) != nil {
			http.Error(w, "not ready", http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte("ready"))
	})
	return httpmiddleware.Chain(mux,
		httpmiddleware.RequestID,
		httpmiddleware.SecurityHeaders,
		a.cors,
		httpmiddleware.BodyLimit(64<<10), // JSON control plane only; media bytes never pass through here
		httpmiddleware.RequestTimeout(20*time.Second),
		httpmiddleware.Recover(a.Log),
		httpmiddleware.AccessLog(a.Log), // logs path only: tokens in query strings are never logged
	)
}

func (a *API) cors(next http.Handler) http.Handler {
	allowed := map[string]bool{}
	for _, o := range a.Origins {
		allowed[o] = true
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		if origin != "" {
			if !allowed[origin] {
				http.Error(w, "origin not allowed", http.StatusForbidden)
				return
			}
			w.Header().Add("Vary", "Origin")
			w.Header().Set("Access-Control-Allow-Origin", origin)
			w.Header().Set("Access-Control-Expose-Headers", "Retry-After, X-Request-ID")
		}
		if r.Method == http.MethodOptions {
			if origin == "" {
				http.Error(w, "origin required", http.StatusForbidden)
				return
			}
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE")
			w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type")
			w.Header().Set("Access-Control-Max-Age", "600")
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func bearer(r *http.Request, scheme string) string {
	h := r.Header.Get("Authorization")
	if len(h) > len(scheme)+1 && strings.EqualFold(h[:len(scheme)], scheme) && h[len(scheme)] == ' ' {
		return strings.TrimSpace(h[len(scheme)+1:])
	}
	return ""
}

func decode(r *http.Request, v any) error {
	if ct := r.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		return errValidation("body", "Content-Type must be application/json.")
	}
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return errValidation("body", "Request body is invalid.")
	}
	return nil
}

func (a *API) write(w http.ResponseWriter, r *http.Request, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": v})
}

func (a *API) fail(w http.ResponseWriter, r *http.Request, err error) {
	var e *Error
	if !errors.As(err, &e) {
		a.Log.Error("media request failed", "request_id", httpmiddleware.RequestIDFromContext(r.Context()), "path", r.URL.Path, "error", err)
		e = &Error{Kind: "server", Message: "Something went wrong. Try again."}
	}
	status := map[string]int{"validation": 400, "unauthorized": 401, "forbidden": 403, "notFound": 404, "conflict": 409, "rateLimited": 429}[e.Kind]
	if status == 0 {
		status = 500
	}
	if e.RetryAfter > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(e.RetryAfter))
	}
	a.Metrics.Inc("media_http_errors_total", "kind", e.Kind)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"success": false, "error": e})
}

func (a *API) createUpload(w http.ResponseWriter, r *http.Request) {
	tok := bearer(r, "Bearer")
	if tok == "" {
		a.fail(w, r, errUnauthorized)
		return
	}
	var req CreateUploadRequest
	if err := decode(r, &req); err != nil {
		a.fail(w, r, err)
		return
	}
	s, err := a.Svc.CreateUpload(r.Context(), tok, req)
	if err != nil {
		a.fail(w, r, err)
		return
	}
	a.write(w, r, http.StatusCreated, s)
}

func (a *API) signParts(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Parts []PartRequest `json:"parts"`
	}
	if err := decode(r, &req); err != nil {
		a.fail(w, r, err)
		return
	}
	parts, err := a.Svc.SignParts(r.Context(), r.PathValue("id"), bearer(r, "Upload"), req.Parts)
	if err != nil {
		a.fail(w, r, err)
		return
	}
	a.write(w, r, http.StatusOK, map[string]any{"parts": parts})
}

func (a *API) status(w http.ResponseWriter, r *http.Request) {
	st, err := a.Svc.Status(r.Context(), r.PathValue("id"), bearer(r, "Upload"))
	if err != nil {
		a.fail(w, r, err)
		return
	}
	a.write(w, r, http.StatusOK, st)
}

func (a *API) complete(w http.ResponseWriter, r *http.Request) {
	asset, err := a.Svc.Complete(r.Context(), r.PathValue("id"), bearer(r, "Upload"))
	if err != nil {
		a.fail(w, r, err)
		return
	}
	a.write(w, r, http.StatusOK, asset)
}

func (a *API) abort(w http.ResponseWriter, r *http.Request) {
	if err := a.Svc.Abort(r.Context(), r.PathValue("id"), bearer(r, "Upload")); err != nil {
		a.fail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (a *API) playback(w http.ResponseWriter, r *http.Request) {
	pb, err := a.Svc.Playback(r.Context(), bearer(r, "Bearer"), r.PathValue("id"))
	if err != nil {
		a.fail(w, r, err)
		return
	}
	a.write(w, r, http.StatusOK, pb)
}

func (a *API) progress(w http.ResponseWriter, r *http.Request) {
	var req struct {
		PositionMs int64 `json:"positionMs"`
	}
	if err := decode(r, &req); err != nil {
		a.fail(w, r, err)
		return
	}
	if err := a.Svc.SaveProgress(r.Context(), r.PathValue("id"), bearer(r, "Progress"), req.PositionMs); err != nil {
		a.fail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (a *API) hls(w http.ResponseWriter, r *http.Request) {
	file := r.PathValue("file")
	if file == "" {
		file = "master.m3u8"
	}
	res, err := a.Svc.HLS(r.Context(), r.PathValue("asset"), r.PathValue("rendition"), file, r.URL.Query().Get("t"))
	if err != nil {
		var e *Error
		if errors.As(err, &e) {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		a.fail(w, r, err)
		return
	}
	if res.Redirect != "" {
		w.Header().Set("Cache-Control", "private, max-age=300")
		http.Redirect(w, r, res.Redirect, http.StatusFound)
		return
	}
	w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
	// Playlists carry per-viewer signed URLs: never cache them in shared caches.
	w.Header().Set("Cache-Control", "private, max-age=60")
	_, _ = w.Write(res.Playlist)
}

func (a *API) deleteAsset(w http.ResponseWriter, r *http.Request) {
	if err := a.Svc.DeleteAsset(r.Context(), bearer(r, "Bearer"), r.PathValue("id")); err != nil {
		a.fail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// review tells the core API what the visual check now makes of an asset. Core only.
func (a *API) review(w http.ResponseWriter, r *http.Request) {
	state, err := a.Svc.VisualReview(r.Context(), bearer(r, "Bearer"), r.PathValue("id"))
	if err != nil {
		a.fail(w, r, err)
		return
	}
	a.write(w, r, http.StatusOK, state)
}

// image redirects to a short-lived storage/CDN URL. The grant travels in the
// query string because <img src> cannot send headers; it is asset-scoped,
// read-only and expires within minutes. Access logs never record queries.
func (a *API) image(w http.ResponseWriter, r *http.Request) {
	u, err := a.Svc.ImageURL(r.Context(), r.URL.Query().Get("g"), r.PathValue("id"), r.PathValue("variant"))
	if err != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	w.Header().Set("Cache-Control", "private, max-age=600")
	http.Redirect(w, r, u, http.StatusFound)
}
