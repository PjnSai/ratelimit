// Package testredis starts the Redis container a test package shares. Only
// test code imports it.
package testredis

import (
	"context"
	"crypto/rand"
	"fmt"
	"log"
	"net/netip"
	"os"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	"github.com/redis/go-redis/v9"
	"github.com/testcontainers/testcontainers-go"
	tcredis "github.com/testcontainers/testcontainers-go/modules/redis"
)

// Image is pinned by digest, the same as docker-compose.yml
// (limiter's TestComposeUsesTheSameRedisImage checks the two match).
const Image = "redis:8-alpine@sha256:7c001f908c1ff6b7cb87fabf75dce17abea4de0f4a4a1e26d94a43a7c2a4ddb2"

// Start runs Redis with a new password each run and its port published on
// 127.0.0.1 only, so nothing else on the network can reach it while tests
// run. Testcontainers' ryuk helper holds a Docker connection and is pinned
// only by tag, so it's turned off (ADR-18) and the caller must call stop,
// which also closes the client. After an interrupted run, remove leftovers by
// hand (see HANDOFF).
func Start(ctx context.Context) (rdb *redis.Client, stop func(), err error) {
	if err := os.Setenv("TESTCONTAINERS_RYUK_DISABLED", "true"); err != nil {
		return nil, nil, fmt.Errorf("turning off ryuk: %w", err)
	}
	password := rand.Text()
	c, err := tcredis.Run(ctx, Image,
		testcontainers.WithCmdArgs("--requirepass", password),
		testcontainers.WithHostConfigModifier(func(hc *container.HostConfig) {
			hc.PortBindings = network.PortMap{
				network.MustParsePort("6379/tcp"): {{HostIP: netip.MustParseAddr("127.0.0.1")}},
			}
		}),
	)
	stopContainer := func() {
		if err := testcontainers.TerminateContainer(c); err != nil {
			log.Printf("stopping Redis: %v", err)
		}
	}
	if err != nil {
		stopContainer()
		return nil, nil, fmt.Errorf("starting Redis (is Docker running?): %w", err)
	}
	uri, err := c.ConnectionString(ctx)
	if err != nil {
		stopContainer()
		return nil, nil, fmt.Errorf("redis address: %w", err)
	}
	opt, err := redis.ParseURL(uri)
	if err != nil {
		stopContainer()
		return nil, nil, fmt.Errorf("redis address: %w", err)
	}
	opt.Password = password
	rdb = redis.NewClient(opt)
	return rdb, func() {
		_ = rdb.Close()
		stopContainer()
	}, nil
}
