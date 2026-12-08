//go:build s3test

package staffauth_test

// Opt-in: the same upload path against a real S3 API (the SeaweedFS of the Compose dev stack), with a
// large file that is interrupted mid-chunk and resumed. It is built only with the s3test tag, so a
// plain `go test ./...` has no skipped test (CI fails on any skip). `make test-upload-large` runs it with a 2 GiB file; `make test-upload-s3` with a small one.
//
//	RELAY_TEST_S3_ENDPOINT, RELAY_TEST_S3_BUCKET, RELAY_TEST_S3_ACCESS_KEY_ID, RELAY_TEST_S3_SECRET_ACCESS_KEY
//	RELAY_TEST_UPLOAD_BYTES (default 16 MiB)

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gracefulinfra/relay-api/internal/media"
	"github.com/gracefulinfra/relay-api/internal/media/mediatest"
)

const blockSize = 1 << 20

// block returns block i of the deterministic test file for seed: pseudo-random bytes, with an ID3 header
// at the start so the content sniffing accepts it.
func block(seed uint64, i int64) []byte {
	var key [32]byte
	binary.LittleEndian.PutUint64(key[:], seed)
	binary.LittleEndian.PutUint64(key[8:], uint64(i)) //nolint:gosec // block index is never negative
	b := make([]byte, blockSize)
	_, _ = rand.NewChaCha8(key).Read(b)
	if i == 0 {
		copy(b, "ID3\x04\x00\x00\x00\x00\x00\x00")
	}
	return b
}

// stream reads bytes [from, to) of the test file.
type stream struct {
	seed     uint64
	pos, end int64
	cur      []byte
	curIdx   int64
}

func newStream(seed uint64, from, to int64) *stream {
	return &stream{seed: seed, pos: from, end: to, curIdx: -1}
}

func (s *stream) Read(p []byte) (int, error) {
	if s.pos >= s.end {
		return 0, io.EOF
	}
	idx := s.pos / blockSize
	if idx != s.curIdx {
		s.cur, s.curIdx = block(s.seed, idx), idx
	}
	n := copy(p, s.cur[s.pos%blockSize:])
	n = int(min(int64(n), s.end-s.pos))
	s.pos += int64(n)
	return n, nil
}

func fileSum(t *testing.T, seed uint64, n int64) string {
	t.Helper()
	h := sha256.New()
	if _, err := io.Copy(h, newStream(seed, 0, n)); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// dropAfter is a request body that fails after n bytes, like a connection that dies mid-chunk.
type dropAfter struct {
	r io.Reader
	n int64
}

func (d *dropAfter) Read(p []byte) (int, error) {
	if d.n <= 0 {
		return 0, errors.New("connection reset by peer")
	}
	if int64(len(p)) > d.n {
		p = p[:d.n]
	}
	n, err := d.r.Read(p)
	d.n -= int64(n)
	return n, err
}

func TestLargeUploadResumesOnS3(t *testing.T) {
	endpoint := os.Getenv("RELAY_TEST_S3_ENDPOINT")
	if endpoint == "" {
		t.Skip("set RELAY_TEST_S3_ENDPOINT (see media_s3_test.go) to run against S3")
	}
	total := int64(16 << 20)
	if v := os.Getenv("RELAY_TEST_UPLOAD_BYTES"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		total = n
	}
	client, err := media.NewS3Client(t.Context(), media.S3Config{
		Endpoint: endpoint, Region: "us-east-1", Bucket: os.Getenv("RELAY_TEST_S3_BUCKET"),
		AccessKeyID: os.Getenv("RELAY_TEST_S3_ACCESS_KEY_ID"), SecretKey: os.Getenv("RELAY_TEST_S3_SECRET_ACCESS_KEY"), UsePathStyle: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	backend := media.NewS3Backend(client, os.Getenv("RELAY_TEST_S3_BUCKET"))
	chunk := int64(64 << 20)
	e := newEnvWith(t, backend, mediatest.Dir{}, media.Config{
		MaxUploadBytes: total, UploadTTL: time.Hour, MaxOpenUploads: 2, MaxChunkBytes: chunk, PublicURL: "https://api.test",
	})
	admin := e.admin("root")
	show := e.show(admin, "pod")
	ep := e.episodeIn(admin, show)

	seed := uint64(time.Now().UnixNano())
	want := fileSum(t, seed, total)
	start := time.Now()
	r := e.must(e.send(admin, "POST", "/episodes/"+ep+"/uploads", fmt.Sprintf(`{"role":"master","fileName":"big.mp3","bytes":%d,"mime":"audio/mpeg"}`, total), nil), http.StatusCreated)
	url, assetID := r.str(t, "uploadUrl"), r.str(t, "assetId")

	// First request: half a chunk, then the connection dies.
	half := min(chunk/2, total/2)
	e.patchStream(admin, url, 0, &dropAfter{r: newStream(seed, 0, total), n: half})
	off := e.offset(admin, url)
	t.Logf("interrupted: server holds %d of %d bytes (sent %d before the drop)", off, total, half)
	if off > half {
		t.Fatalf("server reports %d bytes, more than the %d sent", off, half)
	}
	for off < total {
		next := min(off+chunk, total)
		e.patchStream(admin, url, off, newStream(seed, off, next))
		got := e.offset(admin, url)
		if got != next {
			t.Fatalf("offset after chunk = %d, want %d", got, next)
		}
		off = got
	}
	e.finalizeAll()
	a := e.asset(admin, assetID).json(t)
	if a["processingState"] != "uploaded" || a["sha256"] != want {
		t.Fatalf("asset = %v, want sha256 %s", a, want)
	}
	key := fmt.Sprintf("masters/%s/%s/%s/v1/%s.mp3", show, ep, assetID, want)
	size, ok, err := backend.Objects.Size(t.Context(), key)
	if err != nil || !ok || size != total {
		t.Fatalf("master %s: size=%d ok=%v err=%v", key, size, ok, err)
	}
	if _, ok, _ := backend.Objects.Size(t.Context(), backend.IncomingKey("x")); ok {
		t.Fatal("unexpected incoming object")
	}
	t.Logf("%d bytes uploaded, resumed, verified in %s", total, time.Since(start).Round(time.Second))
	_ = backend.Objects.Delete(t.Context(), key) // leave the bucket as found
}

// patchStream sends one tus PATCH whose body is r, starting at offset. A body that fails part-way is a
// dropped connection; the response is whatever the server managed to answer.
func (e *env) patchStream(bearer, url string, offset int64, r io.Reader) *httptest.ResponseRecorder {
	e.t.Helper()
	req := httptest.NewRequestWithContext(context.Background(), http.MethodPatch, strings.TrimPrefix(url, "https://api.test"), r)
	req.RemoteAddr = "203.0.113.9:4444"
	req.Header.Set("Tus-Resumable", "1.0.0")
	req.Header.Set("Content-Type", "application/offset+octet-stream")
	req.Header.Set("Upload-Offset", strconv.FormatInt(offset, 10))
	req.Header.Set("Authorization", "Bearer "+bearer)
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	return rec
}
