package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"

	"github.com/IUCLabs/artifactapi/internal/api/requrl"
	tfregistry "github.com/IUCLabs/artifactapi/internal/api/terraform"
	v1 "github.com/IUCLabs/artifactapi/internal/api/v1"
	v2 "github.com/IUCLabs/artifactapi/internal/api/v2"
	"github.com/IUCLabs/artifactapi/internal/auth"
	"github.com/IUCLabs/artifactapi/internal/cache"
	"github.com/IUCLabs/artifactapi/internal/config"
	"github.com/IUCLabs/artifactapi/internal/database"
	"github.com/IUCLabs/artifactapi/internal/gc"
	"github.com/IUCLabs/artifactapi/internal/githubauth"
	"github.com/IUCLabs/artifactapi/internal/keycrypt"
	"github.com/IUCLabs/artifactapi/internal/metrics"
	_ "github.com/IUCLabs/artifactapi/internal/provider/all"
	"github.com/IUCLabs/artifactapi/internal/provider/alpine"
	"github.com/IUCLabs/artifactapi/internal/provider/deb"
	"github.com/IUCLabs/artifactapi/internal/provider/rpm"
	"github.com/IUCLabs/artifactapi/internal/proxy"
	"github.com/IUCLabs/artifactapi/internal/storage"
	"github.com/IUCLabs/artifactapi/internal/tfsign"
	"github.com/IUCLabs/artifactapi/internal/virtual"
	"github.com/IUCLabs/artifactapi/pkg/models"
)

type Server struct {
	cfg          *config.Config
	version      string
	router       chi.Router
	db           *database.DB
	cache        *cache.Redis
	store        *storage.S3
	engine       *proxy.Engine
	virtEngine   *virtual.Engine
	localHandler *v2.LocalHandler
	tfRegistry   *tfregistry.Handler
	gc           *gc.Collector
	syncer       *rpm.Syncer
	rpmLocal     *rpm.LocalRepodata
	helmIndex    *virtual.HelmIndex
	rpmVirtual   *virtual.RPMRepodata
	debSyncer    *deb.Syncer
	alpineSyncer *alpine.Syncer
	vaultHealth  *keycrypt.Health
	storage      storageSource
	drain        *drainState
	closeBy      time.Time
}

