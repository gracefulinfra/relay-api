// Command relay-worker runs River job workers (same image as relay-api, different entrypoint) and
// serves the ops endpoints.
package main

import (
	"context"
	"errors"
	"os"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/gracefulinfra/relay-api/internal/catalog"
	"github.com/gracefulinfra/relay-api/internal/media"
	"github.com/gracefulinfra/relay-api/internal/platform/app"
	"github.com/gracefulinfra/relay-api/internal/platform/health"
	"github.com/gracefulinfra/relay-api/internal/platform/jobs"
)

const name = "relay-worker"

// maxWorkers keeps the laptop profile small.
const maxWorkers = 2

func main() { app.Main(name, run) }

func run(ctx context.Context, args []string) error {
	a, done, err := app.Start(ctx, name, args, os.Stdout)
	if done || err != nil {
		return err
	}
	defer a.Close()
	c := a.Config

	checks, err := a.ReadinessChecks()
	if err != nil {
		return err
	}
	svc, err := jobService(ctx, a)
	if err != nil {
		return err
	}
	client, err := jobs.NewClient(a.Pool, jobs.Options{Logger: a.Logger, Registerer: a.Telemetry.Registry, MaxWorkers: maxWorkers, Jobs: svc})
	if err != nil {
		return err
	}
	checks = append(checks, health.Check{Name: "river", Fn: func(context.Context) error {
		select {
		case <-client.Stopped():
			return errors.New("river client stopped")
		default:
			return nil
		}
	}})

	g, ctx := errgroup.WithContext(ctx)
	if svc.Argo != nil {
		outbox := &media.Outbox{Jobs: svc, Interval: 2 * time.Second, Log: a.Logger}
		g.Go(func() error { return outbox.Run(ctx) })
	} else {
		a.Logger.Warn("RELAY_ARGO_NAMESPACE is not set: upload events stay in the outbox and no workflows are submitted")
	}
	g.Go(func() error {
		// Start returns once the client runs; it stops when ctx ends, finishing running jobs first.
		if err := client.Start(ctx); err != nil {
			return err
		}
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), c.ShutdownTimeout)
		defer cancel()
		return client.Stop(sctx)
	})
	g.Go(func() error {
		return app.Serve(ctx, app.Server(c.OpsAddr, health.Handler(a.Telemetry.Registry, checks...), a.Logger), c.ShutdownTimeout)
	})
	return g.Wait()
}

// jobService wires the job system: the Argo client when a cluster is configured, and object storage for
// checking workflow outputs when S3 is.
func jobService(ctx context.Context, a *app.App) (*jobs.Service, error) {
	c := a.Config
	svc := &jobs.Service{Pool: a.Pool, Log: a.Logger, Metrics: jobs.NewMetrics(a.Telemetry.Registry),
		Kinds:  media.JobKinds((&catalog.Service{Pool: a.Pool}).AudioSettings),
		Signer: jobs.Signer{Secret: []byte(c.CallbackSecret), TTL: c.CallbackTTL}, CallbackURL: strings.TrimRight(c.CallbackURL, "/")}
	a.Telemetry.Registry.MustRegister(jobs.NewDepthCollector(a.Pool, a.Logger))
	if c.ArgoNamespace != "" {
		argo, err := jobs.NewKubeArgo(c.ArgoAPIURL, c.ArgoNamespace, c.ArgoTokenFile, c.ArgoCAFile)
		if err != nil {
			return nil, err
		}
		svc.Argo = argo
	}
	if c.S3Endpoint != "" {
		client, err := media.NewS3Client(ctx, media.S3Config{Endpoint: c.S3Endpoint, Region: c.S3Region, Bucket: c.S3Bucket,
			AccessKeyID: c.S3AccessKeyID, SecretKey: c.S3SecretAccessKey, UsePathStyle: c.S3PathStyle})
		if err != nil {
			return nil, err
		}
		svc.Objects = media.NewS3Backend(client, c.S3Bucket).Objects
	}
	return svc, nil
}
