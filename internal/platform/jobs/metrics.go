package jobs

import (
	"context"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/gracefulinfra/relay-api/internal/platform/jobs/jobsdb"
)

// Metrics are the job series. Whichever process finishes a job observes its duration.
type Metrics struct {
	Duration *prometheus.HistogramVec
}

// NewMetrics registers the job metrics.
func NewMetrics(r prometheus.Registerer) *Metrics {
	m := &Metrics{Duration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "relay_job_duration_seconds",
		Help:    "Time from submission (or creation) to the final state, by kind and outcome.",
		Buckets: []float64{1, 5, 15, 60, 300, 900, 3600, 14400},
	}, []string{"kind", "outcome"})}
	r.MustRegister(m.Duration)
	return m
}

var depthDesc = prometheus.NewDesc("relay_jobs", "Jobs that are queued, running or failed, by kind and state.", []string{"kind", "state"}, nil)

// depthCollector reads queue depth at scrape time. Register it in one process only (the worker).
type depthCollector struct {
	pool *pgxpool.Pool
	log  *slog.Logger
}

// NewDepthCollector returns the queue-depth collector.
func NewDepthCollector(pool *pgxpool.Pool, log *slog.Logger) prometheus.Collector {
	return depthCollector{pool: pool, log: log}
}

// Describe implements prometheus.Collector.
func (depthCollector) Describe(ch chan<- *prometheus.Desc) { ch <- depthDesc }

// Collect implements prometheus.Collector.
func (c depthCollector) Collect(ch chan<- prometheus.Metric) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	rows, err := jobsdb.New(c.pool).CountJobs(ctx)
	if err != nil {
		c.log.Warn("count jobs", slog.Any("error", err))
		return
	}
	for _, r := range rows {
		ch <- prometheus.MustNewConstMetric(depthDesc, prometheus.GaugeValue, float64(r.Total), r.Kind, r.State)
	}
}
