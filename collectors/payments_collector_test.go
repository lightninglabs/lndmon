package collectors

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/btcsuite/btclog/v2"
	"github.com/lightningnetwork/lnd/lnrpc"
	"github.com/lightningnetwork/lnd/lnrpc/routerrpc"
	"github.com/prometheus/client_golang/prometheus"
	"google.golang.org/grpc"
)

// fakeTrackPaymentsStream is a fake routerrpc.Router_TrackPaymentsClient.
// Recv blocks until the stream's context is canceled, a payment is
// delivered, or the test closes failCh (returning the stream error).
type fakeTrackPaymentsStream struct {
	grpc.ClientStream

	ctx      context.Context
	failCh   chan struct{}
	err      error
	payments chan *lnrpc.Payment
	recvCh   chan struct{}
	recvOnce sync.Once
}

func (s *fakeTrackPaymentsStream) Recv() (*lnrpc.Payment, error) {
	s.recvOnce.Do(func() { close(s.recvCh) })

	select {
	case <-s.ctx.Done():
		return nil, s.ctx.Err()
	case <-s.failCh:
		return nil, s.err
	case payment := <-s.payments:
		return payment, nil
	}
}

// fakeRouterClient implements routerrpc.RouterClient. Only TrackPayments is
// exercised by the payments monitor; the other methods panic via the
// embedded interface, like a nil embedded interface would.
type fakeRouterClient struct {
	routerrpc.RouterClient

	err    error
	stream *fakeTrackPaymentsStream
}

func (f *fakeRouterClient) TrackPayments(
	ctx context.Context, _ *routerrpc.TrackPaymentsRequest,
	_ ...grpc.CallOption,
) (routerrpc.Router_TrackPaymentsClient, error) {

	s := &fakeTrackPaymentsStream{
		ctx:      ctx,
		failCh:   make(chan struct{}),
		err:      f.err,
		payments: make(chan *lnrpc.Payment),
		recvCh:   make(chan struct{}),
	}
	f.stream = s

	return s, nil
}

// fail tells the stream to return its error from Recv.
func (f *fakeRouterClient) fail() {
	close(f.stream.failCh)
}

func newTestPaymentsMonitor(errChan chan error,
	client *fakeRouterClient) *paymentsMonitor {

	return &paymentsMonitor{
		client: client,
		newCtx: func(ctx context.Context) (context.Context, error) {
			return ctx, nil
		},
		errChan: errChan,
	}
}

func silencePaymentLogger(t *testing.T) {
	t.Helper()

	old := paymentLogger
	paymentLogger = btclog.Disabled
	t.Cleanup(func() { paymentLogger = old })
}

// channelLogger is a test logger that closes a channel when Errorf is
// called. It wraps btclog.Disabled so every other method stays silent.
type channelLogger struct {
	btclog.Logger

	ch chan struct{}
}

func newChannelLogger() *channelLogger {
	return &channelLogger{
		Logger: btclog.Disabled,
		ch:     make(chan struct{}),
	}
}

func (l *channelLogger) Errorf(_ string, _ ...any) {
	close(l.ch)
}

func startTestMonitor(t *testing.T, errChan chan error,
	client *fakeRouterClient) *paymentsMonitor {

	t.Helper()

	silencePaymentLogger(t)

	monitor := newTestPaymentsMonitor(errChan, client)
	if err := monitor.start(); err != nil {
		t.Fatalf("start() failed: %v", err)
	}

	return monitor
}

// waitForRecv waits for the monitor goroutine to call Recv for the first
// time, so a test can rely on Recv being blocked before it proceeds.
func waitForRecv(t *testing.T, client *fakeRouterClient) {
	t.Helper()

	select {
	case <-client.stream.recvCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the payments monitor " +
			"to call Recv()")
	}
}

func stopWithTimeout(t *testing.T, monitor *paymentsMonitor) {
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

func sendPayment(t *testing.T, client *fakeRouterClient,
	payment *lnrpc.Payment) {

	t.Helper()

	select {
	case client.stream.payments <- payment:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the payments stream " +
			"to accept the payment")
	}
}

func recvErrChan(t *testing.T, errChan chan error) error {
	t.Helper()

	select {
	case err := <-errChan:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for an error on errChan")
	}

	return nil
}

type paymentsMetrics struct {
	succeededPayments float64
	failedPayments    float64
	succeededAttempts float64
	failedAttempts    float64
	paymentSamples    uint64
}

