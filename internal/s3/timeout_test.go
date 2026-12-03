package s3

import (
	"context"
	"errors"
	"testing"
	"time"

	"image-proxy/internal/types"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
)

// hangingGet blocks until the call's context is done, like an S3 endpoint
// that accepted the connection and never answers.
func hangingGet(ctx context.Context, params *s3.GetObjectInput, optFns ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestGet_TimeoutGivesErrorNotHang(t *testing.T) {
	c := &Client{client: &mockS3API{getFunc: hangingGet}, bucket: "b"}
	c.SetTimeout(50 * time.Millisecond)

	done := make(chan error, 1)
	go func() {
		_, _, err := c.Get(context.Background(), "13/a.jpg")
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("err = %v, want context.DeadlineExceeded", err)
		}
		if isNotFound(err) {
			t.Error("a timeout must not look like a not-found")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Get hung past its timeout")
	}
}

func TestPutAndExists_Timeout(t *testing.T) {
	m := &mockS3API{
		headFunc: func(ctx context.Context, params *s3.HeadObjectInput, optFns ...func(*s3.Options)) (*s3.HeadObjectOutput, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		},
		putFunc: func(ctx context.Context, params *s3.PutObjectInput, optFns ...func(*s3.Options)) (*s3.PutObjectOutput, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		},
	}
	c := &Client{client: m, bucket: "b"}
	c.SetTimeout(20 * time.Millisecond)

	if _, err := c.Exists(context.Background(), "k"); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Exists err = %v, want DeadlineExceeded", err)
	}
	if err := c.Put(context.Background(), "k", []byte("x"), "image/jpeg"); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Put err = %v, want DeadlineExceeded", err)
	}
}

func TestGet_EachCallGetsItsOwnTimeout(t *testing.T) {
	// The primary miss and the fallback read are separate calls: a slow
	// primary must not eat the fallback's budget.
	primary := &Client{client: &mockS3API{getFunc: func(ctx context.Context, params *s3.GetObjectInput, optFns ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
		time.Sleep(30 * time.Millisecond)
		return nil, errNoSuchKeyTyped()
	}, putFunc: noopPut}, bucket: "p"}
	fallback := &Client{client: &mockS3API{getFunc: func(ctx context.Context, params *s3.GetObjectInput, optFns ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
		time.Sleep(30 * time.Millisecond)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return okBody("x")
	}}, bucket: "f"}
	primary.SetFallback(fallback)
	primary.SetTimeout(50 * time.Millisecond)
	fallback.SetTimeout(50 * time.Millisecond)

	if _, _, err := primary.Get(context.Background(), "13/a.jpg"); err != nil {
		t.Errorf("Get: %v", err)
	}
}

func TestGet_WithoutFallbackSkipsFallbackBucket(t *testing.T) {
	fallbackCalls := 0
	primary := &Client{client: &mockS3API{getFunc: getByKey(map[string]string{}), putFunc: noopPut}, bucket: "p"}
	primary.SetFallback(&Client{client: &mockS3API{getFunc: func(ctx context.Context, params *s3.GetObjectInput, optFns ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
		fallbackCalls++
		return okBody("x")
	}}, bucket: "f"})

	_, _, err := primary.Get(types.WithoutFallback(context.Background()), "13/a.jpg")
	if !isNotFound(err) {
		t.Errorf("err = %v, want not-found", err)
	}
	if fallbackCalls != 0 {
		t.Errorf("fallback called %d times, want 0", fallbackCalls)
	}

	if _, _, err := primary.Get(context.Background(), "13/a.jpg"); err != nil {
		t.Errorf("without the flag the fallback should still answer: %v", err)
	}
	if fallbackCalls != 1 {
		t.Errorf("fallback calls = %d, want 1", fallbackCalls)
	}
}

func errNoSuchKeyTyped() error { return &s3types.NoSuchKey{} }
