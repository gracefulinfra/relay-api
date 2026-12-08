# Media uploads

The `media` module (`internal/media`, schema `media`) owns media asset versions and the resumable uploads
that create them (P1-04). Derived files, probing and renditions arrive with P1-05 and P1-06.

## One upload, start to finish (state machine §3)

1. **`POST /v0/episodes/{episodeId}/uploads`** (M1, producer or above) validates role, file name, declared
   size and MIME type, then records an `uploading` asset version and an upload row in the request
   transaction, and returns the tus URL `{RELAY_PUBLIC_URL}/v0/uploads/{assetId}`. It makes **no storage
   call**, so the transaction and the idempotency lock stay short.
2. **tus `HEAD`/`PATCH`** at `/v0/uploads/{assetId}` (`uploads.go` is tusd as a library). The first request
   creates the S3 multipart upload under `incoming/`. Creation, download and termination are not offered.
3. **Finalizer** (`finalize.go`, runs in relay-api until P1-05 moves it to the worker). When the last byte
   is stored it streams the object through SHA-256, checks size and content, writes the master once to its
   immutable key, and in **one transaction** moves the asset to `uploaded` (M2), writes the
   `media.asset.uploaded` outbox event, and finishes the upload. Only then is the incoming object deleted.
   P1-05 turns the event into the probe job (M5).

Master key: `masters/{show}/{episode}/{asset}/v{n}/{sha256}.{ext}` (artwork under `artwork/`).

## Rules and where they are enforced

| Rule | Mechanism |
| --- | --- |
| Every tus request is authorized against the **stored** upload owner and show, never client metadata | `Uploads.ServeHTTP`: the owner (or a network admin) who still holds producer on the stored show; the grant is read per request, so a revocation stops an upload in progress |
| Declared size is enforced; actual size is verified | upload created with the declared length (tusd refuses more); the finalizer rejects a stored size that differs |
| Over-size, wrong MIME type, content that is not audio or an image | `413`/`415` at creation; `rejected` with a problem after the bytes arrive (the declared MIME is untrusted, the first bytes are sniffed, the probe decides the format) |
| Concurrent uploads are bounded | `RELAY_MAX_OPEN_UPLOADS` per user (`429`); one PATCH body is capped at `RELAY_MAX_UPLOAD_CHUNK_BYTES` |
| One writer per upload across replicas | PostgreSQL advisory lock (`locker.go`); a second writer gets `423` and the client retries |
| Same bytes, same episode and role: stored once | unique index on `(episode_id, role, sha256)`; the second asset is `rejected` (`duplicate-upload`) and names the first |
| Masters are never overwritten | `Finalizer.publish` refuses an existing key with different bytes (`ErrMasterExists`); the asset row's identity, size, checksum and key are frozen by a trigger, and rows cannot be deleted |
| Finalization is idempotent and recoverable | the upload row is claimed with a lease; every step can repeat; a crash between the last byte and the completion record is found by the idle sweep; failures retry with backoff, then reject |
| Orphan cleanup cannot touch a referenced master | cleanup only ever touches `incoming/`; masters are under other prefixes |
| Abandoned uploads expire (M3) | `RELAY_UPLOAD_TTL`; the finalizer marks the asset `expired` and aborts the multipart upload; the bucket lifecycle rule (below) is the backstop |

## Configuration

`RELAY_S3_ENDPOINT` enables uploads (unset: the three media operations answer `501`).
`RELAY_S3_REGION`, `RELAY_S3_BUCKET` (default `relay-media`), `RELAY_S3_ACCESS_KEY_ID`,
`RELAY_S3_SECRET_ACCESS_KEY`, `RELAY_S3_PATH_STYLE`, `RELAY_PUBLIC_URL`, `RELAY_MAX_UPLOAD_BYTES` (at most
5 GiB: finalization copies with one S3 call), `RELAY_UPLOAD_TTL`, `RELAY_MAX_OPEN_UPLOADS`,
`RELAY_MAX_UPLOAD_CHUNK_BYTES`. `scripts/dev.sh` points relay-api at the Compose dev stack's SeaweedFS with
its `workflows` identity.

**Bucket lifecycle.** The S3 conformance report (case 09b) shows SeaweedFS supports aborting incomplete
multipart uploads, so no River cleanup job is needed. `RELAY_S3_APPLY_LIFECYCLE=true` makes relay-api set
two rules at startup (abort incomplete multipart uploads after 7 days; expire stray `incoming/` objects
after 14 days). It *replaces* the bucket's lifecycle configuration, so it is off by default: relay-infra
should own the rules (follow-up).

## Tests

- Default `go test`: `internal/platform/staffauth/media_test.go` runs the whole path (createUpload, tus,
  finalizer, database) against a directory-backed store: interrupt and resume with checksum verification,
  deduplication, master immutability, per-show authorization on every operation and every tus method,
  policy, expiry, database immutability, and a slow chunk against a real `http.Server` with a short
  `ReadTimeout`.
- `make test-upload-s3` (16 MiB) and `make test-upload-large` (**2 GiB**, about 2 minutes, needs about 6 GiB
  free) run the same flow against the dev stack's SeaweedFS through tusd's S3 store. They need only the
  `seaweedfs` and `seaweedfs-buckets` services of relay-infra's `compose/compose.yaml`.

## Audio pipeline (P1-06)

| Step | Job | Result |
| --- | --- | --- |
| Upload finishes | `probe` (`relay-probe`) | master `ready` with format, duration and bitrate, or `rejected` with the reason |
| Master `ready` | `encode_audio` (`audio-process`) | MP3, optional M4A (`aacRendition`), and waveform JSON |

Renditions are `media.assets` rows with `role=rendition` and `sourceAssetId` set, planned `queued` when the
probe succeeds and `ready` only after relay-worker has re-read each object and matched its size and SHA-256.
Keys are `renditions/{show}/{episode}/{masterAssetId}/v{n}/{file}`. A new master version adds the next version
to the same rendition lineages. `loudnessNormalization` and `aacRendition` are read when the probe succeeds.

A rejected master is final: upload a new version. A failed probe or encode for any other reason is retried
with `POST /v0/jobs/{id}/retry`. Artwork does not go through the pipeline.