func New(cfg *config.Config, version string) (*Server, error) {
	db, err := database.New(cfg.DatabaseDSN())
	if err != nil {
		return nil, fmt.Errorf("database: %w", err)
	}

	redis, err := cache.NewRedis(cfg.RedisURL)
	if err != nil {
		return nil, fmt.Errorf("redis: %w", err)
	}

	s3, err := storage.NewS3(cfg.S3Endpoint, cfg.S3AccessKey, cfg.S3SecretKey, cfg.S3Bucket, cfg.S3Secure, cfg.S3Region)
	if err != nil {
		return nil, fmt.Errorf("s3: %w", err)
	}

	// Install the process-wide GitHub credential before any provider makes an
	// outbound call. A misconfiguration (e.g. App id without a private key) fails
	// closed here rather than silently falling back to anonymous. No credential
	// configured is fine — requests stay anonymous.
	ghCred, err := githubauth.New(githubauth.Options{
		Token:          cfg.GitHubToken,
		AppID:          cfg.GitHubAppID,
		InstallationID: cfg.GitHubAppInstallationID,
		PrivateKeyPEM:  cfg.GitHubAppPrivateKey,
		PrivateKeyPath: cfg.GitHubAppPrivateKeyPath,
	})
	if err != nil {
		return nil, fmt.Errorf("github auth: %w", err)
	}
	githubauth.SetServer(ghCred)
	apps, keys, err := loadGitHubApps(db, cfg)
	if err != nil {
		return nil, err
	}
	githubauth.SetApps(apps)
	if ghCred != nil {
		slog.Info("github machine credential configured")
	}

	engine := proxy.NewEngine(db, redis, s3)
	if vc := cfg.Vault; vc.HasAuth() {
		if kv, err := keycrypt.NewKV(vc); err != nil {
			slog.Warn("vault kv disabled: remotes with vault_credentials_path will fail", "error", err)
		} else {
			engine.SetSecretReader(kv)
		}
	}
	localHandler := v2.NewLocalHandler(db, s3)
	virtEngine := virtual.NewEngine(db, engine)
	collector := gc.New(db, s3, 1*time.Hour)
	repodataBlobs := rpm.NewS3RepodataBlobs(s3, db)
	syncer := rpm.NewSyncer(db, rpm.SyncConfig{
		RatePerSec:   cfg.GitHubSyncRatePerSec,
		Burst:        cfg.GitHubSyncBurst,
		Workers:      cfg.GitHubSyncWorkers,
		PollInterval: time.Duration(cfg.GitHubSyncPollInterval) * time.Second,
		Evictor:      engine,
		Repodata:     repodataBlobs,
	})
	localRepodata := rpm.NewLocalRepodata(db, repodataBlobs)
	helmIndex := virtEngine.EnableHelmIndex(db, repodataBlobs, rpm.LeaseOwner())
	virtualRepodata := virtual.NewRPMRepodata(virtEngine, db, repodataBlobs)
	debSyncer := deb.NewSyncer(db, deb.SyncConfig{
		RatePerSec:   cfg.GitHubSyncRatePerSec,
		Burst:        cfg.GitHubSyncBurst,
		Workers:      cfg.GitHubSyncWorkers,
		PollInterval: time.Duration(cfg.GitHubSyncPollInterval) * time.Second,
		Evictor:      engine,
	})
	alpineSyncer := alpine.NewSyncer(db, alpine.SyncConfig{
		RatePerSec:   cfg.GitHubSyncRatePerSec,
		Burst:        cfg.GitHubSyncBurst,
		Workers:      cfg.GitHubSyncWorkers,
		PollInterval: time.Duration(cfg.GitHubSyncPollInterval) * time.Second,
		Evictor:      engine,
	})

	// The terraform registry signs with a GPG key. A configured file wins (BYO
	// key); otherwise artifactapi generates one on first start and persists it in
	// the database so every replica shares it. A failure here must not take the
	// server down — the registry just stays disabled.
	var signer *tfsign.Signer
	if cfg.TFSigningKeyPath != "" {
		signer, err = tfsign.Load(cfg.TFSigningKeyPath, cfg.TFSigningKeyPassphrase)
	} else {
		signer, err = tfsign.LoadOrCreate(context.Background(), db, "terraform-provider")
	}
	if err != nil {
		slog.Warn("terraform provider registry disabled", "error", err)
		signer = nil
	}
	tfRegistry := tfregistry.NewHandler(db, signer, cfg.TFProviderProtocols)
	if tfRegistry.Enabled() {
		slog.Info("terraform provider registry enabled", "key_id", signer.KeyID())
	}

	s := &Server{
		cfg:          cfg,
		version:      version,
		db:           db,
		cache:        redis,
		store:        s3,
		engine:       engine,
		virtEngine:   virtEngine,
		localHandler: localHandler,
		tfRegistry:   tfRegistry,
		gc:           collector,
		syncer:       syncer,
		rpmLocal:     localRepodata,
		helmIndex:    helmIndex,
		rpmVirtual:   virtualRepodata,
		debSyncer:    debSyncer,
		alpineSyncer: alpineSyncer,
		storage:      db.NewStorageLeader(),
		drain:        &drainState{},
	}

	if h := keycrypt.NewHealth(keys, vaultHealthOptions(cfg), keycrypt.DefaultHealthTimeout); h != nil {
		s.vaultHealth = h.WithSettings(db.GetSettings)
	}

	s.router = s.routes()
	return s, nil
}

// loadGitHubApps installs the key cipher, decrypts (and, when encryption is
// on, seals legacy) GitHub App keys, and primes the credential cache.
func loadGitHubApps(db *database.DB, cfg *config.Config) (*githubauth.Apps, keycrypt.Cipher, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	keys, err := keycrypt.New(ctx, cfg.GitHubAppKeyEncryption)
	if err != nil {
		return nil, nil, fmt.Errorf("github app key encryption: %w", err)
	}
	db.SetKeyCipher(keys)
	stored, err := db.LoadGitHubApps(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("github app keys: %w", err)
	}
	apps := githubauth.NewApps(db, cfg.GitHubAppAPIHosts)
	apps.Prime(stored)
	for i := range stored {
		stored[i].PrivateKey = ""
	}
	slog.Info("github app keys loaded", "apps", len(stored), "encryption", keys.Mode())
	return apps, keys, nil
}

