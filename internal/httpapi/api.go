// Package httpapi HTTP isteğini iş katmanına çevirir; iş kuralı içermez.
package httpapi

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/kayabetul744/sosyal-akis-api/internal/domain"
	"github.com/kayabetul744/sosyal-akis-api/internal/service"
)

//go:embed openapi.yaml
var openapi []byte

//go:embed docs.html
var docs []byte

type API struct {
	feed        *service.Feed
	ready       func(context.Context) error
	log         *slog.Logger
	allowBypass bool // yalnızca ölçüm için: önbelleği atlayan ?cache=off
}

func New(feed *service.Feed, ready func(context.Context) error, log *slog.Logger, allowBypass bool) http.Handler {
	a := &API{feed, ready, log, allowBypass}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/users", a.createUser)
	mux.HandleFunc("PUT /v1/following/{id}", a.follow)
	mux.HandleFunc("DELETE /v1/following/{id}", a.unfollow)
	mux.HandleFunc("POST /v1/posts", a.publish)
	mux.HandleFunc("PUT /v1/posts/{id}/like", a.like)
	mux.HandleFunc("GET /v1/feed", a.readFeed)
	mux.HandleFunc("GET /healthz", a.health)
	mux.HandleFunc("GET /openapi.yaml", static("application/yaml", openapi))
	mux.HandleFunc("GET /docs", static("text/html; charset=utf-8", docs))
	return a.logged(mux)
}

func static(contentType string, body []byte) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", contentType)
		_, _ = w.Write(body)
	}
}

func (a *API) createUser(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Username string `json:"username"`
	}
	if !a.decode(w, r, &in) {
		return
	}
	user, err := a.feed.CreateUser(r.Context(), in.Username)
	a.reply(w, http.StatusCreated, user, err)
}

func (a *API) publish(w http.ResponseWriter, r *http.Request) {
	user, ok := a.caller(w, r)
	if !ok {
		return
	}
	var in struct {
		Body string `json:"body"`
	}
	if !a.decode(w, r, &in) {
		return
	}
	post, err := a.feed.Publish(r.Context(), user, in.Body)
	a.reply(w, http.StatusCreated, post, err)
}

func (a *API) follow(w http.ResponseWriter, r *http.Request)   { a.act(w, r, a.feed.Follow) }
func (a *API) unfollow(w http.ResponseWriter, r *http.Request) { a.act(w, r, a.feed.Unfollow) }
func (a *API) like(w http.ResponseWriter, r *http.Request)     { a.act(w, r, a.feed.Like) }

func (a *API) act(w http.ResponseWriter, r *http.Request, do func(context.Context, int64, int64) error) {
	user, ok := a.caller(w, r)
	if !ok {
		return
	}
	target, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || target <= 0 {
		a.fail(w, fmt.Errorf("%w: kimlik pozitif sayı olmalı", domain.ErrInvalid))
		return
	}
	a.reply(w, http.StatusNoContent, nil, do(r.Context(), user, target))
}

func (a *API) readFeed(w http.ResponseWriter, r *http.Request) {
	user, ok := a.caller(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	cursor, err1 := optionalInt(q.Get("cursor"))
	limit, err2 := optionalInt(q.Get("limit"))
	if err := errors.Join(err1, err2); err != nil {
		a.fail(w, fmt.Errorf("%w: cursor ve limit pozitif sayı olmalı", domain.ErrInvalid))
		return
	}
	bypass := a.allowBypass && q.Get("cache") == "off"
	page, err := a.feed.Read(r.Context(), user, cursor, int(min(limit, domain.MaxLimit)), bypass)
	if err != nil {
		a.fail(w, err)
		return
	}
	out := map[string]any{"data": page.Posts, "next_cursor": nil}
	if page.NextCursor > 0 {
		out["next_cursor"] = strconv.FormatInt(page.NextCursor, 10)
	}
	w.Header().Set("X-Cache", string(page.Source))
	a.reply(w, http.StatusOK, out, nil)
}

func (a *API) health(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	if err := a.ready(ctx); err != nil {
		a.log.Error("hazır değil", "hata", err)
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "unavailable"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// caller isteği yapan kullanıcıyı okur. Kimlik doğrulama bu servisin işi değildir:
// X-User-ID başlığını öndeki API geçidi ekler, servis dışarıya doğrudan açılmaz.
func (a *API) caller(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.Header.Get("X-User-ID"), 10, 64)
	if err != nil || id <= 0 {
		writeError(w, http.StatusUnauthorized, "X-User-ID başlığı gerekli")
		return 0, false
	}
	return id, true
}

func (a *API) decode(w http.ResponseWriter, r *http.Request, dst any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		writeError(w, http.StatusBadRequest, "gövde geçerli JSON değil ya da bilinmeyen alan içeriyor")
		return false
	}
	return true
}

func (a *API) reply(w http.ResponseWriter, status int, body any, err error) {
	switch {
	case err != nil:
		a.fail(w, err)
	case status == http.StatusNoContent:
		w.WriteHeader(status)
	default:
		writeJSON(w, status, body)
	}
}

func (a *API) fail(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, domain.ErrInvalid):
		writeError(w, http.StatusUnprocessableEntity, err.Error())
	case errors.Is(err, domain.ErrNotFound):
		writeError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, domain.ErrConflict):
		writeError(w, http.StatusConflict, err.Error())
	default:
		a.log.Error("istek tamamlanamadı", "hata", err)
		writeError(w, http.StatusInternalServerError, "beklenmeyen hata")
	}
}

func optionalInt(s string) (int64, error) {
	if s == "" {
		return 0, nil
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err == nil && n <= 0 {
		err = strconv.ErrRange
	}
	return n, err
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]string{"error": message})
}

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (s *statusWriter) WriteHeader(code int) {
	s.status = code
	s.ResponseWriter.WriteHeader(code)
}

func (a *API) logged(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		sw := &statusWriter{w, http.StatusOK}
		next.ServeHTTP(sw, r)
		a.log.Debug("istek", "yöntem", r.Method, "yol", r.URL.Path, "durum", sw.status, "süre", time.Since(start))
	})
}
