// Package metrics holds artifactapi's Prometheus collectors. Every label is
// drawn from a bounded set: never a request path, image, file, user or token.
package metrics

import (
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

const ns = "artifactapi"

// Registry holds every artifactapi collector plus the Go runtime and process collectors.
var Registry = prometheus.NewRegistry()

var (
	HTTPRequests = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: ns, Name: "http_requests_total",
		Help: "HTTP requests served, by chi route pattern, method and status class.",
	}, []string{"route", "method", "code_class"})
	HTTPDuration = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Namespace: ns, Name: "http_request_duration_seconds",
		Help:    "HTTP request latency, by chi route pattern and method.",
		Buckets: []float64{.005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5, 10, 30, 60, 120, 300},
	}, []string{"route", "method"})
	HTTPResponseBytes = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: ns, Name: "http_response_bytes_total",
		Help: "HTTP response body bytes written, by chi route pattern.",
	}, []string{"route"})
	HTTPInFlight = prometheus.NewGauge(prometheus.GaugeOpts{
		Namespace: ns, Name: "http_requests_in_flight",
		Help: "HTTP requests currently being served.",
	})

	CacheResults = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: ns, Name: "cache_results_total",
		Help: "Proxy fetch outcomes by remote, package type and mutability: hit, coalesced, revalidated, stale, miss, denied (access rule or quarantine), notfound (upstream 404/410), pending (resolver download not ready yet), client_error (other upstream 4xx), circuit_open, canceled, error (5xx and transport failures).",
	}, []string{"remote", "package_type", "mutability", "result"})
	ServedBytes = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: ns, Name: "served_bytes_total",
		Help: "Response body bytes written to GET clients after any serve-time rewrite, by source (cache, upstream, local, virtual, synthesized).",
	}, []string{"remote", "package_type", "mutability", "source"})
	ArtifactSize = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Namespace: ns, Name: "artifact_size_bytes",
		Help:    "Body bytes of each completed GET response for an artifact file (package, archive, blob), after any serve-time rewrite; index and metadata bodies count only in served_bytes_total.",
		Buckets: []float64{1 << 10, 16 << 10, 256 << 10, 1 << 20, 4 << 20, 16 << 20, 64 << 20, 256 << 20, 1 << 30, 4 << 30, 16 << 30},
	}, []string{"package_type", "mutability", "source"})

	UpstreamRequests = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: ns, Name: "upstream_requests_total",
		Help: "Upstream HTTP responses, by remote and code (2xx, 3xx, 401, 403, 404, 429, 4xx, 5xx).",
	}, []string{"remote", "code"})
	UpstreamDuration = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Namespace: ns, Name: "upstream_request_duration_seconds",
		Help:    "Time to upstream response headers, by remote.",
		Buckets: []float64{.01, .025, .05, .1, .25, .5, 1, 2.5, 5, 10, 30},
	}, []string{"remote"})
	UpstreamErrors = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: ns, Name: "upstream_errors_total",
		Help: "Upstream requests that failed without a response, by kind.",
	}, []string{"remote", "kind"})

	GitHubRateLimitRemaining = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: ns, Name: "github_rate_limit_remaining",
		Help: "Last X-RateLimit-Remaining seen from GitHub, by credential.",
	}, []string{"credential"})
	SyncScans = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: ns, Name: "github_sync_scans_total",
		Help: "GitHub release scans, by syncer, remote and result (changed, unchanged, error).",
	}, []string{"syncer", "remote", "result"})
	SyncDuration = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Namespace: ns, Name: "github_sync_scan_duration_seconds",
		Help:    "GitHub release scan duration, by syncer.",
		Buckets: []float64{.1, .5, 1, 2.5, 5, 10, 30, 60, 120, 300, 600},
	}, []string{"syncer"})
	SyncLastSuccess = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: ns, Name: "github_sync_last_success_timestamp_seconds",
		Help: "Unix time of the last successful scan, by syncer and remote.",
	}, []string{"syncer", "remote"})
	GitHubTokenMints = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: ns, Name: "github_app_token_mints_total",
		Help: "GitHub App installation token exchanges, by app and result.",
	}, []string{"app", "result"})

	S3Duration = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Namespace: ns, Name: "s3_operation_duration_seconds",
		Help:    "Object store operation latency (get measures time to metadata).",
		Buckets: []float64{.005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5, 10, 30},
	}, []string{"op"})
	S3Errors = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: ns, Name: "s3_operation_errors_total",
		Help: "Object store operation failures, excluding not-found.",
	}, []string{"op"})
	StoredObjects = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: ns, Name: "stored_objects",
		Help: "Stored objects per repo (cached artifacts of a remote, files of a local repo), refreshed periodically from the database.",
	}, []string{"remote"})
	StoredBytes = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: ns, Name: "stored_bytes",
		Help: "Bytes of the distinct blobs a repo's stored objects reference (a blob shared across repos counts under each), refreshed periodically from the database.",
	}, []string{"remote"})

	RedisErrors = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: ns, Name: "redis_errors_total",
		Help: "Redis commands that failed, excluding nil replies.",
	}, []string{"command"})
	VaultDuration = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Namespace: ns, Name: "vault_operation_duration_seconds",
		Help:    "Vault transit, login and sys/health latency.",
		Buckets: []float64{.005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5, 10},
	}, []string{"op"})
	VaultErrors = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: ns, Name: "vault_operation_errors_total",
		Help: "Vault transit, login and sys/health failures.",
	}, []string{"op"})

	AuthAccepted = prometheus.NewCounter(prometheus.CounterOpts{
		Namespace: ns, Name: "auth_tokens_accepted_total",
		Help: "Bearer tokens that passed verification.",
	})
	AuthRejected = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: ns, Name: "auth_tokens_rejected_total",
		Help: "Bearer tokens refused, by reason (missing, invalid, audience, no_sub, issuer_unavailable).",
	}, []string{"reason"})

	DockerManifestPushes = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: ns, Name: "docker_manifest_pushes_total",
		Help: "Manifests pushed to local docker repositories.",
	}, []string{"remote"})
	DockerBlobUploads = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: ns, Name: "docker_blob_uploads_total",
		Help: "Blob uploads committed to local docker repositories.",
	}, []string{"remote"})
)

