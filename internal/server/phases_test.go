package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"image-proxy/internal/accesslog"
	imgs3 "image-proxy/internal/s3"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
)

// slowS3 answers GetObject after delay, from objects; unknown keys are
// NoSuchKey. Puts succeed.
type slowS3 struct {
	delay   time.Duration
	objects map[string]string
}

func (f *slowS3) HeadObject(ctx context.Context, p *s3.HeadObjectInput, o ...func(*s3.Options)) (*s3.HeadObjectOutput, error) {
	return &s3.HeadObjectOutput{}, nil
}
func (f *slowS3) GetObject(ctx context.Context, p *s3.GetObjectInput, o ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	time.Sleep(f.delay)
	if b, ok := f.objects[*p.Key]; ok {
		return &s3.GetObjectOutput{Body: io.NopCloser(bytes.NewReader([]byte(b)))}, nil
	}
	return nil, &s3types.NoSuchKey{}
}
func (f *slowS3) PutObject(ctx context.Context, p *s3.PutObjectInput, o ...func(*s3.Options)) (*s3.PutObjectOutput, error) {
	return &s3.PutObjectOutput{}, nil
}

// The fallback's time is carved out of the phase that triggered it, so the
// phases of a request served from the legacy bucket are not counted twice.
func TestPhases_FallbackThroughRealClientIsNotCountedTwice(t *testing.T) {
	origin := imgs3.NewFromAPI(&slowS3{delay: 5 * time.Millisecond, objects: map[string]string{}}, "origin")
	origin.SetFallback(imgs3.NewFromAPI(&slowS3{delay: 20 * time.Millisecond, objects: map[string]string{
		"123/catalog/products/images/test-image.jpg": "orig",
	}}, "legacy"))
	srv := NewServer(origin, resizeOK(), nil, "")

	var logBuf bytes.Buffer
	handler := accesslog.Middleware(srv, accesslog.NewLogger(&logBuf), "test")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, httptest.NewRequest("GET", "/123/2/images/products/100/100/test-image.jpg.webp", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("status %d", w.Code)
	}

	var e accesslog.Entry
	if err := json.Unmarshal(bytes.TrimSpace(logBuf.Bytes()), &e); err != nil {
		t.Fatal(err)
	}
	sum := 0.0
	for _, v := range e.Timings {
		sum += v
	}
	// Each phase is rounded to the millisecond; allow for that.
	if sum > e.Request.Time+0.001*float64(len(e.Timings)) {
		t.Errorf("phases sum to %.3fs, more than the request's %.3fs: %v", sum, e.Request.Time, e.Timings)
	}
	if e.Timings["s3-get-fallback"] < 0.02 {
		t.Errorf("s3-get-fallback = %v, want >= 0.020; %v", e.Timings["s3-get-fallback"], e.Timings)
	}
	// s3-get covers the two primary reads (2 × 5 ms) but none of the
	// 20 ms legacy reads.
	if e.Timings["s3-get"] >= 0.02 {
		t.Errorf("s3-get = %v still includes the fallback; %v", e.Timings["s3-get"], e.Timings)
	}
	// Variant read: origin, legacy (full key), legacy (stripped key), all
	// missing. Original: origin missing, legacy hit.
	if e.S3GetCount != 5 || e.S3GetNotFound != 4 {
		t.Errorf("s3_get_count=%d notfound=%d, want 5/4", e.S3GetCount, e.S3GetNotFound)
	}
}
