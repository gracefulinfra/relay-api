# Jobs (P1-05)

`platform.jobs` is the durable record of one unit of background work. River (schema `river`, same database)
dispatches it; Argo Workflows runs it. The job ID is a UUIDv7: time-ordered like a ULID, and the contract's
`Id` type.

## Flow

1. A domain transaction writes an event (for media, `media.outbox`).
2. relay-worker's outbox relay, in **one** transaction, moves the asset to `probing`, inserts the job and its
   River dispatch, and marks the event published.
3. The dispatcher submits a Workflow from a named `WorkflowTemplate`. The name is
   `relay-{job id without dashes}-{attempt}`, so resubmitting conflicts and the existing workflow is adopted.
4. The workflow calls back, or the reconciler (every minute) reads the workflow.
5. If the job has outputs, a verify job re-reads each object and compares size and SHA-256. Only then does
   the job succeed and the owning module register the assets.

One `(subject, kind, input hash)` has at most one `queued` or `running` job (a unique index).

## Failures and retries

| What fails | What happens |
|---|---|
| A step inside the workflow | The template's `retryStrategy`. When the workflow fails, the job is `failed`. |
| Submission (API server down, forbidden) | River retries 5 times, then the job is `failed`. |
| Manifest rejected (400 or 422) | `failed` at once. |
| Callback lost | The reconciler completes the job from the workflow's phase. |
| Workflow deleted before reporting | `failed`. |

`GET /v0/jobs?state=failed` lists retry tasks. `POST /v0/jobs/{id}/retry` (producer or above on the show)
keeps the job ID and adds an attempt. Reports for earlier attempts are refused.

## What a WorkflowTemplate receives

| Parameter | Value |
|---|---|
| `job_id`, `attempt` | The job and attempt. |
| `outputs` | JSON array of `{name, key}` the workflow must write. |
| `callback_url` | Where to POST the result. |
| `callback_key`, `callback_expires` | This attempt's signing key and its expiry (Unix seconds). |
| other | Kind-specific; `probe` gets `input_key`, `input_sha256`, `input_bytes`, `role`; `encode_audio` gets `input_key`, `input_sha256`, `input_bytes`, `normalize`. |

### Callback

```sh
body='{"attempt":1,"status":"succeeded","outputs":[]}'   # or "failed", with "message"
sig=$(printf '%s' "$body" | openssl dgst -sha256 -hmac "$CALLBACK_KEY" -r | cut -d' ' -f1)
curl -fsS -X POST "$CALLBACK_URL" -H "Relay-Expires: $CALLBACK_EXPIRES" -H "Relay-Signature: $sig" -d "$body"
```

A callback may also carry `result`, a JSON object of facts about the run (a probe's format and duration), and a
failure may set `invalidMedia: true`: the input itself is unusable, so the job cannot be retried.

Each output is `{name, key, sha256, bytes}` and must match the requested names and keys exactly. `200` means
accepted (`applied: false` for a duplicate), `401` a bad or expired signature, `409` an old attempt.

A template with outputs must also publish the same array as the global output parameter `inventory`, which
the reconciler reads if the callback never arrives. A `result` is published the same way, as `result`.

The key is bound to job, attempt and expiry, and signs the whole body. It is visible to anyone who can read
Workflows in the media namespace.

## Configuration

| Variable | Used by | Meaning |
|---|---|---|
| `RELAY_ARGO_NAMESPACE` | worker | Turns dispatching on. Unset, upload events wait in the outbox. |
| `RELAY_ARGO_API_URL`, `RELAY_ARGO_TOKEN_FILE`, `RELAY_ARGO_CA_FILE` | worker | Default to the in-cluster values. |
| `RELAY_CALLBACK_URL` | worker | Base URL of relay-api's internal listener. |
| `RELAY_CALLBACK_SECRET` | api, worker | At least 32 characters, the same in both. |
| `RELAY_CALLBACK_TTL` | worker | Default `24h`. |
| `RELAY_INTERNAL_ADDR` | api | Default `:8081`. Serves only the callback. Never route it publicly. |
| `RELAY_S3_*` | worker | Needed to verify outputs. |

## Metrics

`relay_job_duration_seconds{kind,outcome}` (api and worker) and `relay_jobs{kind,state}` (worker).
