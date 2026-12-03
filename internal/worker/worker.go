package worker

import (
	"context"
	"encoding/json"
	"fmt"
	"image-proxy/internal/limiter"
	"image-proxy/internal/types"
	"io"
	"log"
	"math"
	"os"
	"path/filepath"
	"time"
)

type Worker struct {
	s3Client       types.S3Client
	destS3Client   types.S3Client
	resizer        types.Resizer
	sizes          [][]int
	format         string
	forceOverwrite bool

	// batchLog receives one JSON line per batch (see batchLogEntry).
	// Defaults to stdout, next to the access log.
	batchLog *log.Logger

	// limiter bounds resizes; the worker takes its slots from the worker
	// share. Nil means unlimited.
	limiter *limiter.Limiter
}

// DefaultSizeCount is how many sizes a batch without its own sizes makes.
func (w *Worker) DefaultSizeCount() int {
	return len(w.sizes)
}

// SetLimiter makes every resize wait for a worker slot in l.
func (w *Worker) SetLimiter(l *limiter.Limiter) {
	w.limiter = l
}

// SetBatchLog redirects the per-batch JSON log line. Used by tests.
func (w *Worker) SetBatchLog(out io.Writer) {
	w.batchLog = log.New(out, "", 0)
}

var DefaultSizes = [][]int{
	{150, 210}, {200, 280}, {240, 0}, {240, 336}, {242, 339}, {340, 0}, {350, 490}, {384, 538},
	{415, 581}, {450, 630}, {461, 645}, {480, 0}, {615, 861}, {680, 0}, {700, 980}, {768, 0},
	{768, 1075}, {819, 0}, {819, 1147}, {900, 1260}, {920, 0}, {920, 1288}, {922, 1291}, {930, 1302},
	{1200, 1680}, {1230, 1722}, {1280, 0}, {1280, 1792}, {1536, 0}, {1600, 2240}, {1638, 0}, {1840, 0}, {2560, 0},
}

func NewWorker(s3Client types.S3Client, destS3Client types.S3Client, resizer types.Resizer, sizes [][]int, format string, forceOverwrite bool) *Worker {
	if len(sizes) == 0 {
		sizes = DefaultSizes
	}
	if format == "" {
		format = "avif"
	}
	return &Worker{
		s3Client:       s3Client,
		destS3Client:   destS3Client,
		resizer:        resizer,
		sizes:          sizes,
		format:         format,
		forceOverwrite: forceOverwrite,
		batchLog:       log.New(os.Stdout, "", 0),
	}
}

// BatchRequest is the work envelope dispatched to ProcessBatch. The fields
// mirror the trigger payload one-to-one after validation: the server layer
// is responsible for parsing JSON, applying defaults (Version=3 when
// absent, Sizes=nil to mean "fall back to the worker's env-configured
// sizes"), and validating preconditions (Formats non-empty with every
// entry in the resizer's supported set, ClientID non-empty, Images
// non-empty).
type BatchRequest struct {
	// BatchID ties the batch's log line to the trigger request's access
	// log line (the server passes the request's correlation id).
	BatchID  string
	ClientID string
	Version  int
	Images   []string
	Sizes    [][]int  // empty or nil → use w.sizes
	Formats  []string // non-empty (precondition: validated upstream)
}

// ProcessBatch fans out a (images × sizes × formats) cartesian product
// against the worker's resizer + storage. Each image is fetched from the
// origin client once and resized once per (size, format) output.
//
// Failure model:
//   - Per-image Get failure: log + skip the image; remaining images still
//     run.
//   - Per-output Resize failure: log + skip the output; remaining outputs
//     for the same image still run.
//   - Per-output Put failure (origin or cache side): log + continue;
//     dual-write semantics from the split-bucket track are preserved
//     verbatim.
//
// Returns nil unconditionally — there is no batch-level fatal error.
// The trigger goroutine that calls this is fire-and-forget, so the
// return value is only consumed for logging.
func (w *Worker) ProcessBatch(ctx context.Context, req BatchRequest) error {
	effectiveSizes := req.Sizes
	if len(effectiveSizes) == 0 {
		effectiveSizes = w.sizes
	}

	log.Printf("Worker: batch start — clientId=%s version=%d images=%d sizes=%d formats=%d (total outputs=%d)",
		req.ClientID, req.Version, len(req.Images), len(effectiveSizes), len(req.Formats),
		len(req.Images)*len(effectiveSizes)*len(req.Formats))

	st := &batchStats{start: time.Now()}
	for _, origKey := range req.Images {
		log.Printf("Worker: processing image: %s", origKey)
		var data []byte
		err := st.track(&st.s3Get, func() error {
			var e error
			data, _, e = w.s3Client.Get(ctx, origKey)
			return e
		})
		if err != nil {
			log.Printf("Worker: failed to get original %s: %v — skipping image", origKey, err)
			st.imagesFailed++
			// Every output of an image without its original failed, so
			// saved + skipped + failed always adds up to outputs.
			st.failed += len(effectiveSizes) * len(req.Formats)
			continue
		}
		origFilename := filepath.Base(origKey)

		for _, size := range effectiveSizes {
			width := size[0]
			height := size[1]

			for _, format := range req.Formats {
				w.processOutput(ctx, st, data, origFilename, req.ClientID, req.Version, width, height, format)
			}
		}
	}

	w.logBatch(req, len(req.Images)*len(effectiveSizes)*len(req.Formats), st)
	return nil
}

// batchStats accumulates where one batch spent its time. A batch runs on
// one goroutine, so no locking.
type batchStats struct {
	start                                time.Time
	resize, s3Get, s3Head, s3Put         time.Duration
	resizeWait                           time.Duration
	imagesFailed                         int
	outputsSaved, outputsSkipped, failed int
}

