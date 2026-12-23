package main

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestShutdownWaitsForActiveRequests(t *testing.T) {
	entered := make(chan struct{})
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(entered)
		time.Sleep(200 * time.Millisecond)
		_, _ = io.WriteString(w, "finished")
	}))
	defer backend.Close()

	path := filepath.Join(t.TempDir(), "gateway.yaml")
	content := "routes: [{prefix: /api, target: '" + backend.URL + "', public: true}]"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	addr := freeAddress(t)
	getenv := func(name string) string {
		if name == "GATEWAY_LISTEN" {
			return addr
		}
		return ""
	}

	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	exited := make(chan error, 1)
	go func() { exited <- run(ctx, []string{"-config", path}, getenv, io.Discard, io.Discard) }()
	waitUntilHealthy(t, path, getenv)

	body := make(chan string, 1)
	go func() {
		resp, err := http.Get("http://" + addr + "/api")
		if err != nil {
			body <- err.Error()
			return
		}
		defer resp.Body.Close()
		data, _ := io.ReadAll(resp.Body)
		body <- string(data)
	}()
	<-entered
	stop()
	if got := <-body; got != "finished" {
		t.Errorf("active request got %q", got)
	}
	if err := <-exited; err != nil {
		t.Errorf("run: %v", err)
	}
}

func freeAddress(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().String()
}

func waitUntilHealthy(t *testing.T, path string, getenv func(string) string) {
	t.Helper()
	for range 100 {
		if run(context.Background(), []string{"-config", path, "-healthcheck"}, getenv, io.Discard, io.Discard) == nil {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("the gateway did not start")
}
