// Package s3x builds S3 clients for configured connections and implements a
// checksum-verified multipart uploader used for restores.
package s3x

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

// Conn holds decrypted connection parameters. It must never be logged.
type Conn struct {
	Endpoint      string
	Region        string
	AccessKey     string
	SecretKey     string
	PathStyle     bool
	SkipTLSVerify bool
	CAPEM         string
	CompatMode    bool
}

// String hides credentials if a Conn is accidentally formatted.
func (c Conn) String() string { return fmt.Sprintf("s3conn(%s)", c.Endpoint) }

// GoString hides credentials if a Conn is accidentally formatted with %#v.
func (c Conn) GoString() string { return c.String() }

// ValidateEndpoint checks a user supplied endpoint URL.
func ValidateEndpoint(ep string) error {
	if ep == "" {
		return nil // AWS default endpoint resolution
	}
	u, err := url.Parse(ep)
	if err != nil {
		return fmt.Errorf("ungültige Endpoint-URL: %w", err)
	}
	if u.Scheme != "https" && u.Scheme != "http" {
		return errors.New("Endpoint muss mit https:// (oder http://) beginnen")
	}
	if u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return errors.New("Endpoint darf nur Schema, Host, Port und optional Pfad enthalten")
	}
	return nil
}

// ValidBucketName performs a basic S3 bucket name check.
func ValidBucketName(n string) bool {
	if len(n) < 3 || len(n) > 63 {
		return false
	}
	for _, r := range n {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-' || r == '.' || r == '_' || r >= 'A' && r <= 'Z') {
			return false
		}
	}
	return true
}

// NewClient creates an S3 client for the connection.
func NewClient(c Conn) (*s3.Client, error) {
	if err := ValidateEndpoint(c.Endpoint); err != nil {
		return nil, err
	}
	tlsCfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if c.CAPEM != "" {
		pool, err := x509.SystemCertPool()
		if err != nil || pool == nil {
			pool = x509.NewCertPool()
		}
		if !pool.AppendCertsFromPEM([]byte(c.CAPEM)) {
			return nil, errors.New("CA-Zertifikat (PEM) konnte nicht gelesen werden")
		}
		tlsCfg.RootCAs = pool
	}
	if c.SkipTLSVerify {
		tlsCfg.InsecureSkipVerify = true //nolint:gosec // explicit, per-connection opt-in shown as warning in the GUI
	}
	tr := &http.Transport{
		Proxy:           http.ProxyFromEnvironment,
		DialContext:     (&net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSClientConfig: tlsCfg,
		// HTTP/1.1: one request per connection. With HTTP/2 many parallel GETs share one
		// TCP connection, and a proxy resetting it (or cancelling streams) breaks all of them.
		ForceAttemptHTTP2:     false,
		MaxIdleConns:          256,
		MaxIdleConnsPerHost:   128,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: 2 * time.Minute,
		ExpectContinueTimeout: 1 * time.Second,
	}
	region := c.Region
	if region == "" {
		region = "us-east-1"
	}
	opts := s3.Options{
		Region:       region,
		Credentials:  aws.NewCredentialsCache(credentials.NewStaticCredentialsProvider(c.AccessKey, c.SecretKey, "")),
		HTTPClient:   &http.Client{Transport: tr},
		UsePathStyle: c.PathStyle,
		Retryer:      newRetryer(),
	}
	if c.Endpoint != "" {
		opts.BaseEndpoint = aws.String(strings.TrimRight(c.Endpoint, "/"))
	}
	if c.CompatMode {
		// Many S3-compatible stores reject the SDK's default flexible checksums.
		opts.RequestChecksumCalculation = aws.RequestChecksumCalculationWhenRequired
		opts.ResponseChecksumValidation = aws.ResponseChecksumValidationWhenRequired
	}
	return s3.New(opts), nil
}

// ListBuckets lists bucket names visible to the credentials.
func ListBuckets(ctx context.Context, cl *s3.Client) ([]string, error) {
	out, err := cl.ListBuckets(ctx, &s3.ListBucketsInput{})
	if err != nil {
		return nil, err
	}
	var names []string
	for _, b := range out.Buckets {
		names = append(names, aws.ToString(b.Name))
	}
	sort.Strings(names)
	return names, nil
}

// TestBucket checks that a bucket is reachable and listable.
func TestBucket(ctx context.Context, cl *s3.Client, bucket string) error {
	_, err := cl.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String(bucket), MaxKeys: aws.Int32(1)})
	return err
}

// FriendlyError shortens SDK errors for display (never includes credentials).
func FriendlyError(err error) string {
	if err == nil {
		return ""
	}
	s := err.Error()
	if i := strings.Index(s, "api error "); i >= 0 {
		return s[i+len("api error "):]
	}
	if len(s) > 400 {
		s = s[:400] + "…"
	}
	return s
}
