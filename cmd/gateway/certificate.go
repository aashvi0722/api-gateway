package main

import (
	"context"
	"crypto/tls"
	"fmt"
	"log/slog"
	"sync/atomic"

	"github.com/aashvi0722/api-gateway/internal/config"
	"github.com/aashvi0722/api-gateway/internal/reload"
)

// certificate can be replaced while the gateway runs, so renewals need no restart.
type certificate struct {
	current atomic.Pointer[tls.Certificate]
}

func loadCertificate(ctx context.Context, cfg config.TLS, log *slog.Logger) (*certificate, error) {
	c := &certificate{}
	load := func() error {
		pair, err := tls.LoadX509KeyPair(cfg.CertFile, cfg.KeyFile)
		if err != nil {
			return fmt.Errorf("load certificate: %w", err)
		}
		c.current.Store(&pair)
		return nil
	}
	watcher := reload.NewWatcher(cfg.CertFile, cfg.KeyFile)
	if err := load(); err != nil {
		return nil, err
	}
	go watcher.Run(ctx, reloadInterval, log, load)
	return c, nil
}

func (c *certificate) get(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	return c.current.Load(), nil
}
