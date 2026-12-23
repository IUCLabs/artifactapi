package server

import (
	"context"
	"io"
	"net"
	"net/http"
	"testing"
	"time"
)

type drainHarness struct {
	base   string
	cancel context.CancelFunc
	done   chan error
}

func startDrainHarness(t *testing.T, extra http.HandlerFunc, drainDelay, timeout time.Duration) *drainHarness {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	d := &drainState{}
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
	mux.HandleFunc("/ready", d.handleReady)
	if extra != nil {
		mux.HandleFunc("/slow", extra)
	}
	ctx, cancel := context.WithCancel(context.Background())
	h := &drainHarness{base: "http://" + ln.Addr().String(), cancel: cancel, done: make(chan error, 1)}
	srv := &http.Server{Handler: d.closeWhenDraining(mux), ReadHeaderTimeout: time.Second}
	go func() { h.done <- serveUntilDrained(ctx, srv, ln, d, drainDelay, timeout) }()
	t.Cleanup(cancel)
	return h
}

func (h *drainHarness) get(t *testing.T, path string) (*http.Response, error) {
	t.Helper()
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}, Timeout: 5 * time.Second}
	resp, err := client.Get(h.base + path)
	if err == nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}
	return resp, err
}

func (h *drainHarness) waitDone(t *testing.T, within time.Duration) error {
	t.Helper()
	select {
	case err := <-h.done:
		return err
	case <-time.After(within):
		t.Fatal("serveUntilDrained did not return")
		return nil
	}
}

func TestDrainReadinessFailsLivenessPasses(t *testing.T) {
	h := startDrainHarness(t, nil, 2*time.Second, time.Second)

	resp, err := h.get(t, "/ready")
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("ready before shutdown: %v %v", resp, err)
	}
	h.cancel()

	deadline := time.Now().Add(2 * time.Second)
	for {
		resp, err = h.get(t, "/ready")
		if err == nil && resp.StatusCode == http.StatusServiceUnavailable {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("ready never returned 503 during drain: %v %v", resp, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	keepAlive := &http.Client{Transport: &http.Transport{}, Timeout: 5 * time.Second}
	if resp, err := keepAlive.Get(h.base + "/health"); err != nil {
		t.Fatal(err)
	} else {
		_ = resp.Body.Close()
		if !resp.Close {
			t.Error("draining response should tell keep-alive clients to close the connection")
		}
	}
	resp, err = h.get(t, "/health")
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("health during drain: %v %v", resp, err)
	}
	if err := h.waitDone(t, 5*time.Second); err != nil {
		t.Fatalf("serveUntilDrained: %v", err)
	}
}

func TestDrainKeepsServingUntilDelayElapses(t *testing.T) {
	const delay = time.Second
	h := startDrainHarness(t, nil, delay, time.Second)
	start := time.Now()
	h.cancel()
	time.Sleep(delay / 10)
	resp, err := h.get(t, "/health")
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("request during drain delay: %v %v", resp, err)
	}
	if time.Since(start) >= delay {
		t.Fatal("request landed after the drain delay; machine too slow to check")
	}
	if err := h.waitDone(t, 3*time.Second); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed < delay {
		t.Errorf("returned after %v, before the drain delay", elapsed)
	}
}

func TestRunBefore(t *testing.T) {
	if !runBefore(time.Now().Add(time.Second), func() {}) {
		t.Error("fast func should finish before the deadline")
	}
	release := make(chan struct{})
	defer close(release)
	start := time.Now()
	if runBefore(time.Now().Add(50*time.Millisecond), func() { <-release }) {
		t.Error("blocked func should miss the deadline")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("runBefore waited %v past its deadline", elapsed)
	}
}

func TestCloseDeadline(t *testing.T) {
	now := time.Now()
	if got := closeDeadline(time.Time{}, now); !got.Equal(now.Add(postShutdownBudget)) {
		t.Errorf("zero closeBy: got %v, want a fresh budget %v", got, now.Add(postShutdownBudget))
	}

	expired := now.Add(-time.Second)
	by := closeDeadline(expired, now)
	if !by.Equal(expired) {
		t.Fatalf("set closeBy: got %v, want %v", by, expired)
	}
	release := make(chan struct{})
	defer close(release)
	start := time.Now()
	if runBefore(by, func() { <-release }) {
		t.Error("expired closeBy should not wait for the closers")
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Errorf("expired closeBy waited %v", elapsed)
	}
}

func TestShutdownWaitsForInFlightAndRefusesNewConnections(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	h := startDrainHarness(t, func(w http.ResponseWriter, r *http.Request) {
		close(entered)
		<-release
		_, _ = io.WriteString(w, "finished")
	}, 0, 5*time.Second)

	type result struct {
		status int
		body   string
		err    error
	}
	got := make(chan result, 1)
	go func() {
		resp, err := http.Get(h.base + "/slow")
		if err != nil {
			got <- result{err: err}
			return
		}
		defer func() { _ = resp.Body.Close() }()
		b, err := io.ReadAll(resp.Body)
		got <- result{status: resp.StatusCode, body: string(b), err: err}
	}()
	<-entered
	h.cancel()

	addr := h.base[len("http://"):]
	deadline := time.Now().Add(2 * time.Second)
	for {
		c, err := net.DialTimeout("tcp", addr, 100*time.Millisecond)
		if err != nil {
			break
		}
		_ = c.Close()
		if time.Now().After(deadline) {
			t.Fatal("listener still accepting connections after shutdown began")
		}
		time.Sleep(10 * time.Millisecond)
	}
	select {
	case err := <-h.done:
		t.Fatalf("returned before the in-flight request finished: %v", err)
	default:
	}

	close(release)
	r := <-got
	if r.err != nil || r.status != http.StatusOK || r.body != "finished" {
		t.Fatalf("in-flight request: status=%d body=%q err=%v", r.status, r.body, r.err)
	}
	if err := h.waitDone(t, 3*time.Second); err != nil {
		t.Fatal(err)
	}
}

func TestShutdownTimeoutClosesStuckConnections(t *testing.T) {
	entered := make(chan struct{})
	stuck := make(chan struct{})
	t.Cleanup(func() { close(stuck) })
	h := startDrainHarness(t, func(w http.ResponseWriter, r *http.Request) {
		close(entered)
		select {
		case <-stuck:
		case <-r.Context().Done():
		}
	}, 0, 150*time.Millisecond)

	errc := make(chan error, 1)
	go func() {
		_, err := h.get(t, "/slow")
		errc <- err
	}()
	<-entered
	h.cancel()
	if err := h.waitDone(t, 3*time.Second); err != nil {
		t.Fatal(err)
	}
	if err := <-errc; err == nil {
		t.Error("stuck request should have been cut once the timeout passed")
	}
}

func TestServeErrorReturnedBeforeShutdown(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_ = ln.Close()
	err = serveUntilDrained(context.Background(), &http.Server{ReadHeaderTimeout: time.Second}, ln, &drainState{}, time.Second, time.Second)
	if err == nil {
		t.Fatal("expected the closed listener error")
	}
}
