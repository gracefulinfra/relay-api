// Command relay-api serves the Relay HTTP API (/v0) and the ops endpoints (/healthz, /readyz,
// /metrics) on a separate port.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"

	"golang.org/x/sync/errgroup"

	"github.com/gracefulinfra/relay-api/api"
	"github.com/gracefulinfra/relay-api/internal/catalog"
	"github.com/gracefulinfra/relay-api/internal/media"
	"github.com/gracefulinfra/relay-api/internal/platform/access"
	"github.com/gracefulinfra/relay-api/internal/platform/app"
	"github.com/gracefulinfra/relay-api/internal/platform/health"
	"github.com/gracefulinfra/relay-api/internal/platform/idempotency"
	"github.com/gracefulinfra/relay-api/internal/platform/jobs"
	"github.com/gracefulinfra/relay-api/internal/platform/server"
	"github.com/gracefulinfra/relay-api/internal/platform/staffauth"
)

const name = "relay-api"

func main() { app.Main(name, run) }

func run(ctx context.Context, args []string) error {
	a, done, err := app.Start(ctx, name, args, os.Stdout)
	if done || err != nil {
		return err
	}
	defer a.Close()
	c := a.Config
	if len(a.Args) > 0 {
		return subcommand(ctx, a, os.Stdout)
	}

	issuer, jwksURL, audience, err := c.StaffAuth()
	if err != nil {
		return err
	}
	authn, err := staffauth.NewAuthenticator(ctx, staffauth.OIDCConfig{Issuer: issuer, JWKSURL: jwksURL, Audience: audience}, a.Pool, a.Logger)
	if err != nil {
		return err
	}
	policy, err := staffauth.PolicyFromContract()
	if err != nil {
		return err
	}
	acc := &access.Service{Pool: a.Pool}
	cat := &catalog.Service{Pool: a.Pool, Grants: acc}
	acc.ShowExists = cat.ShowExists
	resolvers := map[string]staffauth.ShowResolver{
		"seasonId": cat.ShowForSeason, "episodeId": cat.ShowForEpisode, "revisionId": cat.ShowForRevision,
	}
	authz := &staffauth.Authorizer{Policy: policy, Pool: a.Pool, Log: a.Logger, Resolvers: resolvers}

	// Uploads (P1-04) need object storage. Without RELAY_S3_ENDPOINT the upload operations answer 501.
	var med *media.Service
	var finalizer *media.Finalizer
	mounts := map[string]http.Handler{}
	if c.S3Endpoint != "" {
		client, err := media.NewS3Client(ctx, media.S3Config{Endpoint: c.S3Endpoint, Region: c.S3Region, Bucket: c.S3Bucket,
			AccessKeyID: c.S3AccessKeyID, SecretKey: c.S3SecretAccessKey, UsePathStyle: c.S3PathStyle})
		if err != nil {
			return err
		}
		backend := media.NewS3Backend(client, c.S3Bucket)
		med = &media.Service{Pool: a.Pool, Episodes: cat, Config: media.Config{
			MaxUploadBytes: c.MaxUploadBytes, UploadTTL: c.UploadTTL, MaxOpenUploads: c.MaxOpenUploads,
			MaxChunkBytes: c.MaxUploadChunkBytes, PublicURL: c.PublicURL,
		}}
		resolvers["assetId"] = med.ShowForAsset
		finalizer = media.NewFinalizer(med, backend, a.Logger)
		uploads, err := media.NewUploads(med, backend, authz, finalizer.Kick, a.Logger)
		if err != nil {
			return err
		}
		mounts[media.UploadsPath] = uploads
		if c.S3ApplyLifecycle {
			if err := media.ApplyLifecycle(ctx, client, c.S3Bucket, 7); err != nil {
				return fmt.Errorf("apply bucket lifecycle: %w", err)
			}
		}
	}

	// Jobs (P1-05): list and retry on the public API; completion callbacks on the internal listener.
	inserter, err := jobs.NewInsertClient(a.Pool, a.Logger)
	if err != nil {
		return err
	}
	jobSvc := &jobs.Service{Pool: a.Pool, River: inserter, Log: a.Logger, Metrics: jobs.NewMetrics(a.Telemetry.Registry), Grants: acc,
		Kinds: media.JobKinds(cat.AudioSettings), Signer: jobs.Signer{Secret: []byte(c.CallbackSecret), TTL: c.CallbackTTL}}
	resolvers["jobId"] = jobSvc.ShowForJob

	checks, err := a.ReadinessChecks()
	if err != nil {
		return err
	}
	handler := server.New(&api.Server{Access: acc, Catalog: cat, Media: med, Jobs: jobSvc}, server.Options{
		Pool:          a.Pool,
		Logger:        a.Logger,
		Registerer:    a.Telemetry.Registry,
		Authenticator: authn,
		Authorizer:    authz,
		Idempotency: idempotency.Options{
			TTL: c.IdempotencyTTL, LockTimeout: c.IdempotencyLockTimeout, MaxBody: c.MaxRequestBody, Logger: a.Logger,
		},
		CORSOrigins: c.CORSAllowedOrigins,
		Mounts:      mounts,
	})

	g, ctx := errgroup.WithContext(ctx)
	if finalizer != nil {
		g.Go(func() error { return finalizer.Run(ctx) })
	}
	if c.CallbackSecret != "" {
		internal := http.NewServeMux()
		internal.Handle(jobs.CallbackPath, jobSvc.Callback())
		g.Go(func() error {
			return app.Serve(ctx, app.Server(c.InternalAddr, internal, a.Logger), c.ShutdownTimeout)
		})
	}
	g.Go(func() error {
		return app.Serve(ctx, app.Server(c.HTTPAddr, handler, a.Logger), c.ShutdownTimeout)
	})
	g.Go(func() error {
		return app.Serve(ctx, app.Server(c.OpsAddr, health.Handler(a.Telemetry.Registry, checks...), a.Logger), c.ShutdownTimeout)
	})
	return g.Wait()
}

// subcommand runs the one-shot administrative commands: `relay-api bootstrap-admin --subject <sub>`.
func subcommand(ctx context.Context, a *app.App, out *os.File) error {
	if a.Args[0] != "bootstrap-admin" {
		return fmt.Errorf("unknown command %q (known: bootstrap-admin)", a.Args[0])
	}
	fs := flag.NewFlagSet("bootstrap-admin", flag.ContinueOnError)
	subject := fs.String("subject", "", "the person's OIDC subject (sub claim); they must have signed in once")
	issuer := fs.String("issuer", a.Config.OIDCIssuer, "the OIDC issuer (default RELAY_OIDC_ISSUER)")
	if err := fs.Parse(a.Args[1:]); err != nil {
		return err
	}
	if *subject == "" || *issuer == "" {
		return errors.New("bootstrap-admin needs --subject and an issuer (--issuer or RELAY_OIDC_ISSUER)")
	}
	id, err := access.Bootstrap(ctx, a.Pool, *issuer, *subject)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(out, "staff user %s is now the network admin; bootstrap-admin is disabled\n", id)
	return err
}
