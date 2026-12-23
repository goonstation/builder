package api

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"goonstation-builder/internal/build"
	"goonstation-builder/internal/events"
	"goonstation-builder/internal/manager"
)

const token = "0123456789abcdef0123456789abcdef"

func specJSON(id int, server string) string {
	return `{
		"buildId": ` + itoa(id) + `,
		"serverId": "` + server + `",
		"repo": "goonstation/goonstation",
		"branch": "master",
		"byond": {"major": 516, "minor": 1667},
		"rustgVersion": "3.4.0",
		"cdn": {"version": 1, "baseUrl": "https://cdn.example", "preloadRscUrl": "http://cdn.example/rsc.zip"},
		"testMerges": [],
		"config": {"secrets": ""}
	}`
}

func itoa(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}

type harness struct {
	srv     *httptest.Server
	release chan struct{}
	dataDir string
}

// newHarness runs the API against a fake executor that logs, writes a game
// artifact and waits for release (or cancellation).
func newHarness(t *testing.T) *harness {
	t.Helper()
	h := &harness{release: make(chan struct{}), dataDir: t.TempDir()}
	exec := func(ctx context.Context, b *manager.Build, em build.Emitter) events.Event {
		em.Log("Compiling", "Compilation")
		em.Commit("abc123")
		select {
		case <-ctx.Done():
			return events.Event{Status: events.StatusCancelled}
		case <-h.release:
		}
		_ = os.WriteFile(filepath.Join(b.Dir, build.ArtifactGame), []byte("game-bytes"), 0o600)
		return events.Event{Status: events.StatusSucceeded, Artifacts: []events.Artifact{{Name: build.ArtifactGame, Size: 10}}}
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	m := manager.New(h.dataDir, 2, 3, exec, logger)
	s := &Server{
		Token:     token,
		Version:   "test",
		Manager:   m,
		Runtimes:  &build.Runtimes{Dir: filepath.Join(h.dataDir, "runtimes")},
		Logger:    logger,
		Heartbeat: 50 * time.Millisecond,
	}
	h.srv = httptest.NewServer(s.Handler())
	t.Cleanup(func() {
		select {
		case <-h.release:
		default:
			close(h.release)
		}
		h.srv.Close()
	})
	return h
}

func (h *harness) do(t *testing.T, method, path, body string, auth bool) *http.Response {
	t.Helper()
	req, err := http.NewRequest(method, h.srv.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if auth {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

func readEvents(t *testing.T, resp *http.Response) []events.Event {
	t.Helper()
	var out []events.Event
	sc := bufio.NewScanner(resp.Body)
	for sc.Scan() {
		var e events.Event
		if err := json.Unmarshal(sc.Bytes(), &e); err != nil {
			t.Fatalf("bad event line %q: %v", sc.Text(), err)
		}
		out = append(out, e)
	}
	return out
}

func TestAuthRequired(t *testing.T) {
	h := newHarness(t)
	if resp := h.do(t, "GET", "/v1/health", "", false); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", resp.StatusCode)
	}
	if resp := h.do(t, "GET", "/livez", "", false); resp.StatusCode != http.StatusOK {
		t.Fatalf("livez status = %d", resp.StatusCode)
	}
	resp := h.do(t, "GET", "/v1/health", "", true)
	var body map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&body)
	if resp.StatusCode != http.StatusOK || body["apiVersion"] != float64(APIVersion) {
		t.Fatalf("health = %d %v", resp.StatusCode, body)
	}
}

func TestStartBuildValidation(t *testing.T) {
	h := newHarness(t)
	if resp := h.do(t, "POST", "/v1/builds", "{", true); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("bad JSON status = %d", resp.StatusCode)
	}
	if resp := h.do(t, "POST", "/v1/builds", `{"buildId": 1, "unknown": true}`, true); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("unknown field status = %d", resp.StatusCode)
	}
	bad := strings.Replace(specJSON(1, "main1"), `"master"`, `"--evil"`, 1)
	if resp := h.do(t, "POST", "/v1/builds", bad, true); resp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("invalid spec status = %d", resp.StatusCode)
	}
}