func init() {
	Registry.MustRegister(
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
		HTTPRequests, HTTPDuration, HTTPResponseBytes, HTTPInFlight,
		CacheResults, ServedBytes, ArtifactSize,
		UpstreamRequests, UpstreamDuration, UpstreamErrors,
		GitHubRateLimitRemaining, SyncScans, SyncDuration, SyncLastSuccess, GitHubTokenMints,
		S3Duration, S3Errors, StoredObjects, StoredBytes,
		RedisErrors, VaultDuration, VaultErrors,
		AuthAccepted, AuthRejected,
		DockerManifestPushes, DockerBlobUploads,
	)
}

// remoteVecs are the collectors labelled by remote.
var remoteVecs = []interface {
	DeletePartialMatch(prometheus.Labels) int
}{
	CacheResults, ServedBytes,
	UpstreamRequests, UpstreamDuration, UpstreamErrors,
	SyncScans, SyncLastSuccess,
	StoredObjects, StoredBytes,
	DockerManifestPushes, DockerBlobUploads,
}

// ForgetRemote drops every series labelled with remote name.
func ForgetRemote(name string) {
	storedMu.Lock()
	delete(storedRemotes, name)
	storedMu.Unlock()
	for _, v := range remoteVecs {
		v.DeletePartialMatch(prometheus.Labels{"remote": name})
	}
}

// KnownRemotes lists the remote label values currently exposed.
func KnownRemotes() []string {
	families, _ := Registry.Gather()
	seen := map[string]bool{}
	for _, f := range families {
		for _, m := range f.GetMetric() {
			for _, l := range m.GetLabel() {
				if l.GetName() == "remote" {
					seen[l.GetValue()] = true
				}
			}
		}
	}
	out := make([]string, 0, len(seen))
	for name := range seen {
		out = append(out, name)
	}
	return out
}

// Handler serves the registry in the Prometheus exposition format.
func Handler() http.Handler {
	return promhttp.HandlerFor(Registry, promhttp.HandlerOpts{})
}

