package collectors

import (
	"errors"
	"net"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// exporterServerTestHandler serves a plain 200 for any request. It is
// a stand-in for the real promhttp handler.
func exporterServerTestHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
}

// exporterServerTestSink returns a buffered sink large enough to never fill
// up unless the test deliberately fills it.
func exporterServerTestSink() chan error {
	return make(chan error, 8)
}

// exporterServerTestStop calls srv.stop() in a goroutine and fails the
// test if it does not return within 2 seconds.
func exporterServerTestStop(t *testing.T, srv *exporterServer) {
	t.Helper()

	stopped := make(chan struct{})
	go func() {
		srv.stop()
		close(stopped)
	}()

	select {
	case <-stopped:
	case <-time.After(2 * time.Second):
		t.Fatal("stop() did not return within 2 seconds")
	}
}

// TestExporterServerStartBindError verifies that a failure to bind the
// listen address is reported as an error.
func TestExporterServerStartBindError(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer listener.Close()

	srv := newExporterServer(
		listener.Addr().String(), exporterServerTestHandler(),
		exporterServerTestSink(),
	)

	err = srv.start()
	require.Error(t, err)
	require.Contains(t, err.Error(), listener.Addr().String())
}

// TestExporterServerServesHTTP verifies that a started server serves its
// handler at /metrics.
func TestExporterServerServesHTTP(t *testing.T) {
	srv := newExporterServer(
		"127.0.0.1:0", exporterServerTestHandler(),
		exporterServerTestSink(),
	)
	require.NoError(t, srv.start())
	t.Cleanup(func() { exporterServerTestStop(t, srv) })

	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Get("http://" + srv.boundAddr() + "/metrics")
	require.NoError(t, err)
	defer resp.Body.Close()

	require.Equal(t, http.StatusOK, resp.StatusCode)
}

// TestExporterServerShutdownFreesAddress verifies that after shutdown the
// address can be bound again and no error is reported to the sink.
func TestExporterServerShutdownFreesAddress(t *testing.T) {
	sink := exporterServerTestSink()
	srv := newExporterServer(
		"127.0.0.1:0", exporterServerTestHandler(), sink,
	)
	require.NoError(t, srv.start())

	addr := srv.boundAddr()
	exporterServerTestStop(t, srv)

	listener, err := net.Listen("tcp", addr)
	require.NoError(t, err)
	listener.Close()

	// stop() has already waited for the serving goroutine, so nothing
	// can arrive in the sink afterwards.
	select {
	case err := <-sink:
		t.Fatalf("unexpected error after clean shutdown: %v", err)
	default:
	}
}

// TestExporterServerReportsServeError verifies that a serve failure while
// the server is running is sent to the error sink.
func TestExporterServerReportsServeError(t *testing.T) {
	sink := exporterServerTestSink()
	srv := newExporterServer(
		"127.0.0.1:0", exporterServerTestHandler(), sink,
	)
	require.NoError(t, srv.start())
	t.Cleanup(func() { exporterServerTestStop(t, srv) })

	// Close the underlying listener so Serve fails.
	require.NoError(t, srv.listener.Close())

	select {
	case err := <-sink:
		require.Error(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for serve error")
	}
}

// TestExporterServerReportErrFullSink verifies that reportErr returns
// promptly when the error sink is full and shutdown has begun.
func TestExporterServerReportErrFullSink(t *testing.T) {
	// Fill the sink, so a reported error cannot be delivered to it.
	sink := make(chan error, 1)
	sink <- errors.New("filler")

	srv := newExporterServer(
		"127.0.0.1:0", exporterServerTestHandler(), sink,
	)
	require.NoError(t, srv.start())
	exporterServerTestStop(t, srv)

	// reportErr must return promptly even though the sink is full and
	// shutdown has begun.
	sent := make(chan struct{})
	go func() {
		srv.reportErr(errors.New("serve failure"))
		close(sent)
	}()

	select {
	case <-sent:
	case <-time.After(2 * time.Second):
		t.Fatal("reportErr blocked with a full sink")
	}

	// Only the filler error should remain in the sink; the reported
	// error is dropped rather than blocking shutdown.
	require.Equal(t, 1, len(sink))
}

// TestExporterServerStopWithBlockedHandler verifies that shutdown returns
// even while a handler is blocked on a connection.
func TestExporterServerStopWithBlockedHandler(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once

	handler := http.HandlerFunc(func(_ http.ResponseWriter,
		_ *http.Request) {

		once.Do(func() {
			close(entered)
		})

		<-release
	})

	t.Cleanup(func() { close(release) })

	srv := newExporterServer(
		"127.0.0.1:0", handler, exporterServerTestSink(),
	)
	require.NoError(t, srv.start())

	// Issue a GET so that the handler is in flight. The response is cut
	// off by shutdown, so the error is ignored.
	go func() {
		client := &http.Client{Timeout: 2 * time.Second}
		url := "http://" + srv.boundAddr() + "/metrics"
		resp, err := client.Get(url)
		if err == nil {
			resp.Body.Close()
		}
	}()

	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for the handler to be reached")
	}

	// stop() must return while the handler is still blocked.
	exporterServerTestStop(t, srv)
}

// testExporterServerFakeListener implements net.Listener with an Accept
// that always fails, so Serve returns immediately.
type testExporterServerFakeListener struct {
	closed    chan struct{}
	closeOnce sync.Once
}

// Accept always fails immediately.
func (l *testExporterServerFakeListener) Accept() (net.Conn, error) {
	return nil, errors.New("test listener accept failure")
}

// Close closes the closed channel through a sync.Once and returns nil.
func (l *testExporterServerFakeListener) Close() error {
	l.closeOnce.Do(func() {
		close(l.closed)
	})

	return nil
}

// Addr returns a zero-value TCP address.
func (l *testExporterServerFakeListener) Addr() net.Addr {
	return &net.TCPAddr{}
}

// TestExporterServerStopWithPendingServeError verifies that stop()
// returns even when the serving goroutine is already blocked trying to
// report an error into a full sink.
func TestExporterServerStopWithPendingServeError(t *testing.T) {
	// Fill the sink, so a reported error cannot be delivered to it.
	sink := make(chan error, 1)
	sink <- errors.New("filler")

	srv := newExporterServer(
		"", exporterServerTestHandler(), sink,
	)

	// Serve an always-failing listener.
	fake := &testExporterServerFakeListener{
		closed: make(chan struct{}),
	}
	srv.serveListener(fake)

	// http.Server.Serve calls Close on the listener when it returns, so
	// this wait proves Serve has already failed and the serving goroutine
	// is in or about to enter reportErr.
	select {
	case <-fake.closed:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Serve to fail")
	}

	exporterServerTestStop(t, srv)

	// Only the filler error should remain in the sink.
	require.Equal(t, 1, len(sink))
}
