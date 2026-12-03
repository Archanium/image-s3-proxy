package s3

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"strings"
	"sync/atomic"
	"time"

	"image-proxy/internal/accesslog"
	"image-proxy/internal/types"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go/middleware"
)

type s3API interface {
	HeadObject(ctx context.Context, params *s3.HeadObjectInput, optFns ...func(*s3.Options)) (*s3.HeadObjectOutput, error)
	GetObject(ctx context.Context, params *s3.GetObjectInput, optFns ...func(*s3.Options)) (*s3.GetObjectOutput, error)
	PutObject(ctx context.Context, params *s3.PutObjectInput, optFns ...func(*s3.Options)) (*s3.PutObjectOutput, error)
}

// API is the subset of the SDK's S3 client that Client uses. Exported so
// other packages' tests can build a Client over a fake (NewFromAPI).
type API = s3API

// NewFromAPI returns a Client for bucket that talks to api. Production code
// uses NewClient; this is for tests that need a real Client (fallback,
// stats, timings) over a fake transport.
func NewFromAPI(api API, bucket string) *Client {
	return &Client{client: api, bucket: bucket}
}

type Client struct {
	client         s3API
	bucket         string
	fallbackClient *Client

	// timeout caps each S3 call until the response headers arrive
	// (GetObject, HeadObject, PutObject), SDK retries included.
	// bodyTimeout separately caps reading a GetObject body, so a large
	// original on a slow link is not cut off by the short call timeout.
	// Zero means no cap beyond the caller's context.
	timeout     time.Duration
	bodyTimeout time.Duration
}

// SetBodyTimeout caps reading the body of one GetObject response. Zero
// disables the cap. Set it on the fallback client too.
func (c *Client) SetBodyTimeout(d time.Duration) {
	c.bodyTimeout = d
}

// SetTimeout caps every S3 call this client makes. Zero disables the cap.
// The fallback client has its own timeout; set it there too.
func (c *Client) SetTimeout(d time.Duration) {
	c.timeout = d
}

// callContext derives the context for one S3 call.
func (c *Client) callContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if c.timeout > 0 {
		return context.WithTimeout(ctx, c.timeout)
	}
	return context.WithCancel(ctx)
}

func NewClient(ctx context.Context, bucket, region, accessKey, secretKey, endpoint string) (*Client, error) {
	var cfg aws.Config
	var err error

	opts := []func(*config.LoadOptions) error{
		config.WithRegion(region),
	}

	if accessKey != "" && secretKey != "" {
		log.Printf("Using static credentials with AccessKey: %s", accessKey)
		opts = append(opts, config.WithCredentialsProvider(credentials.NewStaticCredentialsProvider(accessKey, secretKey, "")))
	} else {
		log.Println("Using default credentials chain")
	}

	if endpoint != "" {
		log.Printf("Using custom S3 endpoint: %s", endpoint)
		resolver := aws.EndpointResolverWithOptionsFunc(func(service, region string, options ...interface{}) (aws.Endpoint, error) {
			return aws.Endpoint{
				URL:           endpoint,
				SigningRegion: region,
			}, nil
		})
		opts = append(opts, config.WithEndpointResolverWithOptions(resolver))
	}

	cfg, err = config.LoadDefaultConfig(ctx, opts...)
	if err != nil {
		return nil, fmt.Errorf("unable to load SDK config: %w", err)
	}

	log.Printf("Initialized S3 client for bucket: %s, region: %s", bucket, region)

	return &Client{
		client: s3.NewFromConfig(cfg, withAttemptCounter),
		bucket: bucket,
	}, nil
}

func (c *Client) SetFallback(fallback *Client) {
	c.fallbackClient = fallback
}

// isNotFound classifies an S3 error as "object does not exist".
//
// Strategy: prefer AWS SDK v2 typed errors (*types.NoSuchKey / *types.NotFound)
// which are the canonical signals on real AWS S3 endpoints. Some S3-compatible
// providers (Hetzner Object Storage among them) wrap the underlying response
// such that the typed error is not directly extractable; fall back to
// string-matching the rendered error text to preserve operational behavior
// against those providers.
func isNotFound(err error) bool {
	if err == nil {
		return false
	}
	var nsk *s3types.NoSuchKey
	var nf *s3types.NotFound
	if errors.As(err, &nsk) || errors.As(err, &nf) {
		return true
	}
	s := err.Error()
	return strings.Contains(s, "NoSuchKey") || strings.Contains(s, "NotFound")
}

