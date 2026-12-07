package media

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	"github.com/tus/tusd/v2/pkg/s3store"
)

// IncomingPrefix is where tus writes unfinished and just-finished uploads. Nothing here is a master:
// the finalizer copies a verified object to its immutable key and deletes the incoming one.
const IncomingPrefix = "incoming/"

// S3Config locates the private media bucket.
type S3Config struct {
	Endpoint     string // empty means AWS
	Region       string
	Bucket       string
	AccessKeyID  string
	SecretKey    string
	UsePathStyle bool
}

// NewS3Client builds the S3 client. Credentials are static (from the secret mounted by External Secrets).
func NewS3Client(ctx context.Context, c S3Config) (*s3.Client, error) {
	if c.Bucket == "" {
		return nil, errors.New("media: S3 bucket is required")
	}
	opts := []func(*awsconfig.LoadOptions) error{awsconfig.WithRegion(c.Region)}
	if c.AccessKeyID != "" {
		opts = append(opts, awsconfig.WithCredentialsProvider(credentials.NewStaticCredentialsProvider(c.AccessKeyID, c.SecretKey, "")))
	}
	cfg, err := awsconfig.LoadDefaultConfig(ctx, opts...)
	if err != nil {
		return nil, fmt.Errorf("media: load S3 config: %w", err)
	}
	return s3.NewFromConfig(cfg, func(o *s3.Options) {
		if c.Endpoint != "" {
			o.BaseEndpoint = aws.String(c.Endpoint)
		}
		o.UsePathStyle = c.UsePathStyle
		// SeaweedFS and other S3-compatible stores do not all accept the SDK's default checksums.
		o.RequestChecksumCalculation = aws.RequestChecksumCalculationWhenRequired
		o.ResponseChecksumValidation = aws.ResponseChecksumValidationWhenRequired
	}), nil
}

// NewS3Backend wires tusd's S3 store and the object store to one bucket.
func NewS3Backend(client *s3.Client, bucket string) Backend {
	store := s3store.New(bucket, client)
	store.ObjectPrefix = IncomingPrefix
	return Backend{Tus: store, Objects: &S3Objects{Client: client, Bucket: bucket}, IncomingKey: s3IncomingKey(IncomingPrefix)}
}

// S3Objects implements ObjectStore on one bucket.
type S3Objects struct {
	Client *s3.Client
	Bucket string
}

// Open implements ObjectStore.
func (o *S3Objects) Open(ctx context.Context, key string) (io.ReadCloser, error) {
	out, err := o.Client.GetObject(ctx, &s3.GetObjectInput{Bucket: &o.Bucket, Key: &key})
	if err != nil {
		return nil, err
	}
	return out.Body, nil
}

// Size implements ObjectStore.
func (o *S3Objects) Size(ctx context.Context, key string) (int64, bool, error) {
	out, err := o.Client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: &o.Bucket, Key: &key})
	if err != nil {
		if isNotFound(err) {
			return 0, false, nil
		}
		return 0, false, err
	}
	return aws.ToInt64(out.ContentLength), true, nil
}

// Copy implements ObjectStore with one CopyObject call, so it is bounded by S3's 5 GiB limit (the
// upload size limit enforces it).
func (o *S3Objects) Copy(ctx context.Context, src, dst string) error {
	_, err := o.Client.CopyObject(ctx, &s3.CopyObjectInput{
		Bucket:     &o.Bucket,
		Key:        &dst,
		CopySource: aws.String(url.PathEscape(o.Bucket + "/" + src)),
	})
	return err
}

// Delete implements ObjectStore.
func (o *S3Objects) Delete(ctx context.Context, key string) error {
	_, err := o.Client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: &o.Bucket, Key: &key})
	if err != nil && !isNotFound(err) {
		return err
	}
	return nil
}

func isNotFound(err error) bool {
	var ae smithy.APIError
	if errors.As(err, &ae) {
		switch ae.ErrorCode() {
		case "NotFound", "NoSuchKey", "404":
			return true
		}
	}
	var re interface{ HTTPStatusCode() int }
	return errors.As(err, &re) && re.HTTPStatusCode() == http.StatusNotFound
}

// ApplyLifecycle sets the bucket's lifecycle so abandoned multipart uploads are aborted after abortDays
// and stray incoming objects expire (the finalizer normally deletes them). The conformance report
// (relay-infra/conformance/s3, case 09b) shows SeaweedFS supports both rules. It replaces the bucket's
// lifecycle configuration, so it must stay the only writer.
func ApplyLifecycle(ctx context.Context, client *s3.Client, bucket string, abortDays int32) error {
	_, err := client.PutBucketLifecycleConfiguration(ctx, &s3.PutBucketLifecycleConfigurationInput{
		Bucket: &bucket,
		LifecycleConfiguration: &types.BucketLifecycleConfiguration{Rules: []types.LifecycleRule{
			{
				ID:                             aws.String("abort-incomplete-multipart"),
				Status:                         types.ExpirationStatusEnabled,
				Filter:                         &types.LifecycleRuleFilter{Prefix: aws.String("")},
				AbortIncompleteMultipartUpload: &types.AbortIncompleteMultipartUpload{DaysAfterInitiation: aws.Int32(abortDays)},
			},
			{
				// Safety net for the incoming prefix only. Masters live under other prefixes and are never
				// expired by a lifecycle rule.
				ID:         aws.String("expire-stray-incoming"),
				Status:     types.ExpirationStatusEnabled,
				Filter:     &types.LifecycleRuleFilter{Prefix: aws.String(IncomingPrefix)},
				Expiration: &types.LifecycleExpiration{Days: aws.Int32(abortDays + 7)},
			},
		}},
	})
	return err
}
