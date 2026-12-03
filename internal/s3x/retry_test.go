package s3x

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

// An overloaded S3 endpoint answers a burst of parallel requests with 503. With the
// SDK's default retry quota most requests failed fast ("retry quota exceeded");
// every request must eventually succeed instead.
func TestRetryOverloadedEndpoint(t *testing.T) {
	if testing.Short() {
		t.Skip("slow (real backoff)")
	}
	const workers, overloaded = 24, 150
	var n atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		i := n.Add(1)
		if i <= overloaded {
			code, msg := "SlowDown", "Please reduce your request rate"
			if i%2 == 0 {
				code, msg = "ServiceUnavailable", "Service Unavailable"
			}
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusServiceUnavailable)
			if r.Method != http.MethodHead {
				_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><Error><Code>` + code + `</Code><Message>` + msg + `</Message></Error>`))
			}
			return
		}
		w.Header().Set("Content-Type", "text/plain")
		w.Header().Set("Content-Length", "3")
		w.Header().Set("ETag", `"abc"`)
		w.Header().Set("Last-Modified", time.Now().UTC().Format(http.TimeFormat))
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	cl, err := NewClient(Conn{Endpoint: srv.URL, Region: "us-east-1", AccessKey: "test", SecretKey: "test", PathStyle: true})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	var wg sync.WaitGroup
	var failed atomic.Int64
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for k := 0; k < 4; k++ {
				if _, err := cl.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String("bucket"), Key: aws.String("obj")}); err != nil {
					failed.Add(1)
					t.Logf("worker %d: %v", w, err)
				}
			}
		}(w)
	}
	wg.Wait()
	if f := failed.Load(); f > 0 {
		t.Fatalf("%d of %d requests failed despite retries", f, workers*4)
	}
	if n.Load() <= overloaded {
		t.Fatalf("server saw only %d requests", n.Load())
	}
}
