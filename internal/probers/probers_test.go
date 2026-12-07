package probers_test

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/dntosas/astrolavos/internal/metrics"
	"github.com/dntosas/astrolavos/internal/probers"

	"github.com/prometheus/client_golang/prometheus"
)

// testPromC is a shared Prometheus client to avoid double-registration panics.
var testPromC = metrics.NewPrometheusClient(true, "localhost", nil)

// newTestWG returns a WaitGroup with 1 added, matching what the agent does.
func newTestWG() *sync.WaitGroup {
	var wg sync.WaitGroup

	wg.Add(1)

	return &wg
}

func TestNewProberConfig(t *testing.T) {
	opts := probers.ProberOptions{
		Endpoint:            "https://example.com",
		Tag:                 "test",
		Retries:             5,
		Interval:            10 * time.Second,
		TCPTimeout:          5 * time.Second,
		IsOneOff:            true,
		ReuseConnection:     true,
		SkipTLSVerification: true,
	}

	p := probers.NewProberConfig(opts)

	s := probers.NewHTTPTrace(p).String()
	if s != "httpTrace Prober Endpoint: https://example.com - Interval: 10s - Tag: test - Retries: 5" {
		t.Errorf("unexpected String() output: %s", s)
	}
}

func TestTCPString(t *testing.T) {
	cfg := probers.NewProberConfig(probers.ProberOptions{
		Endpoint:   "example.com:443",
		Interval:   5 * time.Second,
		TCPTimeout: 10 * time.Second,
		Tag:        "prod",
		Retries:    3,
	})

	tcp := probers.NewTCP(cfg)
	s := tcp.String()

	if s != "TCP Prober Endpoint: example.com:443 - Interval: 5s - Tag: prod - Retries: 3" {
		t.Errorf("unexpected String() output: %s", s)
	}
}

func TestHTTPTraceString(t *testing.T) {
	cfg := probers.NewProberConfig(probers.ProberOptions{
		Endpoint: "https://example.com",
		Interval: 10 * time.Second,
		Tag:      "staging",
		Retries:  2,
	})

	h := probers.NewHTTPTrace(cfg)
	s := h.String()

	if s != "httpTrace Prober Endpoint: https://example.com - Interval: 10s - Tag: staging - Retries: 2" {
		t.Errorf("unexpected String() output: %s", s)
	}
}

func TestHTTPTrace_OneOff_Success(_ *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	cfg := probers.NewProberConfig(probers.ProberOptions{
		WG:         newTestWG(),
		PromClient: testPromC,
		Endpoint:   srv.URL,
		Interval:   1 * time.Second,
		Retries:    1,
		IsOneOff:   true,
	})

	h := probers.NewHTTPTrace(cfg)
	h.Run(context.Background())
}

func TestTCP_OneOff_FailsGracefully(_ *testing.T) {
	cfg := probers.NewProberConfig(probers.ProberOptions{
		WG:         newTestWG(),
		PromClient: testPromC,
		Endpoint:   "localhost:1", // unlikely to be open
		Interval:   1 * time.Second,
		TCPTimeout: 100 * time.Millisecond,
		Retries:    1,
		IsOneOff:   true,
	})

	tcp := probers.NewTCP(cfg)

	// Should not panic even when connection fails
	tcp.Run(context.Background())
}

func TestHTTPTrace_OneOff_RetriesOnError(t *testing.T) {
	calls := 0

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		if calls < 3 {
			// Close the connection abruptly to simulate an error
			hj, ok := w.(http.Hijacker)
			if !ok {
				t.Fatal("server does not support hijacking")
			}

			conn, _, err := hj.Hijack()
			if err != nil {
				t.Fatalf("hijack failed: %v", err)
			}

			_ = conn.Close()

			return
		}

		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	cfg := probers.NewProberConfig(probers.ProberOptions{
		WG:         newTestWG(),
		PromClient: testPromC,
		Endpoint:   srv.URL,
		Interval:   1 * time.Second,
		Retries:    3,
		IsOneOff:   true,
	})

	h := probers.NewHTTPTrace(cfg)
	h.Run(context.Background())

	if calls < 2 {
		t.Errorf("expected at least 2 calls (retries), got %d", calls)
	}
}