func (s *Server) routes() chi.Router {
	r := chi.NewRouter()

	r.Use(s.drain.closeWhenDraining)
	r.Use(middleware.RequestID)
	r.Use(metrics.Middleware)
	// The ingress appends the peer it saw to X-Forwarded-For; entries left of it are client-supplied.
	r.Use(middleware.ClientIPFromXFFTrustedProxies(1))
	r.Use(NewStructuredLogger())
	r.Use(middleware.Recoverer)

	r.Use(cors)

	r.Get("/health", s.handleHealth)
	r.Get("/ready", s.drain.handleReady)
	r.Get("/", s.handleRoot)
	r.Get("/version", s.handleVersion)

	// Terraform provider registry: service discovery at the well-known path,
	// providers.v1 protocol under /terraform/v1/providers.
	r.Get("/.well-known/terraform.json", s.tfRegistry.ServiceDiscovery)
	r.Mount(tfregistry.MountPath, s.tfRegistry.Routes())

	proxyHandler := v1.NewProxyHandler(s.engine, s.virtEngine, s.db, s.store, s.localHandler)
	s.virtEngine.NPMLocal = proxyHandler.LocalNPMPackument
	s.virtEngine.GemsLocal = proxyHandler.LocalGemsIndex
	s.virtEngine.AnsibleLocal = proxyHandler.LocalAnsible
	writeAuth := auth.NewBearerOIDC(s.cfg.OIDCIssuer, s.cfg.OIDCAudiences)
	uploadAuth := passthrough
	dockerV2 := http.Handler(proxyHandler.DockerV2Routes())
	if s.cfg.AuthUploads {
		uploadAuth = writeAuth.RequireWrites
		dockerV2 = writeAuth.RequireRegistryWrites(dockerV2, func(r *http.Request) string {
			return requrl.Scheme(r) + "://" + r.Host + "/v2/token"
		})
	}
	r.Mount("/api/v1", uploadAuth(proxyHandler.Routes()))
	r.Mount("/v2", dockerV2)

	remotesHandler := v2.NewRemotesHandler(s.db, s.cache, map[models.PackageType]v2.Primer{
		models.PackageGitHubRPM:    s.syncer,
		models.PackageGitHubDeb:    s.debSyncer,
		models.PackageGitHubAlpine: s.alpineSyncer,
	})
	virtualsHandler := v2.NewVirtualsHandler(s.db)
	if s.helmIndex != nil {
		virtualsHandler.WakeIndex = s.helmIndex.Wake
	}
	healthHandler := v2.NewHealthHandler(s.db, s.cache, s.store)
	if s.vaultHealth != nil {
		healthHandler.WithVault(s.vaultHealth)
	}
	statsHandler := v2.NewStatsHandler(s.db)
	eventsHandler := v2.NewEventsHandler()
	probeHandler := v2.NewProbeHandler(s.engine, s.db)
	settingsHandler := v2.NewSettingsHandler(s.db, s.probeConfig().Settings().Overlay(vaultHealthOptions(s.cfg).Settings()))

	r.Route("/api/v2", func(r chi.Router) {
		r.Mount("/remotes", writeAuth.RequireWrites(remotesHandler.Routes()))
		r.Mount("/virtuals", writeAuth.RequireWrites(virtualsHandler.Routes()))
		r.Mount("/settings", writeAuth.RequireWrites(settingsHandler.Routes()))
		githubApps := v2.NewGitHubAppsHandler(s.db, s.cfg.GitHubAppAPIHosts).
			WithManifest(v2.NewGitHubAppManifestHandler(s.db, s.cache, s.cfg.GitHubAppAPIHosts, nil))
		r.Mount("/github-apps", writeAuth.RequireWrites(githubApps.Routes()))
		r.Mount("/health", healthHandler.Routes())
		r.Mount("/stats", statsHandler.Routes())
		r.Mount("/events", eventsHandler.Routes())
		r.Mount("/probe", probeHandler.Routes())

		r.With(uploadAuth).Route("/remotes/{name}/objects", func(r chi.Router) {
			objHandler := v2.NewObjectsHandler(s.db)
			r.Get("/", objHandler.Routes(s.engine).ServeHTTP)
			r.Delete("/*", objHandler.Routes(s.engine).ServeHTTP)
		})

		r.With(uploadAuth).Route("/locals/{name}/objects", func(r chi.Router) {
			objHandler := v2.NewObjectsHandler(s.db)
			r.Get("/", objHandler.LocalRoutes().ServeHTTP)
			r.Delete("/*", objHandler.LocalRoutes().ServeHTTP)
		})

		r.With(uploadAuth).Route("/remotes/{name}/files", func(r chi.Router) {
			r.Put("/*", s.localHandler.Routes().ServeHTTP)
			r.Get("/*", s.localHandler.Routes().ServeHTTP)
			r.Delete("/*", s.localHandler.Routes().ServeHTTP)
		})
	})

	return r
}