func (b *batchStats) track(into *time.Duration, fn func() error) error {
	start := time.Now()
	err := fn()
	*into += time.Since(start)
	return err
}

// batchLogEntry is the JSON line logged once per batch. type=worker sets
// it apart from the access log lines on the same stream. images and
// outputs are what the batch asked for; the *_failed, outputs_saved and
// outputs_skipped counters say what became of them, and
// outputs_saved + outputs_skipped + outputs_failed = outputs. An output
// fails when its original could not be read, its resize failed, or every
// write of it failed; it is saved when at least one write succeeded.
type batchLogEntry struct {
	Timestamp      string  `json:"@timestamp"`
	Type           string  `json:"type"`
	BatchID        string  `json:"batch_id"`
	ClientID       string  `json:"client_id"`
	Version        int     `json:"version"`
	Images         int     `json:"images"`
	ImagesFailed   int     `json:"images_failed"`
	Outputs        int     `json:"outputs"`
	OutputsSaved   int     `json:"outputs_saved"`
	OutputsSkipped int     `json:"outputs_skipped"`
	OutputsFailed  int     `json:"outputs_failed"`
	ResizeS        float64 `json:"resize_s"`
	S3GetS         float64 `json:"s3_get_s"`
	S3HeadS        float64 `json:"s3_head_s"`
	S3PutS         float64 `json:"s3_put_s"`
	ResizeWaitMs   float64 `json:"resize_wait_ms"`
	DurationS      float64 `json:"duration_s"`
}

func (w *Worker) logBatch(req BatchRequest, outputs int, st *batchStats) {
	b, err := json.Marshal(batchLogEntry{
		Timestamp:      st.start.UTC().Format(time.RFC3339Nano),
		Type:           "worker",
		BatchID:        req.BatchID,
		ClientID:       req.ClientID,
		Version:        req.Version,
		Images:         len(req.Images),
		ImagesFailed:   st.imagesFailed,
		Outputs:        outputs,
		OutputsSaved:   st.outputsSaved,
		OutputsSkipped: st.outputsSkipped,
		OutputsFailed:  st.failed,
		ResizeS:        seconds(st.resize),
		S3GetS:         seconds(st.s3Get),
		S3HeadS:        seconds(st.s3Head),
		S3PutS:         seconds(st.s3Put),
		ResizeWaitMs:   math.Round(float64(st.resizeWait.Microseconds())/100) / 10,
		DurationS:      seconds(time.Since(st.start)),
	})
	if err != nil {
		log.Printf("Worker: failed to marshal batch log line: %v", err)
		return
	}
	w.batchLog.Println(string(b))
}

func seconds(d time.Duration) float64 {
	return math.Round(d.Seconds()*1000) / 1000
}

// processOutput is the per-(image, size, format) leaf: resize, build key,
// skip-existing check, dual-write. Failures are logged and absorbed —
// callers continue with the next output regardless.
func (w *Worker) processOutput(ctx context.Context, st *batchStats, data []byte, origFilename, clientID string, version, width, height int, format string) {
	opts := types.ImageOptions{
		Width:      width,
		Height:     height,
		Version:    version,
		Format:     format,
		Fit:        "contain",
		IsAnimated: true,
	}

	release, wait, err := w.limiter.AcquireWorker(ctx)
	st.resizeWait += wait
	if err != nil {
		log.Printf("Worker: no resize slot for %s @ %dx%d.%s: %v", origFilename, width, height, format, err)
		st.failed++
		return
	}
	var resizedData []byte
	var contentType string
	err = func() error {
		defer release() // freed even if the resize panics
		return st.track(&st.resize, func() error {
			var e error
			resizedData, contentType, e = w.resizer.Resize(data, opts)
			return e
		})
	}()
	if err != nil {
		log.Printf("Worker: resize %s @ %dx%d.%s failed: %v", origFilename, width, height, format, err)
		st.failed++
		return
	}

	thumbKey := fmt.Sprintf("%s/%d/images/products/%d/%d/%s.%s",
		clientID, version, width, height, origFilename, format)

	// Skip-existing check targets the cache client when split mode is
	// active (that's the bucket we're populating, and skipping when it
	// already has the variant is the correct pre-warm behavior). In
	// single-client mode destS3Client == s3Client and this is unchanged
	// from historical behavior.
	checkClient := w.s3Client
	if w.destS3Client != nil {
		checkClient = w.destS3Client
	}
	if !w.forceOverwrite {
		var exists bool
		err := st.track(&st.s3Head, func() error {
			var e error
			exists, e = checkClient.Exists(ctx, thumbKey)
			return e
		})
		if err == nil && exists {
			log.Printf("Worker: %s already exists, skipping", thumbKey)
			st.outputsSkipped++
			return
		}
	}

	// Dual-write when origin and dest are distinct (split mode); otherwise
	// a single write. Per-side failures are logged but never abort.
	// The output counts as saved when at least one write succeeded.
	saved := false
	if err := st.track(&st.s3Put, func() error {
		return w.s3Client.Put(ctx, thumbKey, resizedData, contentType)
	}); err != nil {
		log.Printf("Worker: failed to save %s to origin: %v", thumbKey, err)
	} else {
		saved = true
	}
	if w.destS3Client != nil && w.destS3Client != w.s3Client {
		if err := st.track(&st.s3Put, func() error {
			return w.destS3Client.Put(ctx, thumbKey, resizedData, contentType)
		}); err != nil {
			log.Printf("Worker: failed to save %s to cache: %v", thumbKey, err)
		} else {
			saved = true
		}
	}
	if !saved {
		st.failed++
		return
	}
	st.outputsSaved++
	log.Printf("Worker: saved %s", thumbKey)
}
