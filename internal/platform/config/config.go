// Package config loads process configuration from environment variables into a typed struct and
// validates it at startup. Secret fields carry the `secret:"true"` tag and are redacted by Redacted.
package config

import (
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"reflect"
	"strings"
	"time"

	"github.com/caarlos0/env/v11"
)

// Config is shared by relay-api, relay-worker, and relay-migrate. Each binary uses the fields it needs.
type Config struct {
	// HTTPAddr serves the API (/v0). It is the only port the Gateway routes to.
	HTTPAddr string `env:"RELAY_HTTP_ADDR" envDefault:":8080" json:"httpAddr"`
	// OpsAddr serves /healthz, /readyz, and /metrics. It is never routed through the Gateway.
	OpsAddr string `env:"RELAY_OPS_ADDR" envDefault:":9090" json:"opsAddr"`

	DatabaseURL      string        `env:"RELAY_DATABASE_URL,required,notEmpty" secret:"true" json:"databaseUrl"`
	DBMaxConns       int32         `env:"RELAY_DB_MAX_CONNS" envDefault:"10" json:"dbMaxConns"`
	DBConnectTimeout time.Duration `env:"RELAY_DB_CONNECT_TIMEOUT" envDefault:"5s" json:"dbConnectTimeout"`

	LogLevel slog.Level `env:"RELAY_LOG_LEVEL" envDefault:"info" json:"logLevel"`

	// CORSAllowedOrigins is the allow-list of browser origins (the admin app). Empty disables CORS.
	CORSAllowedOrigins []string `env:"RELAY_CORS_ALLOWED_ORIGINS" envSeparator:"," json:"corsAllowedOrigins"`

	// IdempotencyTTL is how long a stored Idempotency-Key response is replayed (OpenAPI v0: 24 hours).
	IdempotencyTTL time.Duration `env:"RELAY_IDEMPOTENCY_TTL" envDefault:"24h" json:"idempotencyTtl"`
	// IdempotencyLockTimeout bounds how long a request waits for a concurrent request with the same key.
	IdempotencyLockTimeout time.Duration `env:"RELAY_IDEMPOTENCY_LOCK_TIMEOUT" envDefault:"5s" json:"idempotencyLockTimeout"`
	// MaxRequestBody caps request bodies on the JSON API. Uploads use tus (P1-04), not this path.
	MaxRequestBody int64 `env:"RELAY_MAX_REQUEST_BODY" envDefault:"1048576" json:"maxRequestBody"`

	// OIDCIssuer is the exact issuer of the relay-staff Keycloak realm. relay-api refuses to start without
	// it (see StaffAuth); relay-worker and relay-migrate do not use it.
	OIDCIssuer string `env:"RELAY_OIDC_ISSUER" json:"oidcIssuer"`
	// OIDCJWKSURL is where the signing keys are fetched. Empty means the Keycloak path under the issuer.
	OIDCJWKSURL string `env:"RELAY_OIDC_JWKS_URL" json:"oidcJwksUrl"`
	// OIDCAudience is the audience (the relay-api client) every staff token must carry.
	OIDCAudience string `env:"RELAY_OIDC_AUDIENCE" envDefault:"relay-api" json:"oidcAudience"`

	// S3Endpoint is the private media bucket's S3 API. relay-api serves uploads only when it is set.
	S3Endpoint        string `env:"RELAY_S3_ENDPOINT" json:"s3Endpoint"`
	S3Region          string `env:"RELAY_S3_REGION" envDefault:"us-east-1" json:"s3Region"`
	S3Bucket          string `env:"RELAY_S3_BUCKET" envDefault:"relay-media" json:"s3Bucket"`
	S3AccessKeyID     string `env:"RELAY_S3_ACCESS_KEY_ID" secret:"true" json:"s3AccessKeyId"`
	S3SecretAccessKey string `env:"RELAY_S3_SECRET_ACCESS_KEY" secret:"true" json:"s3SecretAccessKey"`
	S3PathStyle       bool   `env:"RELAY_S3_PATH_STYLE" envDefault:"true" json:"s3PathStyle"`
	// S3ApplyLifecycle makes relay-api set the bucket lifecycle (abort incomplete multipart uploads after
	// 7 days) at startup. It replaces the bucket's lifecycle configuration; leave it off when relay-infra owns it.
	S3ApplyLifecycle bool `env:"RELAY_S3_APPLY_LIFECYCLE" json:"s3ApplyLifecycle"`

	// PublicURL is the externally visible origin of the API; upload URLs are built from it.
	PublicURL string `env:"RELAY_PUBLIC_URL" envDefault:"http://localhost:8080" json:"publicUrl"`
	// MaxUploadBytes caps one upload's declared size. Finalization copies the object with one S3 call, so
	// the ceiling is S3's 5 GiB single-copy limit.
	MaxUploadBytes int64 `env:"RELAY_MAX_UPLOAD_BYTES" envDefault:"5368709120" json:"maxUploadBytes"`
	// UploadTTL is how long an unfinished upload stays resumable.
	UploadTTL time.Duration `env:"RELAY_UPLOAD_TTL" envDefault:"168h" json:"uploadTtl"`
	// MaxOpenUploads caps one user's unfinished uploads.
	MaxOpenUploads int `env:"RELAY_MAX_OPEN_UPLOADS" envDefault:"5" json:"maxOpenUploads"`
	// MaxUploadChunkBytes caps the body of one tus PATCH.
	MaxUploadChunkBytes int64 `env:"RELAY_MAX_UPLOAD_CHUNK_BYTES" envDefault:"134217728" json:"maxUploadChunkBytes"`

	// The job system (P1-05). ArgoNamespace turns dispatching on in relay-worker; without it, upload events
	// wait in the outbox.
	ArgoNamespace string `env:"RELAY_ARGO_NAMESPACE" json:"argoNamespace"`
	ArgoAPIURL    string `env:"RELAY_ARGO_API_URL" envDefault:"https://kubernetes.default.svc" json:"argoApiUrl"`
	ArgoTokenFile string `env:"RELAY_ARGO_TOKEN_FILE" envDefault:"/var/run/secrets/kubernetes.io/serviceaccount/token" json:"argoTokenFile"`
	ArgoCAFile    string `env:"RELAY_ARGO_CA_FILE" envDefault:"/var/run/secrets/kubernetes.io/serviceaccount/ca.crt" json:"argoCaFile"`
	// CallbackURL is the base URL workflows use to reach relay-api's internal listener.
	CallbackURL string `env:"RELAY_CALLBACK_URL" json:"callbackUrl"`
	// CallbackSecret signs the per-attempt callback keys; relay-api and relay-worker share it.
	CallbackSecret string        `env:"RELAY_CALLBACK_SECRET" secret:"true" json:"callbackSecret"`
	CallbackTTL    time.Duration `env:"RELAY_CALLBACK_TTL" envDefault:"24h" json:"callbackTtl"`
	// InternalAddr serves the callback endpoint when CallbackSecret is set. Never route it publicly.
	InternalAddr string `env:"RELAY_INTERNAL_ADDR" envDefault:":8081" json:"internalAddr"`

	ShutdownTimeout time.Duration `env:"RELAY_SHUTDOWN_TIMEOUT" envDefault:"20s" json:"shutdownTimeout"`

	// TracesExporter is "otlp" (OTEL_EXPORTER_OTLP_* configure the endpoint) or "none".
	TracesExporter string `env:"OTEL_TRACES_EXPORTER" envDefault:"otlp" json:"tracesExporter"`
	// OTLPEndpoint is read by the OTel SDK itself; it is listed here so --print-config shows it.
	OTLPEndpoint string `env:"OTEL_EXPORTER_OTLP_ENDPOINT" json:"otlpEndpoint"`
}

