package s3fs

import (
	"bytes"
	"context"
	"crypto/md5" //nolint:gosec
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Horizon-Labs-hlabs/blobfish/internal/s3x"
)

// A connection reset in the middle of a GET (as seen with proxies/load balancers in front
// of S3) must be resumed from the last byte instead of failing the object.
func TestReadResumesInterruptedTransfer(t *testing.T) {
	data := make([]byte, 3<<20)
	_, _ = rand.Read(data)
	sum := md5.Sum(data) //nolint:gosec
	etag := `"` + hex.EncodeToString(sum[:]) + `"`
	var gets atomic.Int64

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := gets.Add(1)
		if m := r.Header.Get("If-Match"); m != etag {
			w.WriteHeader(http.StatusPreconditionFailed)
			return
		}
		start := 0
		if rg := r.Header.Get("Range"); rg != "" {
			start, _ = strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(rg, "bytes="), "-"))
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, len(data)-1, len(data)))
		}
		body := data[start:]
		w.Header().Set("ETag", etag)
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		if start > 0 {
			w.WriteHeader(http.StatusPartialContent)
		}
		if n <= 2 { // the first two transfers break after 1 MiB
			_, _ = w.Write(body[:1<<20])
			w.(http.Flusher).Flush()
			conn, _, err := w.(http.Hijacker).Hijack()
			if err == nil {
				conn.Close()
			}
			return
		}
		_, _ = w.Write(body)
	}))
	defer srv.Close()

	cl, err := s3x.NewClient(s3x.Conn{Endpoint: srv.URL, Region: "us-east-1", AccessKey: "a", SecretKey: "b", PathStyle: true})
	if err != nil {
		t.Fatal(err)
	}
	o := &Options{Client: cl, Bucket: "bucket", Stats: &Stats{}, Logf: func(level, msg string) { t.Log(level, msg) }}
	f := &file{o: o, name: "obj", meta: &ObjMeta{Key: "obj", Size: int64(len(data)), ETag: etag}}
	rd, err := f.Open(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(rd)
	if err != nil {
		t.Fatalf("read failed despite resume: %v", err)
	}
	if !bytes.Equal(got, data) {
		t.Fatalf("data mismatch: got %d bytes", len(got))
	}
	if o.Stats.Resumed.Load() < 2 {
		t.Errorf("expected 2 resumed transfers, got %d", o.Stats.Resumed.Load())
	}
}