func (c *Client) Exists(ctx context.Context, key string) (bool, error) {
	callCtx, cancel := c.callContext(ctx)
	defer cancel()
	_, err := c.client.HeadObject(callCtx, &s3.HeadObjectInput{
		Bucket: aws.String(c.bucket),
		Key:    aws.String(key),
	})
	if err != nil {
		if isNotFound(err) {
			// Check fallback if configured
			if c.fallbackClient != nil && types.FallbackAllowed(ctx) {
				log.Printf("Not found in primary bucket %s, checking fallback bucket %s for existence", c.bucket, c.fallbackClient.bucket)
				exists, fallbackErr := c.fallbackClient.Exists(ctx, key)
				// If not found in fallback with original key, try stripping the first prefix (clientId)
				if fallbackErr == nil && !exists {
					if parts := strings.SplitN(key, "/", 2); len(parts) > 1 {
						log.Printf("Not found in fallback with original key, checking fallback bucket %s for stripped key: %s", c.fallbackClient.bucket, parts[1])
						return c.fallbackClient.Exists(ctx, parts[1])
					}
				}
				return exists, fallbackErr
			}
			return false, nil
		}
		// Non-not-found errors propagate to the caller so they can be
		// classified at the server layer (logged vs. silently dropped).
		return false, err
	}
	return true, nil
}

// Get reads key. When the object is missing and a fallback client is set,
// it tries the fallback under the full key and then under the key with its
// first path segment (the client id) stripped; an object found there is
// copied back into this bucket.
//
// Every GetObject call is counted in the request's accesslog.Stats, and
// the fallback reads and the copy back are timed as their own phases
// (s3-get-fallback, s3-get-fallback-stripped, s3-put-fallback), so they
// are carved out of whichever phase the caller wrapped Get in.
func (c *Client) Get(ctx context.Context, key string) ([]byte, string, error) {
	log.Printf("Fetching from S3: bucket=%s, key=%s", c.bucket, key)
	data, contentType, err := c.getObject(ctx, key)
	if err == nil {
		return data, contentType, nil
	}
	if !isNotFound(err) || c.fallbackClient == nil || !types.FallbackAllowed(ctx) {
		if !isNotFound(err) {
			log.Printf("Failed to get object from S3: %v", err)
		}
		return nil, "", err
	}

	timings := accesslog.TimingsFromContext(ctx)
	log.Printf("Not found in primary bucket %s, trying fallback bucket %s", c.bucket, c.fallbackClient.bucket)
	fallbackErr := timings.Track("s3-get-fallback", func() error {
		var e error
		data, contentType, e = c.fallbackClient.Get(ctx, key)
		return e
	})

	// If not found in fallback with original key, try stripping the first prefix (clientId)
	if isNotFound(fallbackErr) {
		if parts := strings.SplitN(key, "/", 2); len(parts) > 1 {
			log.Printf("Not found in fallback bucket %s with original key, trying stripped key: %s", c.fallbackClient.bucket, parts[1])
			fallbackErr = timings.Track("s3-get-fallback-stripped", func() error {
				var e error
				data, contentType, e = c.fallbackClient.Get(ctx, parts[1])
				return e
			})
		}
	}

	if fallbackErr != nil {
		if isNotFound(fallbackErr) {
			return nil, "", fallbackErr
		}
		// The primary answered "not found"; only the legacy bucket failed.
		return nil, "", fmt.Errorf("%w: %v", types.ErrFallbackUnavailable, fallbackErr)
	}
	log.Printf("Found in fallback bucket, moving to primary bucket: %s", key)
	// Save it back to the primary bucket for future requests.
	// Failure here is logged but not propagated — the client
	// still gets the bytes we already have.
	if putErr := timings.Track("s3-put-fallback", func() error {
		return c.Put(ctx, key, data, contentType)
	}); putErr != nil {
		log.Printf("Warning: Failed to move object to primary bucket %s: %v", c.bucket, putErr)
	}
	return data, contentType, nil
}

