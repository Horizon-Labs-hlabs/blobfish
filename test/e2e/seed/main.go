// Command seed fills the e2e S3 server with sample buckets and objects.
package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"fmt"
	"os"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/Horizon-Labs-hlabs/blobfish/internal/s3x"
)

func main() {
	cl, err := s3x.NewClient(s3x.Conn{Endpoint: os.Getenv("S3_ENDPOINT"), Region: "us-east-1", AccessKey: "blobfishtestkey",
		SecretKey: "blobfish-test-secret-not-for-production", PathStyle: true})
	if err != nil {
		panic(err)
	}
	ctx := context.Background()
	for _, b := range []string{"produktion", "restore-ziel"} {
		_, _ = cl.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String(b)})
	}
	shared := make([]byte, 2<<20)
	_, _ = rand.Read(shared)
	put := func(key, ct string, data []byte) {
		_, err := cl.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("produktion"), Key: aws.String(key), Body: bytes.NewReader(data),
			ContentType: aws.String(ct), Metadata: map[string]string{"abteilung": "it"}})
		if err != nil {
			panic(err)
		}
	}
	for i := 0; i < 25; i++ {
		d := make([]byte, 256<<10)
		_, _ = rand.Read(d)
		put(fmt.Sprintf("rechnungen/2026/%02d/rechnung-%03d.pdf", i%12+1, i), "application/pdf", d)
	}
	put("bilder/logo.png", "image/png", shared)
	put("bilder/kopie/logo-kopie.png", "image/png", shared)
	put("berichte/q4.txt", "text/plain", bytes.Repeat([]byte("Quartalsbericht blobfish\n"), 4000))
	put("<script>alert(1)</script>.html", "text/html", []byte("<script>alert('xss')</script>"))
	fmt.Println("seeded")
}
