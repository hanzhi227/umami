package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os/exec"
	"strings"
	"testing"
	"time"
)

func TestPublicAndDynamicRoutes(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, r *http.Request) {
		out.Header().Set("Access-Control-Allow-Origin", "*")
		out.Header().Set("Content-Security-Policy", "default-src 'self'")
		if r.Method == "GET" {
			io.WriteString(out, r.URL.Path)
			return
		}
		body, _ := io.ReadAll(r.Body)
		io.WriteString(out, strings.Join([]string{r.Host, r.Header.Get("X-Forwarded-For"), r.Header.Get("X-Forwarded-Proto"), r.URL.RequestURI(), string(body)}, "|"))
	}))
	defer backend.Close()
	u, _ := url.Parse(backend.URL)
	w := newWorker(u.Port(), time.Minute)
	// Stand in for the already running Next process.
	w.cmd = &exec.Cmd{}
	handler, err := publicHandler(w)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { w.mu.Lock(); defer w.mu.Unlock(); w.timer.Stop() }()
	timer := w.timer
	for _, path := range []string{"/api/heartbeat", "/script.js", "/recorder.js"} {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		if rec.Body.String() != path || rec.Header().Get("Content-Security-Policy") == "" || rec.Header().Get("Access-Control-Allow-Origin") != "*" || w.timer != timer {
			t.Fatalf("invalid cached response for %s", path)
		}
	}
	req := httptest.NewRequest("POST", "https://example.test/api/send?x=1", strings.NewReader("event"))
	req.Header.Set("X-Forwarded-For", "192.0.2.1")
	req.Header.Set("X-Forwarded-Proto", "https")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Body.String() != "example.test|192.0.2.1|https|/api/send?x=1|event" || w.active != 0 || w.timer == timer {
		t.Errorf("proxy response %q", rec.Body.String())
	}
}