// getObject makes one GetObject call against this client's bucket only,
// and records the call, its outcome and its SDK retries in the request's
// accesslog.Stats.
func (c *Client) getObject(ctx context.Context, key string) ([]byte, string, error) {
	stats := accesslog.StatsFromContext(ctx)

	// One cancellable context for the call and its body. A timer cancels
	// it: first after timeout, while waiting for the response; then, once
	// the headers are in, after bodyTimeout, while reading the body.
	callCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	var timedOut int32
	arm := func(d time.Duration) *time.Timer {
		if d <= 0 {
			return nil
		}
		return time.AfterFunc(d, func() {
			atomic.StoreInt32(&timedOut, 1)
			cancel()
		})
	}
	timeoutErr := func(err error, phase string, d time.Duration) error {
		if atomic.LoadInt32(&timedOut) == 1 {
			return fmt.Errorf("%w: S3 %s exceeded %s: %v", context.DeadlineExceeded, phase, d, err)
		}
		return err
	}

	timer := arm(c.timeout)
	var attempts int32
	output, err := c.client.GetObject(withAttemptCount(callCtx, &attempts), &s3.GetObjectInput{
		Bucket: aws.String(c.bucket),
		Key:    aws.String(key),
	})
	if timer != nil {
		timer.Stop()
	}
	if n := atomic.LoadInt32(&attempts); n > 1 {
		stats.AddS3Retries(int(n) - 1)
	}
	if err != nil {
		if isNotFound(err) {
			stats.CountS3Get(accesslog.S3GetNotFound)
		} else {
			stats.CountS3Get(accesslog.S3GetError)
		}
		return nil, "", timeoutErr(err, "GetObject", c.timeout)
	}
	defer output.Body.Close()

	if atomic.LoadInt32(&timedOut) == 0 {
		if t := arm(c.bodyTimeout); t != nil {
			defer t.Stop()
		}
	}
	data, err := io.ReadAll(output.Body)
	if err != nil {
		stats.CountS3Get(accesslog.S3GetError)
		return nil, "", timeoutErr(err, "body read", c.bodyTimeout)
	}
	stats.CountS3Get(accesslog.S3GetOK)

	contentType := ""
	if output.ContentType != nil {
		contentType = *output.ContentType
	}
	return data, contentType, nil
}

func (c *Client) Put(ctx context.Context, key string, data []byte, contentType string) error {
	log.Printf("Uploading to S3: bucket=%s, key=%s, contentType=%s", c.bucket, key, contentType)
	callCtx, cancel := c.callContext(ctx)
	defer cancel()
	_, err := c.client.PutObject(callCtx, &s3.PutObjectInput{
		Bucket:      aws.String(c.bucket),
		Key:         aws.String(key),
		Body:        bytes.NewReader(data),
		ContentType: aws.String(contentType),
	})
	return err
}

// attemptCountKey carries a per-call attempt counter through the SDK's
// middleware stack.
type attemptCountKey struct{}

func withAttemptCount(ctx context.Context, n *int32) context.Context {
	return context.WithValue(ctx, attemptCountKey{}, n)
}

// withAttemptCounter adds a middleware right after the SDK's retry
// middleware, so it runs once per attempt. It bumps the counter the
// caller put in the context (see getObject); calls without a counter are
// left alone.
func withAttemptCounter(o *s3.Options) {
	o.APIOptions = append(o.APIOptions, func(stack *middleware.Stack) error {
		return stack.Finalize.Insert(middleware.FinalizeMiddlewareFunc("ImageProxyAttemptCounter",
			func(ctx context.Context, in middleware.FinalizeInput, next middleware.FinalizeHandler) (middleware.FinalizeOutput, middleware.Metadata, error) {
				if n, ok := ctx.Value(attemptCountKey{}).(*int32); ok {
					atomic.AddInt32(n, 1)
				}
				return next.HandleFinalize(ctx, in)
			}), "Retry", middleware.After)
	})
}