func TestBuildLifecycle(t *testing.T) {
	h := newHarness(t)

	resp := h.do(t, "POST", "/v1/builds", specJSON(42, "main1"), true)
	if resp.StatusCode != http.StatusAccepted || resp.Header.Get("Location") != "/v1/builds/42" {
		t.Fatalf("start status = %d location=%q", resp.StatusCode, resp.Header.Get("Location"))
	}
	if resp := h.do(t, "POST", "/v1/builds", specJSON(43, "main1"), true); resp.StatusCode != http.StatusConflict {
		t.Fatalf("concurrent build status = %d, want 409", resp.StatusCode)
	}
	if resp := h.do(t, "GET", "/v1/builds/42/artifacts/game.tar.gz", "", true); resp.StatusCode != http.StatusConflict {
		t.Fatalf("artifact before success status = %d, want 409", resp.StatusCode)
	}

	// Follow the stream; release the build once streaming has started.
	stream := h.do(t, "GET", "/v1/builds/42/events", "", true)
	if ct := stream.Header.Get("Content-Type"); ct != "application/x-ndjson" {
		t.Fatalf("content type = %q", ct)
	}
	time.AfterFunc(200*time.Millisecond, func() { close(h.release) })
	evs := readEvents(t, stream)

	var types []string
	heartbeats := 0
	for _, e := range evs {
		if e.Type == events.TypeHeartbeat {
			heartbeats++
			continue
		}
		types = append(types, e.Type)
	}
	if got := strings.Join(types, ","); got != "log,commit,result" {
		t.Fatalf("event types = %s", got)
	}
	if heartbeats == 0 {
		t.Fatal("no heartbeats while idle")
	}
	last := evs[len(evs)-1]
	if last.Status != events.StatusSucceeded || last.Seq != 3 {
		t.Fatalf("result = %+v", last)
	}

	// Resume from a sequence number.
	resumed := readEvents(t, h.do(t, "GET", "/v1/builds/42/events?after=2", "", true))
	if len(resumed) != 1 || resumed[0].Type != events.TypeResult {
		t.Fatalf("resumed events = %+v", resumed)
	}

	art := h.do(t, "GET", "/v1/builds/42/artifacts/game.tar.gz", "", true)
	body, _ := io.ReadAll(art.Body)
	if art.StatusCode != http.StatusOK || string(body) != "game-bytes" || art.Header.Get("Content-Type") != "application/gzip" {
		t.Fatalf("artifact = %d %q %q", art.StatusCode, body, art.Header.Get("Content-Type"))
	}
	if resp := h.do(t, "GET", "/v1/builds/42/artifacts/..%2fevents.ndjson", "", true); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("traversal artifact status = %d", resp.StatusCode)
	}

	if resp := h.do(t, "DELETE", "/v1/builds/42", "", true); resp.StatusCode != http.StatusConflict {
		t.Fatalf("cancel finished status = %d", resp.StatusCode)
	}
	if resp := h.do(t, "GET", "/v1/builds/999/events", "", true); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown build status = %d", resp.StatusCode)
	}
}

func TestCancelEndsStream(t *testing.T) {
	h := newHarness(t)
	if resp := h.do(t, "POST", "/v1/builds", specJSON(7, "main2"), true); resp.StatusCode != http.StatusAccepted {
		t.Fatalf("start status = %d", resp.StatusCode)
	}
	stream := h.do(t, "GET", "/v1/builds/7/events", "", true)
	time.AfterFunc(100*time.Millisecond, func() {
		req, _ := http.NewRequest("DELETE", h.srv.URL+"/v1/builds/7", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		if resp, err := http.DefaultClient.Do(req); err == nil {
			resp.Body.Close()
		}
	})
	evs := readEvents(t, stream)
	last := evs[len(evs)-1]
	if last.Type != events.TypeResult || last.Status != events.StatusCancelled {
		t.Fatalf("last event = %+v", last)
	}
}

func TestRuntimeDownloads(t *testing.T) {
	h := newHarness(t)
	dir := filepath.Join(h.dataDir, "runtimes", "rustg")
	_ = os.MkdirAll(dir, 0o750)
	_ = os.WriteFile(filepath.Join(dir, "3.4.0.zip"), []byte("zip"), 0o600)

	resp := h.do(t, "GET", "/v1/runtimes/rustg/3.4.0.zip", "", true)
	if body, _ := io.ReadAll(resp.Body); resp.StatusCode != http.StatusOK || string(body) != "zip" {
		t.Fatalf("rustg = %d %q", resp.StatusCode, body)
	}
	for _, path := range []string{
		"/v1/runtimes/rustg/missing.zip",
		"/v1/runtimes/rustg/..%2f..%2fetc.zip",
		"/v1/runtimes/byond/516.1667.tar.gz",
		"/v1/runtimes/byond/latest.tar.gz",
	} {
		if resp := h.do(t, "GET", path, "", true); resp.StatusCode != http.StatusNotFound {
			t.Errorf("%s status = %d, want 404", path, resp.StatusCode)
		}
	}
}

func TestCDNUploadNeedsObjectStorage(t *testing.T) {
	h := newHarness(t)
	resp := h.do(t, "GET", "/v1/health", "", true)
	var body map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&body)
	if body["cdnUpload"] != false {
		t.Fatalf("health cdnUpload = %v", body["cdnUpload"])
	}

	spec := strings.Replace(specJSON(9, "main1"),
		`"preloadRscUrl": "http://cdn.example/rsc.zip"}`,
		`"preloadRscUrl": "http://cdn.example/rsc/main1/9.zip", "upload": {"assetsPrefix": "main1/", "rscKey": "rsc/main1/9.zip"}}`, 1)
	resp = h.do(t, "POST", "/v1/builds", spec, true)
	if resp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("upload without storage status = %d, want 422", resp.StatusCode)
	}
	var errBody map[string]string
	_ = json.NewDecoder(resp.Body).Decode(&errBody)
	if !strings.Contains(errBody["error"], "object storage is not configured") {
		t.Fatalf("error = %q", errBody["error"])
	}
}

func TestDrainWaitsForFollowUpDownloads(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := &Server{Manager: manager.New(t.TempDir(), 1, 1, nil, slog.Default())}
		transfer := s.trackTransfer(func(http.ResponseWriter, *http.Request) { time.Sleep(6 * time.Second) })
		go transfer(nil, nil)
		synctest.Wait()
		start := time.Now()
		go func() {
			time.Sleep(9 * time.Second)
			transfer(nil, nil)
		}()
		if err := s.Drain(t.Context()); err != nil {
			t.Fatal(err)
		}
		if elapsed := time.Since(start); elapsed != 20*time.Second {
			t.Fatalf("drained after %s, want 20s", elapsed)
		}
	})
}
