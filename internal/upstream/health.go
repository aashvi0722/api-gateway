package upstream

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"
)

// failuresUntilDown keeps one lost packet from removing a backend.
const failuresUntilDown = 2

// CheckHealth keeps testing every backend until ctx is cancelled. It returns at
// once if the route has no health check.
func (p *Pool) CheckHealth(ctx context.Context) {
	if p.check.Path == "" {
		return
	}
	client := &http.Client{
		Transport: newTransport(p.check.Timeout),
		Timeout:   p.check.Timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse // A redirect is not a healthy answer.
		},
	}
	for _, b := range p.backends {
		go p.watch(ctx, client, b)
	}
}

func (p *Pool) watch(ctx context.Context, client *http.Client, b *backend) {
	ticker := time.NewTicker(p.check.Interval)
	defer ticker.Stop()
	// At startup nothing is known yet, so the first failure is enough.
	failures := failuresUntilDown - 1
	for {
		err := probe(ctx, client, b.url, p.check.Path)
		if ctx.Err() != nil {
			return
		}
		if err == nil {
			failures = 0
			if b.healthy.CompareAndSwap(false, true) {
				p.log.Info("backend is healthy again", "backend", b.name)
			}
		} else if failures++; failures >= failuresUntilDown && b.healthy.CompareAndSwap(true, false) {
			p.log.Warn("backend is unhealthy", "backend", b.name, "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func probe(ctx context.Context, client *http.Client, target *url.URL, path string) error {
	u := url.URL{Scheme: target.Scheme, Host: target.Host, Path: path}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "api-gateway-health-check")
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.CopyN(io.Discard, resp.Body, 4096) // Lets the connection be reused.
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("status %d", resp.StatusCode)
	}
	return nil
}