// Load parses the environment and validates the result.
func Load() (Config, error) {
	var c Config
	if err := env.Parse(&c); err != nil {
		return Config{}, friendly(err)
	}
	if err := c.Validate(); err != nil {
		return Config{}, err
	}
	return c, nil
}

// Validate checks cross-field and format rules env parsing cannot express.
func (c Config) Validate() error {
	var errs []error
	u, err := url.Parse(c.DatabaseURL)
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") || u.Host == "" {
		errs = append(errs, errors.New("RELAY_DATABASE_URL must be a postgres:// URL with a host"))
	}
	if c.DBMaxConns < 2 {
		errs = append(errs, errors.New("RELAY_DB_MAX_CONNS must be at least 2"))
	}
	for _, o := range c.CORSAllowedOrigins {
		ou, err := url.Parse(o)
		if o == "*" || err != nil || (ou.Scheme != "https" && ou.Scheme != "http") || ou.Host == "" || ou.Path != "" {
			errs = append(errs, fmt.Errorf("RELAY_CORS_ALLOWED_ORIGINS: %q is not an origin (scheme://host[:port]); wildcards are not allowed", o))
		}
	}
	if c.IdempotencyTTL < time.Hour {
		errs = append(errs, errors.New("RELAY_IDEMPOTENCY_TTL must be at least 1h"))
	}
	if c.IdempotencyLockTimeout <= 0 {
		errs = append(errs, errors.New("RELAY_IDEMPOTENCY_LOCK_TIMEOUT must be positive"))
	}
	if c.MaxRequestBody <= 0 {
		errs = append(errs, errors.New("RELAY_MAX_REQUEST_BODY must be positive"))
	}
	for name, v := range map[string]string{"RELAY_OIDC_ISSUER": c.OIDCIssuer, "RELAY_OIDC_JWKS_URL": c.OIDCJWKSURL} {
		if v == "" {
			continue
		}
		if u, err := url.Parse(v); err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.User != nil {
			errs = append(errs, fmt.Errorf("%s must be an http(s) URL without credentials", name))
		}
	}
	if c.MaxUploadBytes < 1 || c.MaxUploadBytes > 5<<30 {
		errs = append(errs, errors.New("RELAY_MAX_UPLOAD_BYTES must be between 1 and 5368709120 (5 GiB)"))
	}
	if c.UploadTTL < time.Hour {
		errs = append(errs, errors.New("RELAY_UPLOAD_TTL must be at least 1h"))
	}
	if c.MaxOpenUploads < 1 {
		errs = append(errs, errors.New("RELAY_MAX_OPEN_UPLOADS must be at least 1"))
	}
	if c.MaxUploadChunkBytes < 1<<20 {
		errs = append(errs, errors.New("RELAY_MAX_UPLOAD_CHUNK_BYTES must be at least 1 MiB"))
	}
	if c.CallbackSecret != "" && len(c.CallbackSecret) < 32 {
		errs = append(errs, errors.New("RELAY_CALLBACK_SECRET must be at least 32 characters"))
	}
	if c.CallbackTTL < time.Minute {
		errs = append(errs, errors.New("RELAY_CALLBACK_TTL must be at least 1m"))
	}
	if c.ArgoNamespace != "" {
		u, err := url.Parse(c.CallbackURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || c.CallbackSecret == "" {
			errs = append(errs, errors.New("RELAY_ARGO_NAMESPACE needs RELAY_CALLBACK_URL (http or https) and RELAY_CALLBACK_SECRET"))
		}
	}
	if c.TracesExporter != "otlp" && c.TracesExporter != "none" {
		errs = append(errs, errors.New(`OTEL_TRACES_EXPORTER must be "otlp" or "none"`))
	}
	return errors.Join(errs...)
}

