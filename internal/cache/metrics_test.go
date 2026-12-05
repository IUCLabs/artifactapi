package cache

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/redis/go-redis/v9"

	"github.com/IUCLabs/artifactapi/internal/metrics"
)

func TestCountRedisErrorSkipsMissesAndCancels(t *testing.T) {
	cmd := redis.NewStatusCmd(context.Background(), "metricstest")
	counted := func() float64 { return testutil.ToFloat64(metrics.RedisErrors.WithLabelValues("metricstest")) }

	countRedisError(cmd, nil)
	countRedisError(cmd, redis.Nil)
	countRedisError(cmd, fmt.Errorf("read: %w", context.Canceled))
	if got := counted(); got != 0 {
		t.Fatalf("errors after nil, miss and cancel = %v, want 0", got)
	}
	countRedisError(cmd, context.DeadlineExceeded)
	countRedisError(cmd, errors.New("connection reset"))
	if got := counted(); got != 2 {
		t.Errorf("errors = %v, want 2", got)
	}
}
