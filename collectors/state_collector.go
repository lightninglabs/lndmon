package collectors

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// StateCollector is a collector that publishes the time from lndmon
// starting until lnd reported SERVER_ACTIVE. This includes any time spent
// waiting for the wallet to be unlocked, and only reflects lnd's own startup
// when lndmon is started together with lnd.
type StateCollector struct {
	// programStartTime records a best-effort timestamp of when lndmon was
	// started.
	programStartTime time.Time

	// serverActiveTime records a best-effort timestamp of when lnd reported
	// SERVER_ACTIVE.
	serverActiveTime time.Time

	// timeToStartDesc is a gauge to track the time from lndmon starting
	// until lnd reported SERVER_ACTIVE.
	timeToStartDesc *prometheus.Desc
}

// NewStateCollector returns a new instance of the StateCollector.
func NewStateCollector(
	programStartTime time.Time,
	serverActiveTime time.Time) *StateCollector {

	return &StateCollector{
		timeToStartDesc: prometheus.NewDesc(
			"lnd_time_to_start_millisecs",
			"Time in milliseconds from lndmon starting until "+
				"lnd reported SERVER_ACTIVE.",
			nil,
			nil,
		),
		programStartTime: programStartTime,
		serverActiveTime: serverActiveTime,
	}
}

// Describe sends the super-set of all possible descriptors of metrics
// collected by this Collector to the provided channel and returns once the
// last descriptor has been sent.
//
// NOTE: Part of the prometheus.Collector interface.
func (s *StateCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- s.timeToStartDesc
}

// Collect is called by the Prometheus registry when collecting metrics.
//
// NOTE: Part of the prometheus.Collector interface.
func (s *StateCollector) Collect(ch chan<- prometheus.Metric) {
	// Emit nothing if either timestamp is zero. MonitoringConfig is
	// exported and callers can construct it without ServerActiveTime;
	// emitting a value would be meaningless.
	if s.programStartTime.IsZero() || s.serverActiveTime.IsZero() {
		return
	}

	timeToStartInMSecs := s.serverActiveTime.Sub(
		s.programStartTime,
	).Milliseconds()

	ch <- prometheus.MustNewConstMetric(
		s.timeToStartDesc,
		prometheus.GaugeValue,
		float64(timeToStartInMSecs),
	)
}
