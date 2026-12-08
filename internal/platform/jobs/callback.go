package jobs

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/google/uuid"

	"github.com/gracefulinfra/relay-api/internal/platform/problem"
)

// CallbackPath is served on the internal listener only, never through the public gateway.
const CallbackPath = "POST /internal/jobs/{jobId}/complete"

// Callback headers.
const (
	HeaderExpires   = "Relay-Expires"
	HeaderSignature = "Relay-Signature"
)

// Signer authenticates callbacks. Each attempt gets its own key, derived from the master secret and bound
// to the job, the attempt and an expiry. The workflow signs the whole request body with that key, which
// binds the output inventory too. A leaked key can report on one attempt of one job until it expires.
type Signer struct {
	Secret []byte
	TTL    time.Duration
}

// AttemptKey returns the hex key for one attempt. It is a string so a shell step can use it directly:
// `openssl dgst -sha256 -hmac "$KEY"`.
func (s Signer) AttemptKey(jobID uuid.UUID, attempt int32, expires int64) string {
	mac := hmac.New(sha256.New, s.Secret)
	mac.Write([]byte("relay-callback-v1\n" + jobID.String() + "\n" + strconv.Itoa(int(attempt)) + "\n" + strconv.FormatInt(expires, 10)))
	return hex.EncodeToString(mac.Sum(nil))
}

// Sign returns the signature of body under an attempt key.
func Sign(attemptKey string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(attemptKey))
	mac.Write(body)
	return hex.EncodeToString(mac.Sum(nil))
}

type callbackBody struct {
	Attempt int32      `json:"attempt"`
	Status  string     `json:"status"` // succeeded | failed
	Outputs []Artifact `json:"outputs"`
	Message string     `json:"message"`
	// Result is optional facts about the run; InvalidMedia marks a failure no retry can fix.
	Result       json.RawMessage `json:"result"`
	InvalidMedia bool            `json:"invalidMedia"`
}

const maxCallbackBody = 1 << 20

// Callback returns the completion endpoint. Register it at CallbackPath.
func (s *Service) Callback() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, err := uuid.Parse(r.PathValue("jobId"))
		if err != nil {
			problem.Write(w, r, problem.NotFound("No such job."))
			return
		}
		raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxCallbackBody))
		if err != nil {
			problem.Write(w, r, problem.BadRequest("The body could not be read or is too large."))
			return
		}
		var body callbackBody
		if err := json.Unmarshal(raw, &body); err != nil {
			problem.Write(w, r, problem.Unauthorized())
			return
		}
		expires, err := strconv.ParseInt(r.Header.Get(HeaderExpires), 10, 64)
		want := Sign(s.Signer.AttemptKey(id, body.Attempt, expires), raw)
		if err != nil || len(s.Signer.Secret) == 0 || time.Now().Unix() > expires ||
			!hmac.Equal([]byte(want), []byte(r.Header.Get(HeaderSignature))) {
			problem.Write(w, r, problem.Unauthorized())
			return
		}
		if body.Status != StateSucceeded && body.Status != StateFailed {
			problem.Write(w, r, problem.BadRequest(`status must be "succeeded" or "failed".`))
			return
		}
		applied, err := s.Complete(r.Context(), id, Report{Attempt: body.Attempt, Succeeded: body.Status == StateSucceeded,
			Outputs: body.Outputs, Message: body.Message,
			Result: body.Result, InvalidMedia: body.InvalidMedia})
		switch {
		case errors.Is(err, ErrNoJob):
			problem.Write(w, r, problem.NotFound("No such job."))
		case errors.Is(err, ErrStaleAttempt):
			problem.Write(w, r, problem.Conflict("The job has been retried since this attempt."))
		case err != nil:
			s.Log.ErrorContext(r.Context(), "job callback", slog.String("job_id", id.String()), slog.Any("error", err))
			problem.Write(w, r, problem.Internal())
		default:
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]bool{"applied": applied})
		}
	})
}
