package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"image-proxy/internal/limiter"
	"image-proxy/internal/types"
)

func TestProcessBatch_LogsOneJSONLinePerBatch(t *testing.T) {
	s3 := &mockS3Client{
		getFunc: func(ctx context.Context, key string) ([]byte, string, error) {
			if key == "missing.jpg" {
				return nil, "", errors.New("NoSuchKey")
			}
			time.Sleep(2 * time.Millisecond)
			return []byte("orig"), "image/jpeg", nil
		},
		existsFunc: func(ctx context.Context, key string) (bool, error) {
			return strings.HasSuffix(key, "/200/0/a.jpg.webp"), nil
		},
	}
	rz := &mockResizer{
		failOnCall: 3,
		resizeFunc: func(data []byte, opts types.ImageOptions) ([]byte, string, error) {
			time.Sleep(time.Millisecond)
			return []byte("resized"), "image/" + opts.Format, nil
		},
	}
	w := NewWorker(s3, nil, rz, nil, "avif", false)
	var buf bytes.Buffer
	w.SetBatchLog(&buf)

	if err := w.ProcessBatch(context.Background(), BatchRequest{
		BatchID:  "req-123",
		ClientID: "39",
		Version:  3,
		Images:   []string{"a.jpg", "missing.jpg", "b.jpg"},
		Sizes:    [][]int{{200, 0}},
		Formats:  []string{"avif", "webp"},
	}); err != nil {
		t.Fatalf("ProcessBatch: %v", err)
	}

	lines := strings.Split(strings.TrimRight(buf.String(), "\n"), "\n")
	if len(lines) != 1 {
		t.Fatalf("want exactly one batch log line, got %d:\n%s", len(lines), buf.String())
	}
	var e map[string]interface{}
	if err := json.Unmarshal([]byte(lines[0]), &e); err != nil {
		t.Fatalf("batch line is not JSON: %v\n%s", err, lines[0])
	}

	wantExact := map[string]interface{}{
		"type":            "worker",
		"batch_id":        "req-123",
		"client_id":       "39",
		"version":         float64(3),
		"images":          float64(3),
		"images_failed":   float64(1),
		"outputs":         float64(6), // 3 images × 1 size × 2 formats
		"outputs_saved":   float64(2), // a.jpg avif, b.jpg webp
		"outputs_skipped": float64(1), // a.jpg webp already existed
		"outputs_failed":  float64(3), // missing.jpg's two outputs, and the third resize (b.jpg avif)
	}
	for k, v := range wantExact {
		if e[k] != v {
			t.Errorf("%s = %v, want %v", k, e[k], v)
		}
	}
	for _, k := range []string{"@timestamp", "resize_s", "s3_get_s", "s3_head_s", "s3_put_s", "duration_s"} {
		if _, ok := e[k]; !ok {
			t.Errorf("field %s missing from batch line", k)
		}
	}
	if e["s3_get_s"].(float64) <= 0 || e["resize_s"].(float64) <= 0 {
		t.Errorf("s3_get_s and resize_s must be measured; got %v / %v", e["s3_get_s"], e["resize_s"])
	}
	// Each field is rounded to the millisecond on its own, so the parts
	// may exceed the rounded total by up to a millisecond or two.
	if e["duration_s"].(float64)+0.002 < e["s3_get_s"].(float64)+e["resize_s"].(float64) {
		t.Errorf("duration_s %v is less than its parts", e["duration_s"])
	}
}

func TestProcessBatch_OutputCountersAddUp(t *testing.T) {
	failWrites := errors.New("write failed")
	tests := []struct {
		name       string
		getErr     bool
		putErr     error
		destPutErr error
		wantSaved  int
		wantFailed int
	}{
		{name: "original missing: all outputs fail", getErr: true, wantFailed: 4},
		{name: "every write fails: outputs fail", putErr: failWrites, destPutErr: failWrites, wantFailed: 4},
		{name: "one side fails: still saved", putErr: failWrites, wantSaved: 4},
		{name: "all good", wantSaved: 4},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			origin := &mockS3Client{
				getFunc: func(ctx context.Context, key string) ([]byte, string, error) {
					if tt.getErr {
						return nil, "", errors.New("NoSuchKey")
					}
					return []byte("orig"), "image/jpeg", nil
				},
				putFunc: func(ctx context.Context, key string, data []byte, contentType string) error { return tt.putErr },
			}
			dest := &mockS3Client{putFunc: func(ctx context.Context, key string, data []byte, contentType string) error { return tt.destPutErr }}
			w := NewWorker(origin, dest, &mockResizer{}, nil, "avif", false)
			var buf bytes.Buffer
			w.SetBatchLog(&buf)
			_ = w.ProcessBatch(context.Background(), BatchRequest{
				ClientID: "39", Version: 3, Images: []string{"a.jpg", "b.jpg"},
				Sizes: [][]int{{100, 0}}, Formats: []string{"avif", "webp"},
			})
			var e map[string]float64
			_ = json.Unmarshal(bytes.TrimSpace(buf.Bytes()), &e)
			if int(e["outputs_saved"]) != tt.wantSaved || int(e["outputs_failed"]) != tt.wantFailed {
				t.Errorf("saved=%v failed=%v, want %d/%d", e["outputs_saved"], e["outputs_failed"], tt.wantSaved, tt.wantFailed)
			}
			if e["outputs_saved"]+e["outputs_skipped"]+e["outputs_failed"] != e["outputs"] {
				t.Errorf("counters do not add up: %v", e)
			}
		})
	}
}

func TestProcessBatch_LogsResizeWait(t *testing.T) {
	s3 := &mockS3Client{getFunc: newGet([]byte("orig"), "image/jpeg")}
	w := NewWorker(s3, nil, &mockResizer{}, nil, "avif", false)
	l := limiter.New(1, 1)
	w.SetLimiter(l)
	var buf bytes.Buffer
	w.SetBatchLog(&buf)

	// Hold the only slot for a while, as an HTTP request would.
	release, _, _ := l.AcquireHTTP(context.Background())
	go func() { time.Sleep(30 * time.Millisecond); release() }()

	_ = w.ProcessBatch(context.Background(), BatchRequest{
		ClientID: "39", Version: 3, Images: []string{"a.jpg"}, Sizes: [][]int{{100, 0}}, Formats: []string{"avif"},
	})
	var e map[string]interface{}
	if err := json.Unmarshal(bytes.TrimSpace(buf.Bytes()), &e); err != nil {
		t.Fatal(err)
	}
	if wait, _ := e["resize_wait_ms"].(float64); wait < 20 {
		t.Errorf("resize_wait_ms = %v, want >= ~30", e["resize_wait_ms"])
	}
}