func passthrough(h http.Handler) http.Handler { return h }

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = fmt.Fprint(w, `{"status":"ok"}`)
}

// handleRoot sends browsers landing on the bare domain to the web UI, which is
// served under /ui. The service identity that used to live here is at /version.
func (s *Server) handleRoot(w http.ResponseWriter, r *http.Request) {
	http.Redirect(w, r, "/ui/", http.StatusFound)
}

func (s *Server) handleVersion(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = fmt.Fprintf(w, `{"name":"artifactapi","version":"%s"}`, s.version)
}

func (s *Server) newHTTPServer() *http.Server {
	return &http.Server{
		Addr:         s.cfg.ListenAddr,
		Handler:      s.router,
		ReadTimeout:  30 * time.Second,
		WriteTimeout: 300 * time.Second,
		IdleTimeout:  120 * time.Second,
	}
}

// Run listens on cfg.ListenAddr and serves until ctx ends, then drains (see RunOnListener).
func (s *Server) Run(ctx context.Context) error {
	ln, err := net.Listen("tcp", s.cfg.ListenAddr)
	if err != nil {
		return err
	}
	return s.RunOnListener(ctx, ln)
}

// RunOnListener serves on ln until ctx ends, then fails readiness, drains for
// ShutdownDrainDelay, waits up to ShutdownTimeout for in-flight requests, and
// only then stops the metrics listener and background workers.
func (s *Server) RunOnListener(ctx context.Context, ln net.Listener) error {
	bgCtx, stopBackground := context.WithCancel(context.WithoutCancel(ctx))
	defer stopBackground()
	wait, err := s.startBackground(bgCtx)
	if err != nil {
		_ = ln.Close()
		return err
	}

	slog.Info("starting server", "addr", ln.Addr().String())
	err = serveUntilDrained(ctx, s.newHTTPServer(), ln, s.drain, s.cfg.ShutdownDrainDelay, s.cfg.ShutdownTimeout)
	slog.Info("shutdown: stopping background workers")
	stopBackground()
	s.closeBy = time.Now().Add(postShutdownBudget)
	if !runBefore(s.closeBy, wait) {
		slog.Warn("shutdown: background workers still running, giving up", "budget", postShutdownBudget)
		return err
	}
	slog.Info("shutdown: background workers stopped")
	return err
}

// Close releases the database pool and Redis client; call it after Run returns.
// It shares Run's post-shutdown budget, so it may return before they are closed.
func (s *Server) Close() {
	by := s.closeBy
	if by.IsZero() {
		by = time.Now().Add(postShutdownBudget)
	}
	if !runBefore(by, func() {
		s.db.Close()
		if err := s.cache.Close(); err != nil {
			slog.Warn("closing redis", "error", err)
		}
	}) {
		slog.Warn("shutdown: connections still closing, giving up", "budget", postShutdownBudget)
		return
	}
	slog.Info("shutdown: connections closed")
}

