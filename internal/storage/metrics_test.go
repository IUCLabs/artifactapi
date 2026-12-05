package storage

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/IUCLabs/artifactapi/internal/metrics"
)

func TestObserveSkipsMissesAndCancels(t *testing.T) {
	const op = "metricstest"
	counted := func() float64 { return testutil.ToFloat64(metrics.S3Errors.WithLabelValues(op)) }
	for _, err := range []error{
		nil,
		minio.ErrorResponse{Code: "NoSuchKey"},
		fmt.Errorf("get: %w", context.Canceled),
	} {
		observe(op, time.Now(), &err)
	}
	if got := counted(); got != 0 {
		t.Fatalf("errors after success, miss and cancel = %v, want 0", got)
	}
	for _, err := range []error{context.DeadlineExceeded, errors.New("connection refused")} {
		observe(op, time.Now(), &err)
	}
	if got := counted(); got != 2 {
		t.Errorf("errors = %v, want 2", got)
	}
}
