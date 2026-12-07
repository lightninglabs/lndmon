package collectors

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/btcsuite/btclog/v2"
	"github.com/lightninglabs/lndclient"
	"github.com/lightningnetwork/lnd/lnrpc/routerrpc"
)

// fakeHtlcRouter implements lndclient.RouterClient. Only
// SubscribeHtlcEvents is exercised by the htlc monitor; the rest
// of the interface is left unimplemented, so it panics if called.
type fakeHtlcRouter struct {
	lndclient.RouterClient

	events chan *routerrpc.HtlcEvent
	errs   chan error
}

func newFakeHtlcRouter() *fakeHtlcRouter {
	return &fakeHtlcRouter{
		events: make(chan *routerrpc.HtlcEvent),
		errs:   make(chan error),
	}
}

func (f *fakeHtlcRouter) SubscribeHtlcEvents(
	_ context.Context,
) (<-chan *routerrpc.HtlcEvent, <-chan error, error) {

	return f.events, f.errs, nil
}

// fail delivers an error to the stream's error channel. It blocks until the
// monitor goroutine receives the error, which is the point from which the
// goroutine has no path except sendErr.
func (f *fakeHtlcRouter) fail(t *testing.T, err error) {
	t.Helper()

	select {
	case f.errs <- err:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the monitor to receive " +
			"the error")
	}
}

func silenceHtlcLogger(t *testing.T) {
	t.Helper()

	old := htlcLogger
	htlcLogger = btclog.Disabled
	t.Cleanup(func() { htlcLogger = old })
}

func startHtlcMonitor(t *testing.T, errChan chan error,
	fake *fakeHtlcRouter) *htlcMonitor {

	t.Helper()

	silenceHtlcLogger(t)

	monitor := newHtlcMonitor(fake, errChan)
	if err := monitor.start(); err != nil {
		t.Fatalf("start() failed: %v", err)
	}

	return monitor
}

func stopHtlcMonitorWithTimeout(t *testing.T, monitor *htlcMonitor) {
	t.Helper()

	done := make(chan struct{})
	go func() {
		monitor.stop()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("stop() hung")
	}
}

func recvHtlcErrChan(t *testing.T, errChan chan error) error {
	t.Helper()

	select {
	case err := <-errChan:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for an error on errChan")
	}

	return nil
}

func sendHtlcEvent(t *testing.T, fake *fakeHtlcRouter,
	event *routerrpc.HtlcEvent) {

	t.Helper()

	select {
	case fake.events <- event:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the monitor to receive " +
			"the event")
	}
}

func closeHtlcEvents(t *testing.T, fake *fakeHtlcRouter) {
	t.Helper()

	close(fake.events)
}

func closeHtlcErrs(t *testing.T, fake *fakeHtlcRouter) {
	t.Helper()

	close(fake.errs)
}

func TestHtlcMonitorStopIdleStream(t *testing.T) {
	errChan := make(chan error, 8)
	fake := newFakeHtlcRouter()

	monitor := startHtlcMonitor(t, errChan, fake)
	stopHtlcMonitorWithTimeout(t, monitor)

	select {
	case err := <-errChan:
		t.Fatalf("unexpected error on errChan: %v", err)
	default:
	}
}