// CodeClass buckets a status code as 1xx..5xx.
func CodeClass(code int) string {
	if code < 100 || code > 599 {
		return "unknown"
	}
	return strconv.Itoa(code/100) + "xx"
}

// UpstreamCode keeps the codes worth alerting on distinct and buckets the rest.
func UpstreamCode(code int) string {
	switch code {
	case 401, 403, 404, 429:
		return strconv.Itoa(code)
	}
	return CodeClass(code)
}

// ObserveUpstream records one upstream round trip; a canceled one is not an
// upstream failure and is skipped.
func ObserveUpstream(remote string, start time.Time, resp *http.Response, err error) {
	if errors.Is(err, context.Canceled) {
		return
	}
	UpstreamDuration.WithLabelValues(remote).Observe(time.Since(start).Seconds())
	if err != nil {
		UpstreamErrors.WithLabelValues(remote, ErrorKind(err)).Inc()
		return
	}
	UpstreamRequests.WithLabelValues(remote, UpstreamCode(resp.StatusCode)).Inc()
}

// ErrorKind classifies a transport error.
func ErrorKind(err error) string {
	var dnsErr *net.DNSError
	var opErr *net.OpError
	switch {
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, os.ErrDeadlineExceeded):
		return "timeout"
	case errors.As(err, &dnsErr):
		return "dns"
	case errors.Is(err, syscall.ECONNREFUSED):
		return "connection_refused"
	case errors.Is(err, syscall.ECONNRESET), errors.Is(err, syscall.EPIPE):
		return "connection_reset"
	case strings.Contains(err.Error(), "tls:"), strings.Contains(err.Error(), "x509:"):
		return "tls"
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return "timeout"
	}
	if errors.As(err, &opErr) {
		return "connection"
	}
	return "other"
}

// ObserveGitHubRateLimit records X-RateLimit-Remaining when GitHub sent it.
func ObserveGitHubRateLimit(credential string, h http.Header) {
	v := h.Get("X-RateLimit-Remaining")
	if v == "" {
		return
	}
	if n, err := strconv.ParseFloat(v, 64); err == nil {
		GitHubRateLimitRemaining.WithLabelValues(credential).Set(n)
	}
}

// Mutability labels a classification as mutable or immutable.
func Mutability(mutable bool) string {
	if mutable {
		return "mutable"
	}
	return "immutable"
}

// Served sources.
const (
	SourceCache       = "cache"
	SourceUpstream    = "upstream"
	SourceLocal       = "local"
	SourceVirtual     = "virtual"
	SourceSynthesized = "synthesized"
)

// ObserveServed counts n response bytes written to a client for remote and,
// when an artifact response completed (err nil), observes n as one artifact
// size. An unknown source (such as a fetch's "remote") is upstream.
func ObserveServed(remote, packageType, mutability, source string, artifact bool, n int64, err error) {
	switch source {
	case SourceCache, SourceLocal, SourceVirtual, SourceSynthesized:
	default:
		source = SourceUpstream
	}
	ServedBytes.WithLabelValues(remote, packageType, mutability, source).Add(float64(n))
	if artifact && err == nil {
		ArtifactSize.WithLabelValues(packageType, mutability, source).Observe(float64(n))
	}
}

// ObserveSync records one syncer scan.
func ObserveSync(syncer, remote string, start time.Time, changed bool, err error) {
	SyncDuration.WithLabelValues(syncer).Observe(time.Since(start).Seconds())
	result := "unchanged"
	switch {
	case err != nil:
		result = "error"
	case changed:
		result = "changed"
	}
	SyncScans.WithLabelValues(syncer, remote, result).Inc()
	if err == nil {
		SyncLastSuccess.WithLabelValues(syncer, remote).SetToCurrentTime()
	}
}

// ObserveOp records the latency of op on h and counts err on e unless it is nil.
func ObserveOp(h *prometheus.HistogramVec, e *prometheus.CounterVec, op string, start time.Time, err error) {
	h.WithLabelValues(op).Observe(time.Since(start).Seconds())
	if err != nil {
		e.WithLabelValues(op).Inc()
	}
}

// Result labels a success/failure outcome.
func Result(err error) string {
	if err != nil {
		return "failure"
	}
	return "success"
}
