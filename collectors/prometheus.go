package collectors

import (
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/lightninglabs/lndclient"
	"github.com/lightningnetwork/lnd/routing/route"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

var (
	// log configuration defaults.
	defaultLogFilename = "lndmon.log"
	defaultLogFileSize = 10
	defaultMaxLogFile  = 10
	defaultLndmonDir   = btcutil.AppDataDir("lndmon", false)
)

// PrometheusExporter is a metric exporter that exports relevant lnd metrics
// such as routing policies to track how Lightning fees change over time.
type PrometheusExporter struct {
	cfg *PrometheusConfig

	lnd *lndclient.LndServices

	monitoringCfg *MonitoringConfig

	htlcMonitor     *htlcMonitor
	paymentsMonitor *paymentsMonitor

	// server is the HTTP server that serves our metrics. It is created
	// by Start.
	server *exporterServer

	// collectors is the exporter's active set of collectors.
	collectors []prometheus.Collector

	// errChan is an error channel that we send errors on and receive
	// errors from.
	errChan chan error
}

// PrometheusConfig is the set of configuration data that specifies the
// listening address of the Prometheus server and configuration for lndmon logs.
type PrometheusConfig struct {
	// ListenAddr is the listening address that we should use to allow the
	// main Prometheus server to scrape our metrics.
	ListenAddr string `long:"listenaddr" description:"the interface we should listen on for prometheus"`

	// LogDir is the directory to log lndmon output.
	LogDir string `long:"logdir" description:"Directory to log output"`

	// MaxLogFiles is the maximum number of log files to keep (0 for no
	// rotation).
	MaxLogFiles int `long:"maxlogfiles" description:"Maximum log files to keep (0 for no rotation)"`

	// MaxLogFileSize is the maximum log file size in MB.
	MaxLogFileSize int `long:"maxlogfilesize" description:"Maximum log file size in MB"`
}

// MonitoringConfig contains information that specifies how to monitor the node.
type MonitoringConfig struct {
	// PrimaryNode is the pubkey of the primary node in primary-gateway
	// setups.
	PrimaryNode *route.Vertex

	// DisableGraph disables collection of graph metrics
	DisableGraph bool

	// DisableHtlc disables collection of HTLCs metrics
	DisableHtlc bool

	// DisablePayments disables collection of payment metrics
	DisablePayments bool

	// ProgramStartTime stores a best-effort estimate of when lnd/lndmon was
	// started.
	ProgramStartTime time.Time

	// ServerActiveTime stores a best-effort estimate of when lnd reported
	// SERVER_ACTIVE.
	ServerActiveTime time.Time
}

func DefaultConfig() *PrometheusConfig {
	return &PrometheusConfig{
		ListenAddr:     "localhost:9092",
		LogDir:         filepath.Join(defaultLndmonDir, "logs"),
		MaxLogFiles:    3,
		MaxLogFileSize: 10,
	}
}

// NewPrometheusExporter makes a new instance of the PrometheusExporter given
// the address to listen for Prometheus on and an lnd gRPC client.
func NewPrometheusExporter(cfg *PrometheusConfig, lnd *lndclient.LndServices,
	monitoringCfg *MonitoringConfig,
	quitChan chan struct{}) (*PrometheusExporter, error) {

	// Initialize logging before constructing any collectors. Some collectors
	// launch background goroutines that log on failure, so the package-global
	// Logger must be ready beforehand. A failure here is fatal: we return the
	// error so lndmon exits instead of running with collectors that would
	// dereference a nil Logger.
	if err := initLogRotator(
		filepath.Join(cfg.LogDir, defaultLogFilename),
		defaultLogFileSize, defaultMaxLogFile,
	); err != nil {
		return nil, err
	}

	// We have six collectors and a htlc monitor running, so we buffer our
	// error channel by 8 so that we do not need to consume all errors from
	// this channel (on the first one, we'll start shutting down, but a few
	// could arrive quickly in the case where lnd is shutting down).
	errChan := make(chan error, 8)

	htlcMonitor := newHtlcMonitor(lnd.Router, errChan)

	// Create payments monitor.
	paymentsMonitor := newPaymentsMonitor(lnd, errChan)

	chanCollector := NewChannelsCollector(
		lnd.Client, errChan, quitChan, monitoringCfg,
	)

	collectors := []prometheus.Collector{
		NewChainCollector(lnd.Client, errChan),
		chanCollector,
		NewWalletCollector(lnd, errChan),
		NewPeerCollector(lnd.Client, errChan),
		NewInfoCollector(lnd.Client, errChan),
		NewStateCollector(
			monitoringCfg.ProgramStartTime,
			monitoringCfg.ServerActiveTime,
		),
		NewWtClientCollector(lnd, errChan),
	}

	if !monitoringCfg.DisableHtlc {
		collectors = append(collectors, htlcMonitor.collectors()...)
	}

	if !monitoringCfg.DisablePayments {
		collectors = append(
			collectors, paymentsMonitor.collectors()...,
		)
	}

	if !monitoringCfg.DisableGraph {
		collectors = append(
			collectors, NewGraphCollector(lnd.Client, errChan),
		)
	}

	return &PrometheusExporter{
		cfg:             cfg,
		lnd:             lnd,
		monitoringCfg:   monitoringCfg,
		collectors:      collectors,
		htlcMonitor:     htlcMonitor,
		paymentsMonitor: paymentsMonitor,
		errChan:         errChan,
	}, nil
}

// Start registers all relevant metrics with the Prometheus library, then
// launches the HTTP server that Prometheus will hit to scrape our metrics.
func (p *PrometheusExporter) Start() error {
	Logger.Info("Starting Prometheus exporter...")
	if p.lnd == nil {
		return fmt.Errorf("cannot start PrometheusExporter without " +
			"backing Lightning node to pull metrics from")
	}

	// Next, we'll attempt to register all our metrics. If we fail to
	// register ANY metric, then we'll fail all together.
	if err := p.registerMetrics(); err != nil {
		return err
	}

	// Start the htlc monitor goroutine. This will subscribe to htlcs and
	// update all of our routing-related metrics.
	htlcStarted := false
	if !p.monitoringCfg.DisableHtlc {
		if err := p.htlcMonitor.start(); err != nil {
			return err
		}

		htlcStarted = true
	}

	// Start the payment monitor goroutine. This will subscribe to receive
	// update for all payments made by lnd and update our payments related
	// metrics.
	paymentsStarted := false
	if !p.monitoringCfg.DisablePayments {
		if err := p.paymentsMonitor.start(); err != nil {
			if htlcStarted {
				p.htlcMonitor.stop()
			}

			return err
		}

		paymentsStarted = true
	}

	// Finally, we'll start the HTTP server that Prometheus will use to
	// scrape our metrics. The server is bound synchronously, so a failure
	// here is reported to the caller and the monitors we started above are
	// undone before we return.
	errorLogger := log.New(
		os.Stdout, "promhttp",
		log.Ldate|log.Ltime|log.Lshortfile,
	)

	promHandler := promhttp.InstrumentMetricHandler(
		prometheus.DefaultRegisterer,
		promhttp.HandlerFor(
			prometheus.DefaultGatherer,
			promhttp.HandlerOpts{
				ErrorLog:      errorLogger,
				ErrorHandling: promhttp.ContinueOnError,
			},
		),
	)

	p.server = newExporterServer(
		p.cfg.ListenAddr, promHandler, p.errChan,
	)
	if err := p.server.start(); err != nil {
		if paymentsStarted {
			p.paymentsMonitor.stop()
		}

		if htlcStarted {
			p.htlcMonitor.stop()
		}

		return err
	}

	Logger.Info("Prometheus active! Listening on " + p.server.boundAddr())

	return nil
}

// Stop shuts down the prometheus exporter, waiting for all goroutines to
// exit before returning.
func (p *PrometheusExporter) Stop() {
	log.Println("Stopping Prometheus Exporter")
	if !p.monitoringCfg.DisableHtlc {
		p.htlcMonitor.stop()
	}

	if !p.monitoringCfg.DisablePayments {
		p.paymentsMonitor.stop()
	}

	// Shut down the HTTP server, waiting for the serving goroutine to
	// exit.
	if p.server != nil {
		p.server.stop()
	}
}

// Errors returns an error channel that any failures experienced by its
// collectors experience.
func (p *PrometheusExporter) Errors() <-chan error {
	return p.errChan
}

// registerMetrics iterates through all the registered collectors and attempts
// to register each one. If any of the collectors fail to register, then an
// error will be returned.
func (p *PrometheusExporter) registerMetrics() error {
	for _, collector := range p.collectors {
		err := prometheus.Register(collector)
		if err != nil {
			return err
		}
	}

	return nil
}

// exporterServer is an HTTP server that serves an http.Handler over a TCP
// listener. It owns the listener and the HTTP server that serves it, and
// reports unexpected serve failures to a sink.
type exporterServer struct {
	// addr is the address to listen on, e.g. "localhost:9092".
	addr string

	// handler is mounted at /metrics on the server's own mux.
	handler http.Handler

	// errSink is where unexpected serve failures are reported.
	errSink chan error

	// listener is the bound listener. It is nil until start succeeds.
	listener net.Listener

	// server is the HTTP server that serves the listener.
	server *http.Server

	// done is closed when stop is called so that a serve failure being
	// reported cannot block shutdown.
	done chan struct{}

	// wg tracks the serving goroutine.
	wg sync.WaitGroup

	// started is whether start has run.
	started bool
}

// newExporterServer creates an exporterServer for addr that serves handler
// at /metrics.
func newExporterServer(addr string, handler http.Handler,
	errSink chan error) *exporterServer {

	mux := http.NewServeMux()
	mux.Handle("/metrics", handler)

	return &exporterServer{
		addr:    addr,
		handler: mux,
		errSink: errSink,
	}
}

// boundAddr returns the address the server is bound to, or the empty string
// if it is not started.
func (s *exporterServer) boundAddr() string {
	if s.listener == nil {
		return ""
	}

	return s.listener.Addr().String()
}

// start binds addr and serves it in a background goroutine. An error is
// returned if the listener cannot be bound.
func (s *exporterServer) start() error {
	// An empty address means the default HTTP port, as it did with
	// http.ListenAndServe.
	addr := s.addr
	if addr == "" {
		addr = ":http"
	}

	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("failed to listen on %s: %w",
			addr, err)
	}

	s.serveListener(listener)

	return nil
}

