package s3x

import (
	"bytes"
	"context"
	"crypto/md5" //nolint:gosec // Content-MD5 is the S3 integrity header for compat mode, not a security primitive
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

const (
	minPartSize = 16 << 20
	maxParts    = 9000 // stay below the S3 limit of 10 000
)

// ObjectMeta is the metadata restored onto an object.
type ObjectMeta struct {
	ContentType        string
	CacheControl       string
	ContentDisposition string
	ContentEncoding    string
	ContentLanguage    string
	Expires            *time.Time
	UserMeta           map[string]string
	Tagging            string // URL-encoded tag set
}

// PutResult describes an uploaded object.
type PutResult struct {
	Size   int64
	SHA256 []byte
	ETag   string
}

// Uploader writes objects with end-to-end integrity checks:
//   - normal mode: x-amz-checksum-sha256 per request/part, verified by the server,
//   - compat mode: Content-MD5 per request/part (universally supported).
type Uploader struct {
	Client *s3.Client
	Compat bool
}

func partSizeFor(size int64) int64 {
	ps := int64(minPartSize)
	for size/ps >= maxParts {
		ps *= 2
	}
	return ps
}

// Put uploads r (exactly size bytes) to bucket/key.
func (u *Uploader) Put(ctx context.Context, bucket, key string, r io.Reader, size int64, meta ObjectMeta) (*PutResult, error) {
	full := sha256.New()
	tee := io.TeeReader(r, full)
	ps := partSizeFor(size)
	var res *PutResult
	var err error
	if size <= ps {
		res, err = u.putSingle(ctx, bucket, key, tee, size, meta)
	} else {
		res, err = u.putMultipart(ctx, bucket, key, tee, size, ps, meta)
	}
	if err != nil {
		return nil, err
	}
	res.SHA256 = full.Sum(nil)
	return res, nil
}

func (u *Uploader) putSingle(ctx context.Context, bucket, key string, r io.Reader, size int64, meta ObjectMeta) (*PutResult, error) {
	buf := make([]byte, size)
	if _, err := io.ReadFull(r, buf); err != nil {
		return nil, fmt.Errorf("read source: %w", err)
	}
	if err := expectEOF(r); err != nil {
		return nil, err
	}
	in := &s3.PutObjectInput{
		Bucket:        aws.String(bucket),
		Key:           aws.String(key),
		Body:          bytes.NewReader(buf),
		ContentLength: aws.Int64(size),
	}
	applyMetaPut(in, meta)
	if u.Compat {
		sum := md5.Sum(buf) //nolint:gosec // Content-MD5 header
		in.ContentMD5 = aws.String(base64.StdEncoding.EncodeToString(sum[:]))
	} else {
		sum := sha256.Sum256(buf)
		in.ChecksumAlgorithm = types.ChecksumAlgorithmSha256
		in.ChecksumSHA256 = aws.String(base64.StdEncoding.EncodeToString(sum[:]))
	}
	out, err := u.Client.PutObject(ctx, in)
	if err != nil {
		return nil, err
	}
	return &PutResult{Size: size, ETag: aws.ToString(out.ETag)}, nil
}

func (u *Uploader) putMultipart(ctx context.Context, bucket, key string, r io.Reader, size, ps int64, meta ObjectMeta) (res *PutResult, err error) {
	cin := &s3.CreateMultipartUploadInput{Bucket: aws.String(bucket), Key: aws.String(key)}
	applyMetaCreate(cin, meta)
	if !u.Compat {
		cin.ChecksumAlgorithm = types.ChecksumAlgorithmSha256
	}
	cout, err := u.Client.CreateMultipartUpload(ctx, cin)
	if err != nil {
		return nil, err
	}
	uploadID := cout.UploadId
	defer func() {
		if err != nil {
			// Abort with a fresh context so canceled runs do not leave orphaned parts behind.
			actx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			_, _ = u.Client.AbortMultipartUpload(actx, &s3.AbortMultipartUploadInput{Bucket: aws.String(bucket), Key: aws.String(key), UploadId: uploadID})
		}
	}()

	buf := make([]byte, ps)
	var parts []types.CompletedPart
	var done int64
	for pn := int32(1); done < size; pn++ {
		n := ps
		if size-done < n {
			n = size - done
		}
		if _, err = io.ReadFull(r, buf[:n]); err != nil {
			return nil, fmt.Errorf("read source: %w", err)
		}
		pin := &s3.UploadPartInput{
			Bucket:        aws.String(bucket),
			Key:           aws.String(key),
			UploadId:      uploadID,
			PartNumber:    aws.Int32(pn),
			Body:          bytes.NewReader(buf[:n]),
			ContentLength: aws.Int64(n),
		}
		cp := types.CompletedPart{PartNumber: aws.Int32(pn)}
		if u.Compat {
			sum := md5.Sum(buf[:n]) //nolint:gosec // Content-MD5 header
			pin.ContentMD5 = aws.String(base64.StdEncoding.EncodeToString(sum[:]))
		} else {
			sum := sha256.Sum256(buf[:n])
			pin.ChecksumAlgorithm = types.ChecksumAlgorithmSha256
			pin.ChecksumSHA256 = aws.String(base64.StdEncoding.EncodeToString(sum[:]))
			cp.ChecksumSHA256 = pin.ChecksumSHA256
		}
		pout, perr := u.Client.UploadPart(ctx, pin)
		if perr != nil {
			err = perr
			return nil, err
		}
		cp.ETag = pout.ETag
		parts = append(parts, cp)
		done += n
	}
	if err = expectEOF(r); err != nil {
		return nil, err
	}
	out, err := u.Client.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{
		Bucket:          aws.String(bucket),
		Key:             aws.String(key),
		UploadId:        uploadID,
		MultipartUpload: &types.CompletedMultipartUpload{Parts: parts},
	})
	if err != nil {
		return nil, err
	}
	return &PutResult{Size: size, ETag: aws.ToString(out.ETag)}, nil
}