func TestHtlcMonitorDeliversStreamError(t *testing.T) {
	errChan := make(chan error, 8)
	fake := newFakeHtlcRouter()

	monitor := startHtlcMonitor(t, errChan, fake)

	fake.fail(t, errors.New("boom"))

	select {
	case err := <-errChan:
		if !strings.Contains(err.Error(), "boom") {
			t.Fatalf("errChan error = %v, want it to contain %q",
				err, "boom")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for stream error on errChan")
	}

	stopHtlcMonitorWithTimeout(t, monitor)
}

func TestHtlcMonitorStopFullErrChan(t *testing.T) {
	errChan := make(chan error, 2)
	errChan <- errors.New("filler 1")
	errChan <- errors.New("filler 2")

	fake := newFakeHtlcRouter()

	monitor := startHtlcMonitor(t, errChan, fake)
	stopHtlcMonitorWithTimeout(t, monitor)
}

func TestHtlcMonitorStopUnblocksFullErrChan(t *testing.T) {
	filler1 := errors.New("filler 1")
	filler2 := errors.New("filler 2")
	errChan := make(chan error, 2)
	errChan <- filler1
	errChan <- filler2

	fake := newFakeHtlcRouter()

	monitor := startHtlcMonitor(t, errChan, fake)

	fake.fail(t, errors.New("boom"))

	stopHtlcMonitorWithTimeout(t, monitor)

	got := recvHtlcErrChan(t, errChan)
	if !errors.Is(got, filler1) {
		t.Fatalf("errChan[0] = %v, want %v", got, filler1)
	}

	got = recvHtlcErrChan(t, errChan)
	if !errors.Is(got, filler2) {
		t.Fatalf("errChan[1] = %v, want %v", got, filler2)
	}

	select {
	case extra := <-errChan:
		t.Fatalf("unexpected error on errChan: %v", extra)
	default:
	}
}

func TestHtlcMonitorDeliversUnknownEventError(t *testing.T) {
	errChan := make(chan error, 8)
	fake := newFakeHtlcRouter()

	monitor := startHtlcMonitor(t, errChan, fake)

	sendHtlcEvent(t, fake, &routerrpc.HtlcEvent{})

	got := recvHtlcErrChan(t, errChan)
	if !strings.Contains(got.Error(), "unknown htlc event type") {
		t.Fatalf("errChan error = %v, want it to contain %q",
			got, "unknown htlc event type")
	}

	stopHtlcMonitorWithTimeout(t, monitor)
}

func TestHtlcMonitorStopFullErrChanWithUnknownEvent(t *testing.T) {
	filler1 := errors.New("filler 1")
	filler2 := errors.New("filler 2")
	errChan := make(chan error, 2)
	errChan <- filler1
	errChan <- filler2

	fake := newFakeHtlcRouter()

	monitor := startHtlcMonitor(t, errChan, fake)

	sendHtlcEvent(t, fake, &routerrpc.HtlcEvent{})

	stopHtlcMonitorWithTimeout(t, monitor)

	got := recvHtlcErrChan(t, errChan)
	if !errors.Is(got, filler1) {
		t.Fatalf("errChan[0] = %v, want %v", got, filler1)
	}

	got = recvHtlcErrChan(t, errChan)
	if !errors.Is(got, filler2) {
		t.Fatalf("errChan[1] = %v, want %v", got, filler2)
	}

	select {
	case extra := <-errChan:
		t.Fatalf("unexpected error on errChan: %v", extra)
	default:
	}
}

func TestHtlcMonitorDeliversClosedEventsError(t *testing.T) {
	errChan := make(chan error, 8)
	fake := newFakeHtlcRouter()

	monitor := startHtlcMonitor(t, errChan, fake)

	closeHtlcEvents(t, fake)

	got := recvHtlcErrChan(t, errChan)
	if !strings.Contains(got.Error(), "stream terminated") {
		t.Fatalf("errChan error = %v, want it to contain %q",
			got, "stream terminated")
	}

	stopHtlcMonitorWithTimeout(t, monitor)
}

func TestHtlcMonitorClosedEventsWaitsForRoom(t *testing.T) {
	filler1 := errors.New("filler 1")
	filler2 := errors.New("filler 2")
	errChan := make(chan error, 2)
	errChan <- filler1
	errChan <- filler2

	fake := newFakeHtlcRouter()

	monitor := startHtlcMonitor(t, errChan, fake)

	closeHtlcEvents(t, fake)

	got := recvHtlcErrChan(t, errChan)
	if !errors.Is(got, filler1) {
		t.Fatalf("errChan[0] = %v, want %v", got, filler1)
	}

	got = recvHtlcErrChan(t, errChan)
	if !errors.Is(got, filler2) {
		t.Fatalf("errChan[1] = %v, want %v", got, filler2)
	}

	got = recvHtlcErrChan(t, errChan)
	if !strings.Contains(got.Error(), "stream terminated") {
		t.Fatalf("errChan[2] = %v, want it to contain %q",
			got, "stream terminated")
	}

	stopHtlcMonitorWithTimeout(t, monitor)
}

func TestHtlcMonitorStopWithClosedEventsFullErrChan(t *testing.T) {
	// With a full errChan, when stop() closes quit the goroutine's select
	// may see both the closed events channel and the closed quit channel
	// and pick either. Every iteration must pass; a plain send in the
	// events branch would hang stop() on each iteration that took it.
	for i := 0; i < 20; i++ {
		errChan := make(chan error, 2)
		errChan <- errors.New("filler 1")
		errChan <- errors.New("filler 2")

		fake := newFakeHtlcRouter()

		monitor := startHtlcMonitor(t, errChan, fake)

		closeHtlcEvents(t, fake)

		stopHtlcMonitorWithTimeout(t, monitor)
	}
}

func TestHtlcMonitorStreamErrorText(t *testing.T) {
	// A value received from errs reports "closed: false".
	errChan := make(chan error, 8)
	fake := newFakeHtlcRouter()

	monitor := startHtlcMonitor(t, errChan, fake)

	fake.fail(t, errors.New("boom"))

	got := recvHtlcErrChan(t, errChan)
	if !strings.Contains(got.Error(), "closed: false") {
		t.Fatalf("errChan error = %v, want it to contain %q",
			got, "closed: false")
	}

	stopHtlcMonitorWithTimeout(t, monitor)

	// Closed errs reports "closed: true".
	errChan = make(chan error, 8)
	fake = newFakeHtlcRouter()

	monitor = startHtlcMonitor(t, errChan, fake)

	closeHtlcErrs(t, fake)

	got = recvHtlcErrChan(t, errChan)
	if !strings.Contains(got.Error(), "closed: true") {
		t.Fatalf("errChan error = %v, want it to contain %q",
			got, "closed: true")
	}

	stopHtlcMonitorWithTimeout(t, monitor)
}