// serveListener serves listener in a background goroutine.
func (s *exporterServer) serveListener(listener net.Listener) {
	s.listener = listener
	s.server = &http.Server{
		Handler: s.handler,
	}
	s.done = make(chan struct{})
	s.started = true

	s.wg.Add(1)
	go s.serve()
}

// reportErr sends err to the error sink if shutdown has not begun. The send
// is guarded by done so a full sink never blocks shutdown.
func (s *exporterServer) reportErr(err error) {
	select {
	case s.errSink <- err:
	case <-s.done:
	}
}

// serve runs until the server is shut down or fails, then reports unexpected
// failures to the error sink.
func (s *exporterServer) serve() {
	defer s.wg.Done()

	err := s.server.Serve(s.listener)
	if err == nil || errors.Is(err, http.ErrServerClosed) {
		return
	}

	// The server failed while running.
	s.reportErr(err)
}

// stop closes the listener and all connections immediately, then waits
// for the serving goroutine to exit. It does not wait for in-flight
// requests: the process is exiting and a blocked scrape handler must not
// delay shutdown.
func (s *exporterServer) stop() {
	if !s.started {
		return
	}

	s.started = false
	close(s.done)

	// Ignore the error. Close makes Serve return http.ErrServerClosed
	// immediately and does not wait for in-flight requests.
	_ = s.server.Close()

	s.wg.Wait()
}
