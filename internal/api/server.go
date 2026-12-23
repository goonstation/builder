// Package api serves the builder's HTTP API (v1).
package api

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"goonstation-builder/internal/build"
	"goonstation-builder/internal/events"
	"goonstation-builder/internal/manager"
)

// APIVersion is the major version of the HTTP contract.
const APIVersion = 1

// maxSpecBytes bounds the POST /v1/builds body.
const maxSpecBytes = 1 << 20

// Server holds the API's dependencies.
type Server struct {
	Token     string
	Version   string
	Manager   *manager.Manager
	Runtimes  *build.Runtimes
	Logger    *slog.Logger
	Heartbeat time.Duration
	// CDNUpload reports whether object storage is configured, so specs with
	// cdn.upload can be built.
	CDNUpload bool

	transferMu   sync.Mutex
	transfers    int
	lastTransfer time.Time
}

// Handler returns the API's routes.
func (s *Server) Handler() http.Handler {
	if s.Heartbeat == 0 {
		s.Heartbeat = 2 * time.Second
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /livez", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "ok\n")
	})

	api := http.NewServeMux()
	api.HandleFunc("GET /v1/health", s.health)
	api.HandleFunc("POST /v1/builds", s.startBuild)
	api.HandleFunc("GET /v1/builds/{id}", s.getBuild)
	api.HandleFunc("GET /v1/builds/{id}/events", s.trackTransfer(s.streamEvents))
	api.HandleFunc("DELETE /v1/builds/{id}", s.cancelBuild)
	api.HandleFunc("GET /v1/builds/{id}/artifacts/{name}", s.trackTransfer(s.artifact))
	api.HandleFunc("GET /v1/runtimes/byond/{file}", s.trackTransfer(s.byondRuntime))
	api.HandleFunc("GET /v1/runtimes/rustg/{file}", s.trackTransfer(s.rustgRuntime))
	api.HandleFunc("GET /v1/runtimes/byond-tracy-writer/latest.zip", s.trackTransfer(s.tracyRuntime))
	mux.Handle("/v1/", s.auth(api))

	return mux
}

// Goonhub makes separate requests for the event stream, artifacts and runtimes.
// Health checks must not keep a draining server alive.
func (s *Server) trackTransfer(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		s.transferMu.Lock()
		s.transfers++
		s.transferMu.Unlock()
		defer func() {
			s.transferMu.Lock()
			s.transfers--
			s.lastTransfer = time.Now()
			s.transferMu.Unlock()
		}()
		next(w, r)
	}
}

// Drain keeps the listener open for follow-up downloads until transfers have
// been idle for five seconds or the shared drain deadline expires.
func (s *Server) Drain(ctx context.Context) error {
	if err := s.Manager.Drain(ctx); err != nil {
		return err
	}
	const idle = 5 * time.Second
	for {
		s.transferMu.Lock()
		wait := idle - time.Since(s.lastTransfer)
		if s.transfers > 0 {
			wait = idle
		}
		s.transferMu.Unlock()
		if wait <= 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
	}
}

func (s *Server) auth(next http.Handler) http.Handler {
	want := []byte("Bearer " + s.Token)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got := []byte(r.Header.Get("Authorization"))
		if subtle.ConstantTimeCompare(got, want) != 1 {
			writeError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

type buildSummary struct {
	ID        string        `json:"id"`
	ServerID  string        `json:"serverId"`
	Running   bool          `json:"running"`
	StartedAt time.Time     `json:"startedAt"`
	Result    *events.Event `json:"result,omitempty"`
}

func summarize(b *manager.Build) buildSummary {
	return buildSummary{
		ID:        b.ID,
		ServerID:  b.ServerID,
		Running:   b.Running(),
		StartedAt: b.StartedAt,
		Result:    b.Log.Result(),
	}
}

func (s *Server) health(w http.ResponseWriter, _ *http.Request) {
	running := []buildSummary{}
	for _, b := range s.Manager.Running() {
		running = append(running, summarize(b))
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status":     "ok",
		"version":    s.Version,
		"apiVersion": APIVersion,
		"cdnUpload":  s.CDNUpload,
		"running":    running,
	})
}

func (s *Server) startBuild(w http.ResponseWriter, r *http.Request) {
	var spec build.Spec
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxSpecBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&spec); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return
	}
	if err := spec.Validate(); err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	if spec.CDN.Upload != nil && !s.CDNUpload {
		writeError(w, http.StatusUnprocessableEntity, "cdn.upload: object storage is not configured on this builder")
		return
	}

	b, err := s.Manager.Start(&spec)
	switch {
	case errors.Is(err, manager.ErrServerBusy), errors.Is(err, manager.ErrExists):
		writeError(w, http.StatusConflict, err.Error())
		return
	case errors.Is(err, manager.ErrShutdown):
		writeError(w, http.StatusServiceUnavailable, err.Error())
		return
	case err != nil:
		s.Logger.Error("failed to start build", "err", err)
		writeError(w, http.StatusInternalServerError, "failed to start build")
		return
	}

	w.Header().Set("Location", "/v1/builds/"+b.ID)
	writeJSON(w, http.StatusAccepted, map[string]string{"id": b.ID})
}