// startBackground starts the metrics listener and background loops; the
// returned func waits for all of them to stop.
func (s *Server) startBackground(ctx context.Context) (func(), error) {
	if err := metrics.RegisterPool(s.db.Pool.Stat); err != nil {
		return nil, fmt.Errorf("db pool collector: %w", err)
	}
	var wg sync.WaitGroup
	if s.cfg.MetricsAddr != "" {
		ln, err := net.Listen("tcp", s.cfg.MetricsAddr)
		if err != nil {
			return nil, fmt.Errorf("metrics listener: %w", err)
		}
		slog.Info("starting metrics server", "addr", ln.Addr().String())
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := metrics.Serve(ctx, ln); err != nil {
				slog.Error("metrics server failed", "error", err)
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		runMetricsRefresh(ctx, s.storage, s.refreshMetrics)
	}()
	startLoops(ctx, &wg, s.builders()...)
	startLoops(ctx, &wg, s.gc.Run, s.syncer.Run, s.debSyncer.Run, s.alpineSyncer.Run, func(ctx context.Context) {
		proxy.RunStoreProbe(ctx, s.probeConfig(), s.db.GetSettings, s.store.Probe, s.cache)
	})
	return wg.Wait, nil
}

// builders are the repodata and index loops; each blocks until ctx ends.
func (s *Server) builders() []func(context.Context) {
	return []func(context.Context){s.rpmLocal.Run, s.helmIndex.Run, s.rpmVirtual.Run}
}

// startLoops runs each loop in its own goroutine tracked by wg.
func startLoops(ctx context.Context, wg *sync.WaitGroup, loops ...func(context.Context)) {
	for _, run := range loops {
		wg.Add(1)
		go func() {
			defer wg.Done()
			run(ctx)
		}()
	}
}

const metricsRefreshInterval = 15 * time.Minute

func runMetricsRefresh(ctx context.Context, storage storageSource, refresh func(context.Context) error) {
	metrics.RunRefresh(ctx, metricsRefreshInterval, metricsRefreshInterval/10, refresh)
	storage.Release(ctx)
}

// refreshMetrics reloads per-remote storage gauges and drops series and
// upstream clients of remotes, and series of GitHub Apps, that are no longer
// configured.
func (s *Server) refreshMetrics(ctx context.Context) error {
	return errors.Join(s.forgetDeleted(ctx), s.refreshStorage(ctx))
}

func (s *Server) forgetDeleted(ctx context.Context) error {
	known := metrics.KnownRemotes()
	knownApps := metrics.KnownGitHubApps()
	remotes, err := s.db.ListRemotes(ctx)
	if err != nil {
		return err
	}
	virtuals, err := s.db.ListVirtuals(ctx)
	if err != nil {
		return err
	}
	configured := make(map[string]bool, len(remotes)+len(virtuals))
	for _, r := range remotes {
		configured[r.Name] = true
	}
	proxy.PruneRemoteClients(configured)
	for _, v := range virtuals {
		configured[v.Name] = true
	}
	for _, name := range known {
		if !configured[name] {
			metrics.ForgetRemote(name)
		}
	}
	return s.forgetDeletedApps(ctx, knownApps)
}

type storageSource interface {
	RemoteStorage(context.Context) ([]database.RemoteStorageRow, bool, error)
	Release(context.Context)
}

// refreshStorage exports the storage gauges only on the replica holding the
// storage lock; the others clear theirs so the series exist exactly once.
func (s *Server) refreshStorage(ctx context.Context) error {
	rows, leader, err := s.storage.RemoteStorage(ctx)
	if err != nil || !leader {
		metrics.SetStorage(nil)
		return err
	}
	metrics.SetStorage(storageMetrics(rows))
	return nil
}

func (s *Server) forgetDeletedApps(ctx context.Context, known []string) error {
	apps, err := s.db.ListGitHubApps(ctx)
	if err != nil {
		return err
	}
	stored := make(map[string]bool, len(apps))
	for _, a := range apps {
		stored[a.Name] = true
	}
	for _, name := range known {
		if !stored[name] {
			metrics.ForgetGitHubApp(name)
		}
	}
	return nil
}

func storageMetrics(rows []database.RemoteStorageRow) []metrics.RemoteStorage {
	out := make([]metrics.RemoteStorage, len(rows))
	for i, r := range rows {
		out[i] = metrics.RemoteStorage{Remote: r.Name, Objects: r.ObjectCount, Bytes: r.TotalBytes}
	}
	return out
}

func vaultHealthOptions(cfg *config.Config) keycrypt.HealthOptions {
	return keycrypt.HealthOptions{TransitProbe: cfg.VaultHealthTransitProbe, Interval: cfg.VaultHealthInterval}
}

func (s *Server) probeConfig() proxy.ProbeConfig {
	return proxy.ProbeConfig{
		UpThreshold:   s.cfg.S3HealthUpThreshold,
		DownThreshold: s.cfg.S3HealthDownThreshold,
		Interval:      s.cfg.S3HealthInterval,
		Timeout:       s.cfg.S3HealthTimeout,
	}
}