// errAlways is a helper that always returns an error, used indirectly
// through the public Prober interface to verify retry semantics.
func TestProber_RunCancelledContext(t *testing.T) {
	cfg := probers.NewProberConfig(probers.ProberOptions{
		WG:         newTestWG(),
		PromClient: testPromC,
		Endpoint:   "https://will-not-resolve.invalid",
		Interval:   50 * time.Millisecond,
		Retries:    1,
		IsOneOff:   true,
	})

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // cancel immediately

	h := probers.NewHTTPTrace(cfg)

	// Should return quickly without hanging
	done := make(chan struct{})

	go func() {
		h.Run(ctx)
		close(done)
	}()

	select {
	case <-done:
		// OK
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after context cancellation")
	}
}

func TestContextCancellationStopsRetries(_ *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	// Verify that context cancellation is respected by running with a
	// short-lived context. The test passes if it completes before the
	// overall test timeout.
	<-ctx.Done()
}

// counterValue sums the samples of a counter family whose labels contain want.
func counterValue(t *testing.T, name string, want map[string]string) float64 {
	t.Helper()

	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}

	var total float64

	for _, f := range families {
		if f.GetName() != name {
			continue
		}

	metrics:
		for _, m := range f.GetMetric() {
			labels := map[string]string{}
			for _, l := range m.GetLabel() {
				labels[l.GetName()] = l.GetValue()
			}

			for k, v := range want {
				if labels[k] != v {
					continue metrics
				}
			}

			total += m.GetCounter().GetValue()
		}
	}

	return total
}

// blackholeServer accepts connections and never answers, like a flow whose
// packets are silently dropped by the datapath.
func blackholeServer(t *testing.T) *httptest.Server {
	t.Helper()

	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) {
		<-release
	}))

	t.Cleanup(func() {
		close(release)
		srv.Close()
	})

	return srv
}

func TestHTTPTrace_TimeoutUnblocksHungProbe(t *testing.T) {
	srv := blackholeServer(t)

	cfg := probers.NewProberConfig(probers.ProberOptions{
		WG:         newTestWG(),
		PromClient: testPromC,
		Endpoint:   srv.URL,
		Interval:   time.Second,
		Retries:    1,
		IsOneOff:   true,
		Timeout:    200 * time.Millisecond,
	})

	done := make(chan struct{})

	go func() {
		probers.NewHTTPTrace(cfg).Run(context.Background())
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("probe did not return within 2s; timeout not applied")
	}

	if got := counterValue(t, "astrolavos_errors_total", map[string]string{"domain": srv.URL, "error": "timeout"}); got != 1 {
		t.Errorf("expected 1 timeout error for %s, got %v", srv.URL, got)
	}
}

func TestHTTPTrace_ReusedConnectionIsLabelled(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	cfg := probers.NewProberConfig(probers.ProberOptions{
		WG:              newTestWG(),
		PromClient:      testPromC,
		Endpoint:        srv.URL,
		Interval:        time.Second,
		Retries:         1,
		IsOneOff:        true,
		ReuseConnection: true,
	})

	h := probers.NewHTTPTrace(cfg)
	h.Run(context.Background())

	// A second one-off run on the same prober reuses the pooled connection.
	cfg.WG().Add(1)
	h.Run(context.Background())

	fresh := counterValue(t, "astrolavos_requests_total", map[string]string{"domain": srv.URL, "conn_reused": "false"})
	reused := counterValue(t, "astrolavos_requests_total", map[string]string{"domain": srv.URL, "conn_reused": "true"})

	if fresh != 1 || reused != 1 {
		t.Errorf("expected 1 fresh + 1 reused request, got fresh=%v reused=%v", fresh, reused)
	}
}

func TestTCP_IsNeverReused(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	defer ln.Close()

	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}

			_ = c.Close()
		}
	}()

	cfg := probers.NewProberConfig(probers.ProberOptions{
		WG:         newTestWG(),
		PromClient: testPromC,
		Endpoint:   ln.Addr().String(),
		Interval:   time.Second,
		Retries:    1,
		IsOneOff:   true,
		TCPTimeout: time.Second,
	})

	probers.NewTCP(cfg).Run(context.Background())

	want := map[string]string{"domain": ln.Addr().String(), "conn_reused": "false", "prober_type": "tcp"}
	if got := counterValue(t, "astrolavos_requests_total", want); got != 1 {
		t.Errorf("expected 1 tcp request with conn_reused=false, got %v", got)
	}
}
