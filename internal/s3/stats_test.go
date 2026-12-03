package s3

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"image-proxy/internal/accesslog"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
)

func statsCtx() (context.Context, *accesslog.Timings, *accesslog.Stats) {
	tm := accesslog.NewTimings()
	st := accesslog.NewStats()
	return accesslog.WithStats(accesslog.WithTimings(context.Background(), tm), st), tm, st
}

func okBody(b string) (*s3.GetObjectOutput, error) {
	return &s3.GetObjectOutput{Body: io.NopCloser(bytes.NewReader([]byte(b)))}, nil
}

// getByKey answers GetObject from a key → body map; unknown keys are
// NoSuchKey.
func getByKey(objects map[string]string) func(ctx context.Context, params *s3.GetObjectInput, optFns ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	return func(ctx context.Context, params *s3.GetObjectInput, optFns ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
		if b, ok := objects[*params.Key]; ok {
			return okBody(b)
		}
		return nil, &s3types.NoSuchKey{}
	}
}

func noopPut(ctx context.Context, params *s3.PutObjectInput, optFns ...func(*s3.Options)) (*s3.PutObjectOutput, error) {
	return &s3.PutObjectOutput{}, nil
}

func TestGet_Stats(t *testing.T) {
	tests := []struct {
		name            string
		primary         map[string]string
		fallback        map[string]string // nil = no fallback client
		primaryErr      error
		wantErr         bool
		wantCount       int
		wantNotFound    int
		wantErrCount    int
		wantPhases      []string
		wantAbsentPhase []string
	}{
		{
			name:            "hit in primary",
			primary:         map[string]string{"13/a.jpg": "x"},
			wantCount:       1,
			wantAbsentPhase: []string{"s3-get-fallback", "s3-get-fallback-stripped"},
		},
		{
			name:            "miss without fallback",
			primary:         map[string]string{},
			wantErr:         true,
			wantCount:       1,
			wantNotFound:    1,
			wantAbsentPhase: []string{"s3-get-fallback"},
		},
		{
			name:            "hit in fallback under the full key",
			primary:         map[string]string{},
			fallback:        map[string]string{"13/a.jpg": "x"},
			wantCount:       2,
			wantNotFound:    1,
			wantPhases:      []string{"s3-get-fallback", "s3-put-fallback"},
			wantAbsentPhase: []string{"s3-get-fallback-stripped"},
		},
		{
			name:         "hit in fallback under the stripped key",
			primary:      map[string]string{},
			fallback:     map[string]string{"a.jpg": "x"},
			wantCount:    3,
			wantNotFound: 2,
			wantPhases:   []string{"s3-get-fallback", "s3-get-fallback-stripped", "s3-put-fallback"},
		},
		{
			name:         "miss everywhere",
			primary:      map[string]string{},
			fallback:     map[string]string{},
			wantErr:      true,
			wantCount:    3,
			wantNotFound: 3,
			wantPhases:   []string{"s3-get-fallback", "s3-get-fallback-stripped"},
		},
		{
			name:         "primary error is not a not-found",
			primaryErr:   errors.New("connection reset"),
			wantErr:      true,
			wantCount:    1,
			wantErrCount: 1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pm := &mockS3API{getFunc: getByKey(tt.primary), putFunc: noopPut}
			if tt.primaryErr != nil {
				pm.getFunc = func(ctx context.Context, params *s3.GetObjectInput, optFns ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
					return nil, tt.primaryErr
				}
			}
			primary := &Client{client: pm, bucket: "primary"}
			if tt.fallback != nil {
				primary.SetFallback(&Client{client: &mockS3API{getFunc: getByKey(tt.fallback)}, bucket: "fallback"})
			}

			ctx, tm, st := statsCtx()
			_, _, err := primary.Get(ctx, "13/a.jpg")
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			got := st.Snapshot()
			if got.S3GetCount != tt.wantCount || got.S3GetNotFound != tt.wantNotFound || got.S3GetErr != tt.wantErrCount {
				t.Errorf("stats = %+v, want count=%d notfound=%d err=%d",
					got, tt.wantCount, tt.wantNotFound, tt.wantErrCount)
			}
			phases := tm.Phases()
			for _, p := range tt.wantPhases {
				if _, ok := phases[p]; !ok {
					t.Errorf("phase %q missing; got %v", p, phases)
				}
			}
			for _, p := range tt.wantAbsentPhase {
				if _, ok := phases[p]; ok {
					t.Errorf("phase %q should not be recorded; got %v", p, phases)
				}
			}
		})
	}
}

// TestGet_CountsSDKRetries runs a real SDK client against a local server
// that fails the first two attempts with 503, so the SDK retries twice.
func TestGet_CountsSDKRetries(t *testing.T) {
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&hits, 1) <= 2 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write([]byte("img"))
	}))
	defer srv.Close()

	c := &Client{bucket: "bucket"}
	c.client = s3.NewFromConfig(aws.Config{
		Region:      "us-east-1",
		Credentials: aws.AnonymousCredentials{},
		EndpointResolverWithOptions: aws.EndpointResolverWithOptionsFunc(func(service, region string, options ...interface{}) (aws.Endpoint, error) {
			return aws.Endpoint{URL: srv.URL, SigningRegion: region}, nil
		}),
	}, func(o *s3.Options) {
		o.UsePathStyle = true
		o.Retryer = retry.NewStandard(func(so *retry.StandardOptions) {
			so.Backoff = retry.BackoffDelayerFunc(func(int, error) (time.Duration, error) { return 0, nil })
		})
	}, withAttemptCounter) // the same option NewClient installs

	ctx, _, st := statsCtx()
	data, _, err := c.Get(ctx, "13/a.jpg")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if string(data) != "img" {
		t.Errorf("data = %q", data)
	}
	got := st.Snapshot()
	if got.S3Retries != 2 {
		t.Errorf("S3Retries = %d, want 2", got.S3Retries)
	}
	if got.S3GetCount != 1 {
		t.Errorf("S3GetCount = %d, want 1 (retries are not separate calls)", got.S3GetCount)
	}
}