// StaffAuth returns the settings relay-api needs to validate staff tokens, or an error naming what is
// missing. The JWKS URL defaults to Keycloak's certs endpoint under the issuer.
func (c Config) StaffAuth() (issuer, jwksURL, audience string, err error) {
	if c.OIDCIssuer == "" {
		return "", "", "", errors.New("RELAY_OIDC_ISSUER is required for relay-api")
	}
	jwksURL = c.OIDCJWKSURL
	if jwksURL == "" {
		jwksURL = strings.TrimRight(c.OIDCIssuer, "/") + "/protocol/openid-connect/certs"
	}
	return c.OIDCIssuer, jwksURL, c.OIDCAudience, nil
}

// Redacted returns the config as a map for --print-config, with every secret field replaced. A URL
// keeps its shape and loses only its password, so the output still shows where it points.
func (c Config) Redacted() map[string]any {
	out := map[string]any{}
	v := reflect.ValueOf(c)
	t := v.Type()
	for i := range t.NumField() {
		f := t.Field(i)
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		val := v.Field(i).Interface()
		if f.Tag.Get("secret") == "true" {
			val = redact(fmt.Sprint(val))
		} else if d, ok := val.(time.Duration); ok {
			val = d.String()
		} else if l, ok := val.(slog.Level); ok {
			val = l.String()
		}
		out[name] = val
	}
	return out
}

func redact(s string) string {
	if s == "" {
		return ""
	}
	if u, err := url.Parse(s); err == nil && u.Scheme != "" && u.Host != "" {
		if _, has := u.User.Password(); has {
			u.User = url.UserPassword(u.User.Username(), "REDACTED")
		}
		q := u.Query()
		for k := range q {
			if strings.Contains(strings.ToLower(k), "password") {
				q.Set(k, "REDACTED")
			}
		}
		u.RawQuery = q.Encode()
		return u.String()
	}
	return "REDACTED"
}

// friendly names the environment variable in parse errors (the library names the struct field).
func friendly(err error) error {
	var agg env.AggregateError
	if !errors.As(err, &agg) {
		return fmt.Errorf("config: %w", err)
	}
	t := reflect.TypeFor[Config]()
	var out []error
	for _, e := range agg.Errors {
		var pe env.ParseError
		if errors.As(e, &pe) {
			if f, ok := t.FieldByName(pe.Name); ok {
				name, _, _ := strings.Cut(f.Tag.Get("env"), ",")
				out = append(out, fmt.Errorf("%s: %w", name, pe.Err))
				continue
			}
		}
		out = append(out, e)
	}
	return fmt.Errorf("config: %w", errors.Join(out...))
}
