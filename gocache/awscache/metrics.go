// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package awscache

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// metrics are the Prometheus metrics of one [Cache]. They're per Cache, not
// package globals, so a process (or test) can have several; callers register
// them with [Cache.Collectors].
type metrics struct {
	opDuration      *prometheus.HistogramVec // service, op, result
	getDuration     *prometheus.HistogramVec // storage, type
	putDuration     *prometheus.HistogramVec // storage, type
	objectBytes     *prometheus.HistogramVec // op
	getRespBytes    *prometheus.CounterVec   // storage
	putBodyBytes    *prometheus.CounterVec   // storage
	activeGets      prometheus.Gauge
	activePuts      prometheus.Gauge
	danglingActions prometheus.Counter
	corruptBlobs    prometheus.Counter
	poolFallbacks   *prometheus.CounterVec
	blobUploads     prometheus.Counter
	blobUploadBytes prometheus.Counter
	blobSkips       *prometheus.CounterVec // how
	spoolBytes      *prometheus.GaugeVec   // where
	spoolBlocked    prometheus.Counter
	atimeQueued     prometheus.Counter
	atimeDropped    prometheus.Counter
	atimeBumps      prometheus.Counter
	atimeErrs       prometheus.Counter
}

var latencyBuckets = []float64{0.001, 0.002, 0.005, 0.01, 0.02, 0.05, 0.1, 0.2, 0.5, 1, 2, 5, 10, 30}

func newMetrics() *metrics {
	return &metrics{
		opDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "gocache_aws_op_duration_seconds",
			Help:    "latency of S3 and DynamoDB calls (to first byte, for S3 GETs), labeled by service, op, and result (ok, miss, cond for a failed condition, or error)",
			Buckets: latencyBuckets,
		}, []string{"service", "op", "result"}),
		getDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "gocache_aws_get_duration_seconds",
			Help:    "wall time of each cache get, labeled by storage (inline, blobserver, s3, or none) and type (hit, miss, or error)",
			Buckets: latencyBuckets,
		}, []string{"storage", "type"}),
		putDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "gocache_aws_put_duration_seconds",
			Help:    "wall time of each cache put, labeled by storage (inline, s3, dup, or none) and type (put, dup, or error)",
			Buckets: latencyBuckets,
		}, []string{"storage", "type"}),
		objectBytes: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "gocache_aws_object_bytes",
			Help:    "uncompressed sizes of objects returned by get hits and stored by puts, labeled by op",
			Buckets: prometheus.ExponentialBuckets(64, 4, 13), // 64B to 1GiB
		}, []string{"op"}),
		getRespBytes: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "gocache_aws_get_response_bytes_total",
			Help: "body bytes sent in get hit responses, as sent (lz4-compressed if the client accepts lz4), labeled by storage (inline, blobserver, or s3)",
		}, []string{"storage"}),
		putBodyBytes: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "gocache_aws_put_body_bytes_total",
			Help: "body bytes received in puts that weren't duplicates, as clients send them (uncompressed), labeled by storage (inline or s3)",
		}, []string{"storage"}),
		activeGets: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "gocache_aws_active_gets",
			Help: "currently pending gets",
		}),
		activePuts: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "gocache_aws_active_puts",
			Help: "currently pending puts",
		}),
		danglingActions: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "gocache_aws_dangling_actions_total",
			Help: "gets whose action referenced a blob missing from S3 (e.g. deleted by the scrubber), served as misses",
		}),
		corruptBlobs: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "gocache_aws_corrupt_blobs_total",
			Help: "gets whose entry or blob was bad (wrong size, doesn't decompress, or doesn't match its SHA-256); a miss if found before the response headers, else a short response that the client discards; should be zero",
		}),
		poolFallbacks: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "gocache_aws_blob_server_fallbacks_total",
			Help: "blob gets that went to S3 because the blob server didn't have the blob or failed, labeled by reason: miss (not on the server), down (recently unreachable), or error",
		}, []string{"reason"}),
		blobUploads: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "gocache_aws_blob_uploads_total",
			Help: "blobs uploaded to S3",
		}),
		blobUploadBytes: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "gocache_aws_blob_upload_bytes_total",
			Help: "lz4-compressed bytes uploaded to S3",
		}),
		blobSkips: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "gocache_aws_blob_upload_skips_total",
			Help: "puts of blob-sized objects whose blob was already in S3, so not uploaded; labeled by how that was known: known (this process saw it recently), blobserver (a blob server has it), or head (S3 HeadObject)",
		}, []string{"how"}),
		spoolBytes: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "gocache_aws_spool_reserved_bytes",
			Help: "bytes reserved by in-flight puts buffering objects, labeled by where (mem or disk)",
		}, []string{"where"}),
		spoolBlocked: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "gocache_aws_spool_blocked_total",
			Help: "puts that had to wait for disk spool capacity",
		}),
		atimeQueued: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "gocache_aws_atime_bumps_queued_total",
			Help: "access time bumps enqueued",
		}),
		atimeDropped: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "gocache_aws_atime_bumps_dropped_total",
			Help: "access time bumps dropped because the queue was full or the cache was closing",
		}),
		atimeBumps: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "gocache_aws_atime_bumps_total",
			Help: "access time bumps written (including conditional no-ops)",
		}),
		atimeErrs: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "gocache_aws_atime_bump_errors_total",
			Help: "access time bumps that failed",
		}),
	}
}

func (m *metrics) collectors() []prometheus.Collector {
	return []prometheus.Collector{
		m.opDuration, m.getDuration, m.putDuration, m.objectBytes,
		m.getRespBytes, m.putBodyBytes,
		m.activeGets, m.activePuts, m.danglingActions, m.corruptBlobs,
		m.poolFallbacks,
		m.blobUploads, m.blobUploadBytes, m.blobSkips, m.spoolBytes,
		m.spoolBlocked, m.atimeQueued, m.atimeDropped, m.atimeBumps,
		m.atimeErrs,
	}
}

// observeOp records the latency of one AWS call that started at start.
func (m *metrics) observeOp(service, op, result string, start time.Time) {
	m.opDuration.WithLabelValues(service, op, result).Observe(time.Since(start).Seconds())
}
