// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package scrubber

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// Metrics are the Prometheus metrics of runs. Make them with [NewMetrics],
// give them to runs in [Config.Metrics], and register [Metrics.Collectors].
// The counters increase during a run, so they show its progress.
type Metrics struct {
	phaseDuration  *prometheus.HistogramVec // phase
	opDuration     *prometheus.HistogramVec // service, op, result
	filterCapacity prometheus.Gauge
	actions        prometheus.Counter
	readUnits      prometheus.Counter
	reportBlobs    prometheus.Gauge
	deletedBlobs   prometheus.Counter
	deletedBytes   prometheus.Counter
}

// NewMetrics returns new metrics for runs.
func NewMetrics() *Metrics {
	return &Metrics{
		phaseDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "gocache_aws_scrubber_phase_duration_seconds",
			Help:    "wall time of the phases of scrubber runs, labeled by phase: scan (the table scan), sweep (reading the inventory report and deleting blobs), or run (a whole run)",
			Buckets: prometheus.ExponentialBuckets(1, 2, 16), // 1s to 9h
		}, []string{"phase"}),
		opDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "gocache_aws_scrubber_op_duration_seconds",
			Help:    "latency of the scrubber's S3 and DynamoDB calls (to first byte, for S3 GETs), labeled by service, op, and result (ok or error)",
			Buckets: []float64{0.001, 0.002, 0.005, 0.01, 0.02, 0.05, 0.1, 0.2, 0.5, 1, 2, 5, 10, 30},
		}, []string{"service", "op", "result"}),
		actions: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "gocache_aws_scrubber_scanned_actions_total",
			Help: "actions read by table scans",
		}),
		readUnits: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "gocache_aws_scrubber_scan_read_units_total",
			Help: "DynamoDB read capacity units that table scans consumed",
		}),
		reportBlobs: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "gocache_aws_scrubber_report_blobs",
			Help: "blobs in the inventory report of the last run, an upper bound of the referenced blobs to compare with gocache_aws_scrubber_filter_capacity_blobs",
		}),
		filterCapacity: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "gocache_aws_scrubber_filter_capacity_blobs",
			Help: "number of different referenced blobs that the Bloom filter of the current or last run holds with the configured false positive rate; the rate grows with more",
		}),
		deletedBlobs: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "gocache_aws_scrubber_deleted_blobs_total",
			Help: "blobs deleted",
		}),
		deletedBytes: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "gocache_aws_scrubber_deleted_bytes_total",
			Help: "stored bytes of the blobs deleted",
		}),
	}
}

// Collectors returns the metrics, for the caller to register.
func (m *Metrics) Collectors() []prometheus.Collector {
	return []prometheus.Collector{
		m.phaseDuration, m.opDuration, m.filterCapacity,
		m.actions, m.readUnits, m.reportBlobs, m.deletedBlobs, m.deletedBytes,
	}
}

// observePhase records the duration of a phase that started at start.
func (m *Metrics) observePhase(phase string, start time.Time) time.Duration {
	d := time.Since(start)
	m.phaseDuration.WithLabelValues(phase).Observe(d.Seconds())
	return d
}

// observeOp records the latency of one AWS call that started at start.
func (m *Metrics) observeOp(service, op string, err error, start time.Time) {
	result := "ok"
	if err != nil {
		result = "error"
	}
	m.opDuration.WithLabelValues(service, op, result).Observe(time.Since(start).Seconds())
}
