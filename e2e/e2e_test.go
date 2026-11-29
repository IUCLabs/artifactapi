//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/testcontainers/testcontainers-go"
	tclog "github.com/testcontainers/testcontainers-go/log"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
	tcredis "github.com/testcontainers/testcontainers-go/modules/redis"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/IUCLabs/artifactapi/internal/config"
	"github.com/IUCLabs/artifactapi/internal/server"
)

var baseURL string

func TestMain(m *testing.M) {
	ctx := context.Background()
	tclog.SetDefault(tclog.NewNoopLogger())
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn})))

	pgContainer, err := tcpostgres.Run(ctx,
		img("library/postgres:17.12-alpine@sha256:f9cf3e1f0066f0eb0c48707d864f0ac5941e9ff454a072077d97a4d278d07d73"),
		tcpostgres.WithDatabase("artifacts"),
		tcpostgres.WithUsername("artifacts"),
		tcpostgres.WithPassword("artifacts123"),
		testcontainers.WithWaitStrategy(
			wait.ForListeningPort("5432/tcp").WithStartupTimeout(30*time.Second),
		),
	)
	if err != nil {
		setupFail("postgres", err)
	}
	defer pgContainer.Terminate(ctx)

	redisContainer, err := tcredis.Run(ctx,
		img("library/redis:7.4.12-alpine@sha256:7f7d30b7fdd09467bac58198a1f166dd69789d348d4fe859cccb20e0cf287fbe"),
		testcontainers.WithWaitStrategy(
			wait.ForListeningPort("6379/tcp").WithStartupTimeout(30*time.Second),
		),
	)
	if err != nil {
		setupFail("redis", err)
	}
	defer redisContainer.Terminate(ctx)

	minioContainer, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image:        img("pgsty/minio:RELEASE.2026-08-04T00-00-00Z@sha256:b6bfe7239bfc83fb90d31612d9704d86039dd714f7904b3f1ad68f211e602372"),
			ExposedPorts: []string{"9000/tcp"},
			Cmd:          []string{"server", "/data"},
			Env: map[string]string{
				"MINIO_ROOT_USER":     "minioadmin",
				"MINIO_ROOT_PASSWORD": "minioadmin",
			},
			WaitingFor: wait.ForHTTP("/minio/health/live").WithPort("9000/tcp").WithStartupTimeout(30 * time.Second),
		},
		Started: true,
	})
	if err != nil {
		setupFail("minio", err)
	}
	defer minioContainer.Terminate(ctx)

	pgHost, _ := pgContainer.Host(ctx)
	pgPort, _ := pgContainer.MappedPort(ctx, "5432/tcp")
	redisHost, _ := redisContainer.Host(ctx)
	redisPort, _ := redisContainer.MappedPort(ctx, "6379/tcp")
	minioHost, _ := minioContainer.Host(ctx)
	minioPort, _ := minioContainer.MappedPort(ctx, "9000/tcp")

	os.Setenv("DBHOST", pgHost)
	os.Setenv("DBPORT", pgPort.Port())
	os.Setenv("DBUSER", "artifacts")
	os.Setenv("DBPASS", "artifacts123")
	os.Setenv("DBNAME", "artifacts")
	os.Setenv("DBSSL", "disable")
	os.Setenv("REDIS_URL", fmt.Sprintf("redis://%s:%s", redisHost, redisPort.Port()))
	os.Setenv("MINIO_ENDPOINT", fmt.Sprintf("%s:%s", minioHost, minioPort.Port()))
	os.Setenv("MINIO_ACCESS_KEY", "minioadmin")
	os.Setenv("MINIO_SECRET_KEY", "minioadmin")
	os.Setenv("MINIO_BUCKET", "artifacts-test")
	os.Setenv("MINIO_SECURE", "false")
	os.Setenv("LISTEN_ADDR", ":0")
	os.Setenv("METRICS_ADDR", "127.0.0.1:0")

	cfg, err := config.Load()
	if err != nil {
		setupFail("config", err)
	}
	cfg.ListenAddr = "127.0.0.1:0"

	srv, err := server.New(cfg, "e2e-test")
	if err != nil {
		setupFail("server", err)
	}

	srvCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	addr := startServer(srvCtx, srv)
	baseURL = "http://" + addr
	if err := startTLSFront(baseURL); err != nil {
		setupFail("tls front", err)
	}

	code := m.Run()
	cancel()
	os.Exit(code)
}

func startServer(ctx context.Context, srv *server.Server) string {
	ln, err := findListener()
	if err != nil {
		setupFail("listener", err)
	}
	_, serverPort, _ = net.SplitHostPort(ln.Addr().String())
	addr := "127.0.0.1:" + serverPort

	go srv.RunOnListener(ctx, ln)

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		resp, err := http.Get("http://" + addr + "/health")
		if err == nil && resp.StatusCode == 200 {
			resp.Body.Close()
			return addr
		}
		if resp != nil {
			resp.Body.Close()
		}
		time.Sleep(50 * time.Millisecond)
	}
	setupFail("server", fmt.Errorf("did not start in time at %s", addr))
	return ""
}

func setupFail(step string, err error) {
	fmt.Fprintf(os.Stderr, "e2e setup: %s: %v\n", step, err)
	os.Exit(1)
}
