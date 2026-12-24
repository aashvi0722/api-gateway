package ai

import (
	"context"
	"errors"
	"net"

	"github.com/redis/go-redis/v9"
)

// brokenRedis is a client that can never connect.
func brokenRedis() *redis.Client {
	return redis.NewClient(&redis.Options{
		MaxRetries: -1,
		Dialer: func(context.Context, string, string) (net.Conn, error) {
			return nil, errors.New("redis is down")
		},
	})
}