func expectEOF(r io.Reader) error {
	var one [1]byte
	n, err := r.Read(one[:])
	if n > 0 {
		return errors.New("source is larger than expected size")
	}
	if err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	return nil
}

func applyMetaPut(in *s3.PutObjectInput, m ObjectMeta) {
	in.ContentType = strPtr(m.ContentType)
	in.CacheControl = strPtr(m.CacheControl)
	in.ContentDisposition = strPtr(m.ContentDisposition)
	in.ContentEncoding = strPtr(m.ContentEncoding)
	in.ContentLanguage = strPtr(m.ContentLanguage)
	in.Expires = m.Expires
	in.Metadata = m.UserMeta
	in.Tagging = strPtr(m.Tagging)
}

func applyMetaCreate(in *s3.CreateMultipartUploadInput, m ObjectMeta) {
	in.ContentType = strPtr(m.ContentType)
	in.CacheControl = strPtr(m.CacheControl)
	in.ContentDisposition = strPtr(m.ContentDisposition)
	in.ContentEncoding = strPtr(m.ContentEncoding)
	in.ContentLanguage = strPtr(m.ContentLanguage)
	in.Expires = m.Expires
	in.Metadata = m.UserMeta
	in.Tagging = strPtr(m.Tagging)
}

func strPtr(s string) *string {
	if s == "" {
		return nil
	}
	return aws.String(s)
}

// ReadbackSHA256 downloads an object and returns its SHA-256 and size (used for post-restore verification).
func ReadbackSHA256(ctx context.Context, cl *s3.Client, bucket, key string) ([]byte, int64, error) {
	out, err := cl.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
	if err != nil {
		return nil, 0, err
	}
	defer out.Body.Close()
	h := sha256.New()
	n, err := io.Copy(h, out.Body)
	if err != nil {
		return nil, 0, err
	}
	return h.Sum(nil), n, nil
}