func (s *Server) lookup(w http.ResponseWriter, r *http.Request) (*manager.Build, bool) {
	b, ok := s.Manager.Get(r.PathValue("id"))
	if !ok {
		writeError(w, http.StatusNotFound, "build not found")
	}
	return b, ok
}

func (s *Server) getBuild(w http.ResponseWriter, r *http.Request) {
	if b, ok := s.lookup(w, r); ok {
		writeJSON(w, http.StatusOK, summarize(b))
	}
}

func (s *Server) cancelBuild(w http.ResponseWriter, r *http.Request) {
	found, wasRunning := s.Manager.Cancel(r.PathValue("id"))
	switch {
	case !found:
		writeError(w, http.StatusNotFound, "build not found")
	case !wasRunning:
		writeError(w, http.StatusConflict, "build is not running")
	default:
		writeJSON(w, http.StatusAccepted, map[string]bool{"cancelled": true})
	}
}

// streamEvents writes NDJSON events after ?after=<seq>, then follows the log
// until the build ends, sending heartbeats while idle.
func (s *Server) streamEvents(w http.ResponseWriter, r *http.Request) {
	b, ok := s.lookup(w, r)
	if !ok {
		return
	}
	var after int64
	if v := r.URL.Query().Get("after"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 0 {
			writeError(w, http.StatusBadRequest, "after must be a non-negative integer")
			return
		}
		after = n
	}

	flusher, _ := w.(http.Flusher)
	rc := http.NewResponseController(w)
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	enc := json.NewEncoder(w)
	ticker := time.NewTicker(s.Heartbeat)
	defer ticker.Stop()

	for {
		evs, closed, changed := b.Log.Since(after)
		for _, e := range evs {
			if err := enc.Encode(e); err != nil {
				return
			}
			after = e.Seq
		}
		if flusher != nil {
			flusher.Flush()
		}
		if closed {
			// Drain anything appended between Since and the close.
			if more, _, _ := b.Log.Since(after); len(more) == 0 {
				return
			}
			continue
		}
		_ = rc.SetWriteDeadline(time.Now().Add(30 * time.Second))
		select {
		case <-r.Context().Done():
			return
		case <-changed:
		case <-ticker.C:
			if err := enc.Encode(events.Event{Type: events.TypeHeartbeat, TS: time.Now().UTC()}); err != nil {
				return
			}
		}
	}
}

var artifactNames = map[string]bool{
	build.ArtifactGame: true,
	build.ArtifactRsc:  true,
	build.ArtifactCDN:  true,
}

func (s *Server) artifact(w http.ResponseWriter, r *http.Request) {
	b, ok := s.lookup(w, r)
	if !ok {
		return
	}
	name := r.PathValue("name")
	if !artifactNames[name] {
		writeError(w, http.StatusNotFound, "unknown artifact")
		return
	}
	res := b.Log.Result()
	if res == nil || res.Status != events.StatusSucceeded {
		writeError(w, http.StatusConflict, "build has not succeeded")
		return
	}
	serveFile(w, r, filepath.Join(b.Dir, name))
}

var (
	byondFileRe = regexp.MustCompile(`^(\d+\.\d+)\.tar\.gz$`)
	rustgFileRe = regexp.MustCompile(`^([A-Za-z0-9_-][A-Za-z0-9._-]{0,63})\.zip$`)
)

func (s *Server) byondRuntime(w http.ResponseWriter, r *http.Request) {
	m := byondFileRe.FindStringSubmatch(r.PathValue("file"))
	if m == nil {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	serveFile(w, r, s.Runtimes.ByondArchive(m[1]))
}

func (s *Server) rustgRuntime(w http.ResponseWriter, r *http.Request) {
	m := rustgFileRe.FindStringSubmatch(r.PathValue("file"))
	if m == nil || strings.Contains(m[1], "..") {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	serveFile(w, r, s.Runtimes.RustgArchive(m[1]))
}

func (s *Server) tracyRuntime(w http.ResponseWriter, r *http.Request) {
	serveFile(w, r, s.Runtimes.TracyWriterArchive())
}

// serveFile streams a regular file with Range support.
func serveFile(w http.ResponseWriter, r *http.Request, path string) {
	f, err := os.Open(path)
	if err != nil {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	switch {
	case strings.HasSuffix(path, ".tar.gz"):
		w.Header().Set("Content-Type", "application/gzip")
	case strings.HasSuffix(path, ".zip"):
		w.Header().Set("Content-Type", "application/zip")
	}
	http.ServeContent(w, r, filepath.Base(path), fi.ModTime(), f)
}
