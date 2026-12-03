package s3x

import (
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/ratelimit"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
)

// Retry policy for S3 endpoints under load.
//
// The SDK's standard retryer has a client-wide retry quota (a token bucket of 500,
// 5–14 tokens per retry). When a self-hosted S3 (MinIO, Ceph, Garage, …) is
// overloaded and answers many parallel requests with 503 SlowDown /
// ServiceUnavailable, that quota is used up within seconds and every further
// request fails immediately ("retry quota exceeded") instead of being retried –
// a backup then misses objects and metadata.
//
// blobfish keeps the standard retryer (all 5xx, throttling and connection errors
// are retried) but without the quota, with more attempts and a longer
// full-jitter exponential backoff (random 0…min(2^n s, 30 s)). Workers that are
// backing off send nothing, so the request rate against an overloaded endpoint
// drops on its own; concurrency is bounded by the job's parallelism.
// (The SDK's experimental adaptive mode was evaluated and rejected: after a burst
// of 503s it throttles the whole client down to ~0.5 requests/s.)
const (
	retryMaxAttempts = 10
	retryMaxBackoff  = 30 * time.Second
)

func newRetryer() aws.Retryer {
	return retry.NewStandard(func(o *retry.StandardOptions) {
		o.MaxAttempts = retryMaxAttempts
		o.MaxBackoff = retryMaxBackoff
		o.RateLimiter = ratelimit.None
	})
}
