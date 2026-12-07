package collectors

import (
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// TestStateCollectorTimeToStart verifies that the state collector emits
// exactly one metric, named lnd_time_to_start_millisecs, with the value
// equal to the time from program start to SERVER_ACTIVE.
func TestStateCollectorTimeToStart(t *testing.T) {
	programStartTime := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	serverActiveTime := programStartTime.Add(1500 * time.Millisecond)

	collector := NewStateCollector(programStartTime, serverActiveTime)

	registry := prometheus.NewRegistry()
	registry.MustRegister(collector)

	families, err := registry.Gather()
	if err != nil {
		t.Fatalf("gather state collector metrics: %v", err)
	}

	if len(families) != 1 {
		t.Fatalf("expected exactly one metric family, got %d",
			len(families))
	}

	family := families[0]

	if family.GetName() != "lnd_time_to_start_millisecs" {
		t.Fatalf("expected metric family lnd_time_to_start_millisecs, "+
			"got %s", family.GetName())
	}

	metrics := family.GetMetric()

	if len(metrics) != 1 {
		t.Fatalf("expected exactly one metric, got %d", len(metrics))
	}

	if got := metrics[0].GetGauge().GetValue(); got != 1500 {
		t.Fatalf("expected gauge value 1500, got %v", got)
	}
}

// TestStateCollectorZeroTimestamps verifies that the state collector emits
// no metrics when either timestamp is the zero time, since the metric would
// be meaningless in that case.
func TestStateCollectorZeroTimestamps(t *testing.T) {
	programStartTime := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	serverActiveTime := programStartTime.Add(1500 * time.Millisecond)

	testCases := []struct {
		name             string
		programStartTime time.Time
		serverActiveTime time.Time
	}{
		{
			name:             "zero serverActiveTime",
			programStartTime: programStartTime,
			serverActiveTime: time.Time{},
		},
		{
			name:             "zero programStartTime",
			programStartTime: time.Time{},
			serverActiveTime: serverActiveTime,
		},
	}

	for _, test := range testCases {
		t.Run(test.name, func(t *testing.T) {
			collector := NewStateCollector(
				test.programStartTime, test.serverActiveTime,
			)

			registry := prometheus.NewRegistry()
			registry.MustRegister(collector)

			families, err := registry.Gather()
			if err != nil {
				t.Fatalf("gather state collector metrics: %v",
					err)
			}

			if len(families) != 0 {
				t.Fatalf("expected no metric families, got %d",
					len(families))
			}
		})
	}
}
