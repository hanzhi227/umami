// Railway keeps this small HTTP server running between analytics requests.
// The unmodified Next.js server handles all dynamic traffic, including writes.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httputil"
	"os"
	"os/exec"
	"os/signal"
	"sync"
	"syscall"
	"time"
)

type worker struct {
	mu     sync.Mutex
	cmd    *exec.Cmd
	done   chan struct{}
	active int
	idle   time.Duration
	timer  *time.Timer
	proxy  *httputil.ReverseProxy
	addr   string
}

// Hold the lock through startup so a burst shares one process. Requests stay
// attached to their original connections, with no retries or request queue.
func (w *worker) acquire() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.timer != nil {
		w.timer.Stop()
		w.timer = nil
	}
	if w.cmd != nil {
		select {
		case <-w.done:
			w.cmd = nil
		default:
			w.active++
			return nil
		}
	}
	cmd := exec.Command("node", "--optimize-for-size", "server.js")
	cmd.Env = append(os.Environ(), "HOSTNAME=127.0.0.1", "PORT="+w.addr)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Start(); err != nil {
		return err
	}
	done := make(chan struct{})
	w.cmd, w.done = cmd, done
	go func() {
		if err := cmd.Wait(); err != nil {
			log.Printf("Next exited: %v", err)
		}
		close(done)
	}()
	client := http.Client{Timeout: time.Second}
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case <-done:
			w.cmd = nil
			return errors.New("Next exited during startup")
		case <-time.After(30 * time.Millisecond):
		}
		resp, err := client.Get("http://127.0.0.1:" + w.addr + "/api/heartbeat")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == 200 {
				w.active++
				return nil
			}
		}
	}
	w.stopLocked()
	return errors.New("Next startup timed out")
}

func (w *worker) stopLocked() {
	if w.cmd == nil {
		return
	}
	w.proxy.Transport.(*http.Transport).CloseIdleConnections()
	w.cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-w.done:
	case <-time.After(5 * time.Second):
		w.cmd.Process.Kill()
		<-w.done
	}
	w.cmd = nil
}

func (w *worker) release() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.active--
	if w.active != 0 {
		return
	}
	// Check timer identity too. A previous callback may already be waiting on mu.
	var timer *time.Timer
	timer = time.AfterFunc(w.idle, func() {
		w.mu.Lock()
		defer w.mu.Unlock()
		if w.active == 0 && w.timer == timer {
			w.stopLocked()
			log.Print("Next idle, released memory")
		}
	})
	w.timer = timer
}

func (w *worker) ServeHTTP(rw http.ResponseWriter, r *http.Request) {
	if err := w.acquire(); err != nil {
		log.Print(err)
		http.Error(rw, "Service unavailable", 503)
		return
	}
	defer w.release()
	w.proxy.ServeHTTP(rw, r)
}

func newWorker(port string, idle time.Duration) *worker {
	transport := &http.Transport{IdleConnTimeout: 10 * time.Second, DisableCompression: true}
	return &worker{addr: port, idle: idle, proxy: &httputil.ReverseProxy{
		Transport: transport,
		Rewrite: func(p *httputil.ProxyRequest) {
			p.Out.URL.Scheme = "http"
			p.Out.URL.Host = "127.0.0.1:" + port
			// Preserve the Railway edge's host, scheme and original client addresses.
			for _, k := range []string{"Forwarded", "X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto"} {
				if values := p.In.Header.Values(k); len(values) > 0 {
					p.Out.Header[k] = values
				}
			}
		},
	}}
}

// Cache only fixed public assets, populated from the local server without
// any user-provided headers. Use Umami's own CSP, CORS and cache policy.
func publicHandler(w *worker) (http.Handler, error) {
	if err := w.acquire(); err != nil {
		return nil, err
	}
	defer w.release()
	assets := map[string]http.Handler{}
	for _, path := range []string{"/api/heartbeat", "/script.js", "/recorder.js"} {
		client := http.Client{Timeout: 10 * time.Second}
		res, err := client.Get("http://127.0.0.1:" + w.addr + path)
		if err != nil {
			return nil, err
		}
		data, err := io.ReadAll(res.Body)
		res.Body.Close()
		if err != nil || res.StatusCode != 200 || len(data) == 0 {
			return nil, fmt.Errorf("failed to load %s", path)
		}
		assets[path] = http.HandlerFunc(func(out http.ResponseWriter, r *http.Request) {
			for _, k := range []string{"Content-Type", "Content-Security-Policy", "Access-Control-Allow-Origin", "Cache-Control", "ETag", "Last-Modified", "X-Content-Type-Options"} {
				if v := res.Header.Get(k); v != "" {
					out.Header().Set(k, v)
				}
			}
			if path == "/api/heartbeat" {
				out.Header().Set("Cache-Control", "no-store")
			}
			out.Header().Set("Content-Length", fmt.Sprint(len(data)))
			if r.Method == "GET" {
				out.Write(data)
			}
		})
	}
	return http.HandlerFunc(func(out http.ResponseWriter, r *http.Request) {
		if h := assets[r.URL.EscapedPath()]; h != nil && (r.Method == "GET" || r.Method == "HEAD") {
			h.ServeHTTP(out, r)
			return
		}
		w.ServeHTTP(out, r)
	}), nil
}

func main() {
	port := os.Getenv("PORT")
	backend := "3101"
	if port == backend {
		backend = "3102"
	}
	w := newWorker(backend, 20*time.Second)
	handler, err := publicHandler(w)
	if err != nil {
		log.Fatal(err)
	}
	server := &http.Server{Addr: os.Getenv("GATEWAY_BIND") + ":" + port, Handler: handler, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 65 * time.Second}
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer cancel()
	go func() {
		if err := server.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
			log.Fatal(err)
		}
	}()
	<-ctx.Done()
	drain, finish := context.WithTimeout(context.Background(), 25*time.Second)
	defer finish()
	server.Shutdown(drain)
	w.mu.Lock()
	w.stopLocked()
	w.mu.Unlock()
}