// readPaymentsMetrics registers the package metric collectors in a fresh
// registry, gathers them, and returns the current values. Metrics are
// package globals shared by every test, so tests must compare the values
// before and after a scenario rather than read an absolute value.
func readPaymentsMetrics(t *testing.T) paymentsMetrics {
	t.Helper()

	registry := prometheus.NewRegistry()
	registry.MustRegister(totalPayments, totalHTLCAttempts,
		paymentAttempts)

	families, err := registry.Gather()
	if err != nil {
		t.Fatalf("gather payments metrics: %v", err)
	}

	counters := map[string]float64{}
	var paymentSamples uint64

	for _, family := range families {
		name := family.GetName()

		if name == "lnd_payment_attempts_per_payment" {
			for _, metric := range family.GetMetric() {
				histogram := metric.GetHistogram()
				paymentSamples = histogram.GetSampleCount()
			}

			continue
		}

		for _, metric := range family.GetMetric() {
			var status string

			for _, label := range metric.GetLabel() {
				if label.GetName() == "status" {
					status = label.GetValue()
				}
			}

			value := metric.GetCounter().GetValue()
			counters[name+"."+status] = value
		}
	}

	paymentSucceeded := counters["lnd_total_payments.succeeded"]
	paymentFailed := counters["lnd_total_payments.failed"]
	attemptsSucceeded := counters["lnd_total_htlc_attempts.succeeded"]
	attemptsFailed := counters["lnd_total_htlc_attempts.failed"]

	out := paymentsMetrics{
		succeededPayments: paymentSucceeded,
		failedPayments:    paymentFailed,
		succeededAttempts: attemptsSucceeded,
		failedAttempts:    attemptsFailed,
		paymentSamples:    paymentSamples,
	}

	return out
}

func TestPaymentsMonitorStopUnblocksBlockedRecv(t *testing.T) {
	streamErr := errors.New("track payments stream failed")
	client := &fakeRouterClient{err: streamErr}
	errChan := make(chan error, 8)

	monitor := startTestMonitor(t, errChan, client)

	// Wait for the goroutine to be inside Recv(), so stop() is always
	// interrupting a blocked Recv() rather than racing one.
	waitForRecv(t, client)

	stopWithTimeout(t, monitor)

	select {
	case err := <-errChan:
		t.Fatalf("unexpected error on errChan: %v", err)
	default:
	}
}

func TestPaymentsMonitorDeliversStreamError(t *testing.T) {
	streamErr := errors.New("track payments stream failed")
	client := &fakeRouterClient{err: streamErr}
	errChan := make(chan error, 8)

	monitor := startTestMonitor(t, errChan, client)

	client.fail()

	select {
	case err := <-errChan:
		if !errors.Is(err, streamErr) {
			t.Fatalf("errChan error = %v, want %v", err, streamErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for stream error on errChan")
	}

	stopWithTimeout(t, monitor)
}

func TestPaymentsMonitorStopUnblocksFullErrChan(t *testing.T) {
	streamErr := errors.New("track payments stream failed")
	client := &fakeRouterClient{err: streamErr}
	filler1 := errors.New("filler 1")
	filler2 := errors.New("filler 2")
	errChan := make(chan error, 2)
	errChan <- filler1
	errChan <- filler2

	monitor := startTestMonitor(t, errChan, client)

	old := paymentLogger
	logger := newChannelLogger()
	paymentLogger = logger
	t.Cleanup(func() { paymentLogger = old })

	client.fail()

	select {
	case <-logger.ch:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for stream error log")
	}

	stopWithTimeout(t, monitor)

	got := recvErrChan(t, errChan)
	if !errors.Is(got, filler1) {
		t.Fatalf("errChan[0] = %v, want %v", got, filler1)
	}
	got = recvErrChan(t, errChan)
	if !errors.Is(got, filler2) {
		t.Fatalf("errChan[1] = %v, want %v", got, filler2)
	}

	select {
	case extra := <-errChan:
		t.Fatalf("unexpected error on errChan: %v", extra)
	default:
	}
}

func TestPaymentsMonitorDeliversPayments(t *testing.T) {
	errChan := make(chan error, 8)
	client := &fakeRouterClient{}
	before := readPaymentsMetrics(t)

	monitor := startTestMonitor(t, errChan, client)

	succeeded := &lnrpc.Payment{
		Status:      lnrpc.Payment_SUCCEEDED,
		PaymentHash: "succeeded-payment",
		Htlcs: []*lnrpc.HTLCAttempt{
			{}, {}, {},
		},
	}
	failed := &lnrpc.Payment{
		Status:      lnrpc.Payment_FAILED,
		PaymentHash: "failed-payment",
		Htlcs: []*lnrpc.HTLCAttempt{
			{},
		},
	}

	sendPayment(t, client, succeeded)
	sendPayment(t, client, failed)

	stopWithTimeout(t, monitor)

	after := readPaymentsMetrics(t)

	if after.succeededPayments-before.succeededPayments != 1 {
		t.Errorf("succeeded payments = %v, want +1 (before %v)",
			after.succeededPayments, before.succeededPayments)
	}
	if after.failedPayments-before.failedPayments != 1 {
		t.Errorf("failed payments = %v, want +1 (before %v)",
			after.failedPayments, before.failedPayments)
	}
	if after.succeededAttempts-before.succeededAttempts != 3 {
		t.Errorf("succeeded attempts = %v, want +3 (before %v)",
			after.succeededAttempts, before.succeededAttempts)
	}
	if after.failedAttempts-before.failedAttempts != 1 {
		t.Errorf("failed attempts = %v, want +1 (before %v)",
			after.failedAttempts, before.failedAttempts)
	}
	if after.paymentSamples-before.paymentSamples != 2 {
		t.Errorf("payment samples = %v, want +2 (before %v)",
			after.paymentSamples, before.paymentSamples)
	}

	select {
	case extra := <-errChan:
		t.Fatalf("unexpected error on errChan: %v", extra)
	default:
	}
}
