package server

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"image-proxy/internal/accesslog"
	"image-proxy/internal/flight"
	"image-proxy/internal/limiter"
	"image-proxy/internal/negcache"
	"image-proxy/internal/types"
	"image-proxy/internal/urlsign"
	"image-proxy/internal/worker"
	"log"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
)

var (
	// Regex 1: Resize request for products/blocks. An optional `flat/` or
	// `alpha/` segment before the filename overrides the default alpha policy
	// (see handleResize). The trailing slash on the keyword disambiguates it
	// from a real filename like `flat.png`, which falls through to <path>.
	resizeRegex = regexp.MustCompile(`^/?(?P<clientId>\d{1,3})(-(?P<group>[\w]+))?/((?P<version>\d{1})?/?)(?P<images>images/)?(?P<folder>products|blocks|branding)/(?P<width>\d{1,4}[.\d]{0,2})/(?P<height>\d{1,4}[.\d]{0,2})/((?P<alpha>flat|alpha)/)?(?P<path>[\w\.\-]+)$`)
	// Regex 2: File request
	fileRegex = regexp.MustCompile(`^/?(?P<clientId>\d{1,3})(-(?P<group>[\w]+))?/files/(?P<fileId>\d{1,3})/(?P<path>[\w\.\-]+)$`)
	// Regex 3: Simple image request (often with format change). Same optional
	// `flat/` / `alpha/` override segment as Regex 1.
	folderImageRegex = regexp.MustCompile(`^/?(?P<clientId>\d{1,3})(-(?P<group>[\w]+))?/((?P<version>\d{1})?/?)(?P<images>images/)(?P<folder>[^/]+)/((?P<alpha>flat|alpha)/)?(?P<path>[\w\.\-]+)$`)
)

// CacheMode controls how the proxy uses its origin and cache S3 clients.
//
//   - CacheModeOff: cache client is ignored. All reads and writes go to the
//     origin client. This is the no-op default and preserves single-client
//     behavior.
//   - CacheModeShadow: cache is being populated. Default reads come from
//     the origin client; writes are dual-written (origin first, then cache).
//   - CacheModeLive: cache is primary. Default reads come from the cache
//     client; writes are dual-written (cache first, then origin).
type CacheMode int

const (
	CacheModeOff CacheMode = iota
	CacheModeShadow
	CacheModeLive
)

// ParseCacheMode accepts case-insensitive "off", "shadow", "live" or the
// empty string (which maps to off). Any other value returns an error.
func ParseCacheMode(s string) (CacheMode, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "off":
		return CacheModeOff, nil
	case "shadow":
		return CacheModeShadow, nil
	case "live":
		return CacheModeLive, nil
	default:
		return CacheModeOff, fmt.Errorf("invalid CACHE_MODE %q (expected off|shadow|live)", s)
	}
}

func (m CacheMode) String() string {
	switch m {
	case CacheModeShadow:
		return "shadow"
	case CacheModeLive:
		return "live"
	default:
		return "off"
	}
}

// readHeaderUseCache is the per-request override for the cache-hit read
// source. "true" forces a read from the cache client; "false" forces a read
// from the origin client. Any other value (or absence) defers to the
// configured CacheMode.
const readHeaderUseCache = "X-Use-Cache"

type Server struct {
	originClient types.S3Client
	cacheClient  types.S3Client
	resizer      types.Resizer
	worker       *worker.Worker
	mode         CacheMode

	// urlSigner verifies signatures on the /_p/ processing-option route.
	// When nil the route is disabled entirely and /_p/ paths fall through
	// to the ordinary 404, which is the default on every deployment that
	// has not configured signing. Set via SetURLSigner from main.go.
	urlSigner *urlsign.Verifier

	// maxDimension bounds the width, height and absolute crop dimensions a
	// /_p/ URL may request, before any S3 read or libvips call.
	maxDimension int

	// workerAuthToken is the expected bearer token for
	// POST /_/worker/trigger. When empty, the auth check is disabled and
	// the endpoint accepts any caller (back-compat). Set via
	// SetWorkerAuthToken from main.go when the WORKER_AUTH_TOKEN env var
	// is configured.
	workerAuthToken string

	// backfillSlots bounds in-flight cache backfills (see readthrough.go)
	// and originWriteSlots in-flight origin writes made after the response
	// (see background.go). backfills tracks both kinds so tests and
	// shutdown can wait for them.
	backfillSlots    chan struct{}
	originWriteSlots chan struct{}
	backfills        sync.WaitGroup
	pendingMu        sync.Mutex
	pending          map[string]int // key → writes running after the response

	// negative remembers requests and originals known to be missing, so a
	// repeated 404 costs no S3 calls (see missing.go). Nil disables it.
	negative *negcache.Cache

	// resizes collapses concurrent resizes of the same variant into one
	// original lookup and one libvips run.
	resizes flight.Group

	// fallbackAllCandidates lets every candidate key for an original read
	// through to the legacy fallback bucket. Off by default: only the
	// first candidate does (see readFirstOriginal).
	fallbackAllCandidates bool

	// notFoundMaxAge is the Cache-Control max-age, in seconds, on 404s.
	notFoundMaxAge int

	// limiter bounds concurrent resizes across HTTP and the worker (see
	// resize). Nil means unlimited.
	limiter *limiter.Limiter

	// Prewarm batches wait in batchQueue and run on workerBatches
	// goroutines, started on the first trigger. The queue is bounded by
	// the outputs (images × sizes × formats) waiting in it, since batches
	// vary a lot in size; a trigger that would exceed workerQueueOutputs
	// answers 503. The queue lives in memory and is lost on restart.
	workerQueueOutputs int
	workerBatches      int
	batchQueue         chan queuedBatch
	queuedOutputs      int64
	startWorkers       sync.Once

	// resizeWaitTimeout bounds how long an HTTP resize waits for a slot
	// before the request is answered 503.
	resizeWaitTimeout time.Duration
}

// queuedBatch is a batch waiting in the prewarm queue, with its size in
// outputs.
type queuedBatch struct {
	req     worker.BatchRequest
	outputs int64
}

// Defaults for the prewarm batch queue and resize slots.
const (
	DefaultWorkerQueueOutputs = 20000
	DefaultWorkerBatches      = 2
	DefaultResizeWaitTimeout  = 30 * time.Second

	// maxQueuedBatches caps the channel itself; the outputs bound is the
	// one that matters.
	maxQueuedBatches = 10000
)

// SetResizeWaitTimeout overrides DefaultResizeWaitTimeout. Zero waits as
// long as the request lasts.
func (s *Server) SetResizeWaitTimeout(d time.Duration) {
	s.resizeWaitTimeout = d
}

// SetResizeLimiter bounds concurrent resizes, shared by HTTP requests and
// the prewarm worker. Nil means unlimited.
func (s *Server) SetResizeLimiter(l *limiter.Limiter) {
	s.limiter = l
	s.worker.SetLimiter(l)
}

// SetWorkerQueue sets how many outputs may wait in the prewarm queue and
// how many batches run at once. Must be called before the first trigger.
// A batch is accepted into an empty queue even when it alone exceeds the
// bound, so no batch is rejected forever.
func (s *Server) SetWorkerQueue(outputs, batches int) {
	if outputs >= 1 {
		s.workerQueueOutputs = outputs
	}
	if batches >= 1 {
		s.workerBatches = batches
	}
}

// sharedResizeTimeout bounds one shared resize run (lookup, resize and
// write), which is detached from any single request's cancellation.
const sharedResizeTimeout = 2 * time.Minute

// DefaultNotFoundMaxAge is the Cache-Control max-age on 404 responses.
// Other error responses keep max-age=30.
const DefaultNotFoundMaxAge = 60

// SetNegativeCache enables remembering missing images. Nil disables it.
// Called once at startup, like the other setters.
func (s *Server) SetNegativeCache(c *negcache.Cache) {
	s.negative = c
}

// SetFallbackAllCandidates restores the old lookup where every candidate
// key for an original reads through to the legacy fallback bucket.
func (s *Server) SetFallbackAllCandidates(on bool) {
	s.fallbackAllCandidates = on
}

// SetNotFoundMaxAge overrides DefaultNotFoundMaxAge.
func (s *Server) SetNotFoundMaxAge(seconds int) {
	s.notFoundMaxAge = seconds
}

// SetWorkerAuthToken enables bearer-token authentication on
// POST /_/worker/trigger. When token is non-empty, requests to that
// endpoint must carry `Authorization: Bearer <token>` (scheme is
// case-insensitive per RFC 6750) and the token portion must
// constant-time-equal the configured value; otherwise the server
// responds 401 with `WWW-Authenticate: Bearer realm="worker-trigger"`.
// When token is empty (the default), no check is performed.
//
// Called once at startup from main.go after reading the env var. Not
// thread-safe — calling this after the listener has started will race
// with in-flight requests.
func (s *Server) SetWorkerAuthToken(token string) {
	s.workerAuthToken = token
}

// DefaultMaxDimension is the ceiling applied to width, height and absolute
// crop dimensions on the /_p/ route. It matches the value the legacy
// folderImageRegex path already hard-codes.
const DefaultMaxDimension = 5120

// SetURLSigner enables the /_p/ processing-option route. While the verifier
// is nil the route does not exist: a /_p/ path falls through the dispatch
// ladder and 404s exactly like any other unmatched path.
//
// Called once at startup from main.go. Not thread-safe — calling this after
// the listener has started will race with in-flight requests.
func (s *Server) SetURLSigner(v *urlsign.Verifier) {
	s.urlSigner = v
}

// SetMaxDimension overrides DefaultMaxDimension. A value of 0 or less
// disables the bound, which is only sensible in tests.
func (s *Server) SetMaxDimension(n int) {
	s.maxDimension = n
}

// NewServer constructs a Server in CacheModeOff. Both client roles are
// served by the same instance — this is the backwards-compatible
// single-client constructor used by tests and by main.go when CACHE_MODE
// is unset.
func NewServer(s3Client types.S3Client, resizer types.Resizer, sizes [][]int, format string) *Server {
	return NewServerWithMode(s3Client, s3Client, CacheModeOff, resizer, sizes, format)
}

// NewServerWithMode constructs a Server with explicit origin and cache
// clients plus a mode. originClient is where the upstream catalog system
// writes; cacheClient is where the proxy writes resized variants. The
// worker is constructed with both clients so its bulk pre-resize path
// dual-writes when the mode dictates it.
func NewServerWithMode(originClient, cacheClient types.S3Client, mode CacheMode, resizer types.Resizer, sizes [][]int, format string) *Server {
	return &Server{
		originClient:       originClient,
		cacheClient:        cacheClient,
		resizer:            resizer,
		worker:             worker.NewWorker(originClient, cacheClient, resizer, sizes, format, false),
		mode:               mode,
		maxDimension:       DefaultMaxDimension,
		backfillSlots:      make(chan struct{}, defaultBackfillSlots),
		originWriteSlots:   make(chan struct{}, defaultOriginWriteSlots),
		notFoundMaxAge:     DefaultNotFoundMaxAge,
		workerQueueOutputs: DefaultWorkerQueueOutputs,
		workerBatches:      DefaultWorkerBatches,
		resizeWaitTimeout:  DefaultResizeWaitTimeout,
	}
}

// effectiveReadClient returns the S3Client to use for the cache-hit Get on
// this request. The default comes from the CacheMode (origin in off /
// shadow, cache in live). An X-Use-Cache header on the request can flip
// the choice for a single request.
func (s *Server) effectiveReadClient(r *http.Request) types.S3Client {
	if s.mode == CacheModeOff {
		return s.originClient
	}
	useCache := s.mode == CacheModeLive
	switch strings.ToLower(r.Header.Get(readHeaderUseCache)) {
	case "true":
		useCache = true
	case "false":
		useCache = false
	}
	if useCache {
		return s.cacheClient
	}
	return s.originClient
}

// putBoth writes data under key to the proxy's write targets, respecting
// the CacheMode:
//   - off: a single timed "s3-put" against the cache client (which is the
//     same as the origin in off mode), preserving the historical phase name.
//   - shadow: origin first as "s3-put-origin", then cache as "s3-put-cache".
//   - live: cache as "s3-put-cache" before the response; origin after the
//     response, in the background (see writeOriginLater).
//
// Failures on either side are logged but do not stop the second write or
// fail the caller's request. This matches the existing "Put failure does
// not break the response" contract.
func (s *Server) putBoth(ctx context.Context, key string, data []byte, contentType string) {
	if s.mode == CacheModeOff {
		if err := s.time(ctx, "s3-put", func() error {
			return s.cacheClient.Put(ctx, key, data, contentType)
		}); err != nil {
			log.Printf("S3 Save error: %v", err)
		}
		return
	}

	type writeTarget struct {
		side   string // "origin" or "cache"
		phase  string
		client types.S3Client
	}
	var order []writeTarget
	switch s.mode {
	case CacheModeShadow:
		order = []writeTarget{
			{"origin", "s3-put-origin", s.originClient},
			{"cache", "s3-put-cache", s.cacheClient},
		}
	case CacheModeLive:
		// The cache is what the next request reads, so it is written
		// before the response. The origin copy is a safety net nobody
		// reads on the request path; it is written after the response.
		if err := s.time(ctx, "s3-put-cache", func() error {
			return s.cacheClient.Put(ctx, key, data, contentType)
		}); err != nil {
			log.Printf("dual-write cache failed for %s: %v", key, err)
		}
		s.writeOriginLater(ctx, key, data, contentType)
		return
	}
	for _, wt := range order {
		wt := wt
		if err := s.time(ctx, wt.phase, func() error {
			return wt.client.Put(ctx, key, data, contentType)
		}); err != nil {
			log.Printf("dual-write %s failed for %s: %v", wt.side, key, err)
		}
	}
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost && r.URL.Path == "/_/worker/trigger" {
		s.handleWorkerTrigger(w, r)
		return
	}

	key := strings.TrimPrefix(r.URL.Path, "/")
	ctx := r.Context()

	log.Printf("Received request for key: %s", key)

	// 0a. Processing-option route. Only reachable once signing is
	// configured; until then the prefix is not special and falls through to
	// the ordinary 404 below.
	if s.urlSigner != nil && strings.HasPrefix(key, paramRoutePrefix) {
		s.handleParams(w, r, key)
		return
	}

	// 0. Ensure there is at least one extension in the filename
	lastSlash := strings.LastIndex(key, "/")
	filename := key
	if lastSlash != -1 {
		filename = key[lastSlash+1:]
	}
	if !strings.Contains(filename, ".") {
		log.Printf("Key %s does not contain an extension in filename %s", key, filename)
		s.httpError(w, "Not Found", http.StatusNotFound)
		return
	}

	// 1. Speculative GET on the effective read client (cache or origin,
	// depending on mode + X-Use-Cache header). A NoSuchKey / NotFound is
	// treated as a clean miss; any other error is logged and we fall
	// through (fail-open, matching the historical Exists-then-fall-through
	// behavior — but now explicitly classified, not silently misclassified).
	data, contentType, getErr := s.readCached(ctx, r, key)
	if getErr == nil {
		log.Printf("Key %s found in cache layer, serving directly", key)
		w.Header().Set("Content-Type", contentType)
		w.Header().Set("Cache-Control", "max-age=31536000")
		w.Write(data)
		return
	}
	if !isNotFoundErr(getErr) {
		log.Printf("cache client error for %s: %v", key, getErr)
	}

	// 2. If not found, try to match patterns for resizing
	if match := getNamedGroups(resizeRegex, key); match != nil {
		log.Printf("Key %s matched resize regex", key)
		normalizedKey := s.getNormalizedKey(match, 1)
		if normalizedKey != key {
			log.Printf("Normalized key: %s", normalizedKey)
		}
		s.handleResize(w, r, normalizedKey, match, 1)
		return
	}

	if match := getNamedGroups(fileRegex, key); match != nil {
		log.Printf("Key %s matched file regex", key)
		s.handleFile(w, r, key, match)
		return
	}

	if match := getNamedGroups(folderImageRegex, key); match != nil {
		log.Printf("Key %s matched folder image regex", key)
		normalizedKey := s.getNormalizedKey(match, 3)
		if normalizedKey != key {
			log.Printf("Normalized key: %s", normalizedKey)
			// Re-check the normalized key with the effective read client.
			nData, nContentType, nErr := s.readCached(ctx, r, normalizedKey)
			if nErr == nil {
				log.Printf("Normalized key %s found in cache layer, serving", normalizedKey)
				w.Header().Set("Content-Type", nContentType)
				w.Header().Set("Cache-Control", "max-age=31536000")
				w.Write(nData)
				return
			}
			if !isNotFoundErr(nErr) {
				log.Printf("cache client error for normalized key %s: %v", normalizedKey, nErr)
			}
		}
		s.handleResize(w, r, normalizedKey, match, 3)
		return
	}

	log.Printf("Key %s did not match any pattern", key)
	// 3. Not found and no pattern matches
	s.httpError(w, "Not Found", http.StatusNotFound)
}

func (s *Server) handleResize(w http.ResponseWriter, r *http.Request, key string, groups map[string]string, regexType int) {
	ctx := r.Context()
	var originalKey string
	var opts types.ImageOptions

	path := groups["path"]
	folder := groups["folder"]
	versionStr := groups["version"]
	clientId := groups["clientId"]
	version := 1
	if regexType == 3 {
		version = 0
	}
	if versionStr != "" {
		version, _ = strconv.Atoi(versionStr)
	}

	var format string
	// Always the last extension is the format
	path, format = splitOutputFormat(path)

	originalKey = clientId + "/catalog/" + folder + "/images/" + path
	log.Printf("Calculated originalKey: %s", originalKey)
	opts.Version = version
	opts.Format = format

	// Optional alpha override from the URL segment. Absent → AlphaAuto (SVG
	// keeps alpha, raster flattens). This segment is part of the cache key
	// (getNormalizedKey) but never part of originalKey — the source lookup is
	// independent of the render directive.
	switch groups["alpha"] {
	case "flat":
		opts.AlphaMode = types.AlphaFlatten
	case "alpha":
		opts.AlphaMode = types.AlphaKeep
	default:
		opts.AlphaMode = types.AlphaAuto
	}

	if regexType == 1 {
		wVal, _ := strconv.Atoi(groups["width"])
		hVal, _ := strconv.Atoi(groups["height"])
		if wVal == 0 && hVal == 0 {
			wVal = 5120
			hVal = 0
		}
		opts.Width = wVal
		opts.Height = hVal
		if opts.Version == 1 {
			opts.Fit = "cover"
		} else {
			opts.Fit = "contain" // Default for Regex 1 in Node.js (Version 2/3)
		}
	} else if regexType == 3 {
		opts.Width = 5120
		opts.Height = 0
		opts.Fit = "inside"
	}

	// Fetch original from S3 (origin client only — originals live where
	// the upstream catalog system writes them).
	// Try multiple possible locations for the original image
	keysToTry := originCandidateKeys(clientId, folder, path, format)
	// Checked only after the variant read missed, so a variant rendered
	// since (by the prewarm worker, say) is served at once.
	if s.knownMissing(ctx, negOriginalKey(keysToTry[0])) {
		log.Printf("Original %s is known to be missing, serving 404 from memory", keysToTry[0])
		s.httpError(w, "Original not found", http.StatusNotFound)
		return
	}

	// Concurrent requests for the same variant share one lookup and one
	// resize. The shared run is detached from the first request's
	// cancellation, so a client that hangs up does not fail the others;
	// the S3 timeout still bounds it.
	v, shared := s.resizes.Do(key, func() interface{} {
		// Detached from the first request's cancellation, but still
		// bounded, even when S3_TIMEOUT is 0.
		sharedCtx, cancel := context.WithTimeout(detach(ctx), sharedResizeTimeout)
		defer cancel()
		return s.resizeFromOriginal(sharedCtx, key, keysToTry, opts)
	})
	res, ok := v.(resizeResult)
	if !ok {
		// The shared run panicked; the request that ran it reports the
		// panic, the ones that waited get a plain 500.
		s.httpError(w, "Resize error", http.StatusInternalServerError)
		return
	}
	if shared {
		accesslog.StatsFromContext(ctx).SetFlightShared()
	}
	if res.missing {
		s.rememberMissing(keysToTry[0])
	}
	if res.status != http.StatusOK {
		s.httpError(w, res.errMsg, res.status)
		return
	}

	// Serve
	w.Header().Set("Content-Type", res.contentType)
	w.Header().Set("Cache-Control", "max-age=31536000")
	w.Write(res.data)
}

// resizeResult is what one shared resize run hands every request that
// waited for it.
type resizeResult struct {
	status      int
	errMsg      string
	data        []byte
	contentType string
	// missing is true when every candidate for the original answered
	// "not found" (as opposed to failing).
	missing bool
}

// resizeFromOriginal finds the original, resizes it and writes the variant
// back. It runs once per variant key at a time (see handleResize).
func (s *Server) resizeFromOriginal(ctx context.Context, key string, keysToTry []string, opts types.ImageOptions) resizeResult {
	data, _, _, allNotFound, err := s.readFirstOriginal(ctx, keysToTry)
	if err != nil {
		if !allNotFound {
			log.Printf("Storage error looking for the original of %s: %v", key, err)
			return resizeResult{status: http.StatusServiceUnavailable, errMsg: "Storage unavailable"}
		}
		log.Printf("Original not found after trying keys: %v", keysToTry)
		return resizeResult{status: http.StatusNotFound, errMsg: "Original not found", missing: true}
	}

	resizedData, contentType, err := s.resize(ctx, data, opts)
	if errors.Is(err, errResizeBusy) {
		log.Printf("No resize slot for %s within %s", key, s.resizeWaitTimeout)
		return resizeResult{status: http.StatusServiceUnavailable, errMsg: "Busy"}
	}
	if err != nil {
		log.Printf("Resize error: %v", err)
		return resizeResult{status: http.StatusInternalServerError, errMsg: "Resize error"}
	}

	// Save back via the dual-write helper. The mode dictates target(s)
	// and ordering; failure is logged but does not fail the request.
	s.putBoth(ctx, key, resizedData, contentType)
	return resizeResult{status: http.StatusOK, data: resizedData, contentType: contentType}
}

// httpError writes an error response. A 404 may be cached for
// notFoundMaxAge seconds; every other error for 30, so a storage outage
// (503) is not cached as long as a missing image.
func (s *Server) httpError(w http.ResponseWriter, error string, code int) {
	maxAge := 30
	switch code {
	case http.StatusNotFound:
		maxAge = s.notFoundMaxAge
	case http.StatusServiceUnavailable:
		if w.Header().Get("Retry-After") == "" {
			w.Header().Set("Retry-After", "30")
		}
	}
	w.Header().Set("Cache-Control", "max-age="+strconv.Itoa(maxAge))
	http.Error(w, error, code)
}

func (s *Server) handleFile(w http.ResponseWriter, r *http.Request, key string, groups map[string]string) {
	ctx := r.Context()
	fileId := groups["fileId"]
	path := groups["path"]
	clientId := groups["clientId"]
	originalKey := clientId + "/files/" + fileId + "/" + path

	if s.knownMissing(ctx, negOriginalKey(originalKey)) {
		s.httpError(w, "File not found", http.StatusNotFound)
		return
	}
	data, contentType, _, allNotFound, err := s.readFirstOriginal(ctx, []string{originalKey})
	if err != nil {
		if !allNotFound {
			log.Printf("Storage error reading %s: %v", originalKey, err)
			s.httpError(w, "Storage unavailable", http.StatusServiceUnavailable)
			return
		}
		s.rememberMissing(originalKey)
		s.httpError(w, "File not found", http.StatusNotFound)
		return
	}

	if contentType == "" {
		contentType = "application/octet-stream"
	}

	// Dual-write the cached copy.
	s.putBoth(ctx, key, data, contentType)

	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", "max-age=31536000")
	w.Write(data)
}

// allowedFormats is the set of output formats the resizer supports. Any
// value outside this set in a trigger payload's "formats" array is a
// validation error.
var allowedFormats = map[string]bool{
	"png":  true,
	"jpg":  true,
	"jpeg": true,
	"webp": true,
	"avif": true,
}

// triggerPayload is the JSON envelope accepted by POST /_/worker/trigger.
// All five fields are documented in the spec; clientId / images / formats
// are required, sizes / version are optional.
type triggerPayload struct {
	ClientID string   `json:"clientId"`
	Version  string   `json:"version"`
	Images   []string `json:"images"`
	Sizes    [][]int  `json:"sizes"`
	Formats  []string `json:"formats"`
}

// authorizeWorkerTrigger validates the per-request `Authorization` header
// against the configured bearer token. Returns true when the request
// should proceed and false when a 401 has already been written to w.
//
// When s.workerAuthToken is empty, no check is performed and the
// function returns true unconditionally (back-compat for deployments
// that don't set WORKER_AUTH_TOKEN).
func (s *Server) authorizeWorkerTrigger(w http.ResponseWriter, r *http.Request) bool {
	if s.workerAuthToken == "" {
		return true
	}

	const prefix = "bearer "
	header := r.Header.Get("Authorization")
	if len(header) < len(prefix) || !strings.EqualFold(header[:len(prefix)], prefix) {
		s.unauthorized(w)
		return false
	}
	provided := header[len(prefix):]

	// Constant-time comparison so per-byte timing doesn't leak the
	// expected token to brute-force attackers.
	if subtle.ConstantTimeCompare([]byte(provided), []byte(s.workerAuthToken)) != 1 {
		s.unauthorized(w)
		return false
	}
	return true
}

// unauthorized writes a 401 response with the standard
// `WWW-Authenticate: Bearer` challenge per RFC 6750.
func (s *Server) unauthorized(w http.ResponseWriter) {
	w.Header().Set("WWW-Authenticate", `Bearer realm="worker-trigger"`)
	w.Header().Set("Cache-Control", "max-age=30")
	http.Error(w, "Unauthorized", http.StatusUnauthorized)
}

func (s *Server) handleWorkerTrigger(w http.ResponseWriter, r *http.Request) {
	// Auth runs BEFORE JSON parsing so unauthorized callers don't waste
	// parse cycles and don't generate noisy 400 log lines on garbage
	// bodies.
	if !s.authorizeWorkerTrigger(w, r) {
		return
	}

	var payload triggerPayload
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
		s.httpError(w, "Invalid request body: "+err.Error(), http.StatusBadRequest)
		return
	}

	// Required fields.
	if payload.ClientID == "" {
		s.httpError(w, "clientId is required", http.StatusBadRequest)
		return
	}
	if len(payload.Images) == 0 {
		s.httpError(w, "images must be a non-empty array", http.StatusBadRequest)
		return
	}
	if len(payload.Formats) == 0 {
		s.httpError(w, "formats must be a non-empty array", http.StatusBadRequest)
		return
	}
	for _, f := range payload.Formats {
		if !allowedFormats[strings.ToLower(f)] {
			s.httpError(w, "invalid format "+strconv.Quote(f)+
				" (allowed: png, jpg, jpeg, webp, avif)", http.StatusBadRequest)
			return
		}
	}

	// Optional fields with structural validation.
	for i, row := range payload.Sizes {
		if len(row) != 2 {
			s.httpError(w, "sizes["+strconv.Itoa(i)+
				"] must have exactly two integers [width, height]",
				http.StatusBadRequest)
			return
		}
		if row[0] < 0 || row[1] < 0 {
			s.httpError(w, "sizes["+strconv.Itoa(i)+
				"] must contain non-negative integers",
				http.StatusBadRequest)
			return
		}
	}

	// Version: defaults to 3 when absent or empty; non-numeric → 400.
	version := 3
	if payload.Version != "" {
		v, err := strconv.Atoi(payload.Version)
		if err != nil || v < 0 {
			s.httpError(w, "version must be a non-negative integer string (e.g. \"3\")",
				http.StatusBadRequest)
			return
		}
		version = v
	}

	// A prewarm trigger means these originals exist now (the catalog
	// system triggers after uploading), so forget any earlier "missing".
	for _, img := range payload.Images {
		s.negative.Remove(negOriginalKey(img))
	}

	req := worker.BatchRequest{
		// The access-log middleware has already set the request's
		// correlation id on the response; reuse it so the batch's log
		// line can be joined to this request's.
		BatchID:  w.Header().Get("X-Request-ID"),
		ClientID: payload.ClientID,
		Version:  version,
		Images:   payload.Images,
		Sizes:    payload.Sizes,
		Formats:  payload.Formats,
	}

	// Queue the batch rather than start it: an unbounded goroutine per
	// trigger let a burst of triggers resize on every core at once. When
	// the queue is full the trigger gets 503. The caller does not retry on
	// its own; a rejected batch is simply not prewarmed until it is
	// triggered again, and its variants are rendered on first request.
	sizes := len(payload.Sizes)
	if sizes == 0 {
		sizes = s.worker.DefaultSizeCount()
	}
	outputs := int64(len(payload.Images) * sizes * len(payload.Formats))
	s.startWorkers.Do(s.runBatchWorkers)
	if !s.enqueueBatch(queuedBatch{req: req, outputs: outputs}) {
		log.Printf("Worker queue full (%d outputs waiting), rejecting batch clientId=%s with %d outputs",
			atomic.LoadInt64(&s.queuedOutputs), req.ClientID, outputs)
		w.Header().Set("Retry-After", "60")
		s.httpError(w, "Worker queue full", http.StatusServiceUnavailable)
		return
	}

	w.WriteHeader(http.StatusAccepted)
	w.Write([]byte("Accepted"))
}

// runBatchWorkers creates the batch queue and starts the goroutines that
// drain it. Runs once, on the first trigger.
func (s *Server) runBatchWorkers() {
	s.batchQueue = make(chan queuedBatch, maxQueuedBatches)
	for i := 0; i < s.workerBatches; i++ {
		go func() {
			for qb := range s.batchQueue {
				atomic.AddInt64(&s.queuedOutputs, -qb.outputs)
				if err := s.worker.ProcessBatch(context.Background(), qb.req); err != nil {
					log.Printf("Worker processing error for batch clientId=%s: %v", qb.req.ClientID, err)
				}
			}
		}()
	}
}

// enqueueBatch adds qb unless the outputs already waiting plus qb's would
// exceed the bound. An empty queue always takes the batch.
func (s *Server) enqueueBatch(qb queuedBatch) bool {
	for {
		queued := atomic.LoadInt64(&s.queuedOutputs)
		if queued > 0 && queued+qb.outputs > int64(s.workerQueueOutputs) {
			return false
		}
		if atomic.CompareAndSwapInt64(&s.queuedOutputs, queued, queued+qb.outputs) {
			break
		}
	}
	select {
	case s.batchQueue <- qb:
		return true
	default:
		atomic.AddInt64(&s.queuedOutputs, -qb.outputs)
		return false
	}
}

// errResizeBusy means no resize slot came free within resizeWaitTimeout.
var errResizeBusy = errors.New("no resize slot within the wait timeout")

// statusClientClosedRequest is nginx's non-standard status for a request
// the client abandoned; it keeps those apart from real errors in the log.
const statusClientClosedRequest = 499

// resize runs one resize for an HTTP request under the shared limiter.
// The time spent waiting for a slot is logged as resize_wait_ms and is
// not part of the "resize" phase.
//
// The wait is bounded by resizeWaitTimeout: running out of it returns
// errResizeBusy (answer 503); the request ending first returns ctx's
// error (the client went away).
func (s *Server) resize(ctx context.Context, data []byte, opts types.ImageOptions) ([]byte, string, error) {
	waitCtx := ctx
	if s.resizeWaitTimeout > 0 {
		var cancel context.CancelFunc
		waitCtx, cancel = context.WithTimeout(ctx, s.resizeWaitTimeout)
		defer cancel()
	}
	release, wait, err := s.limiter.AcquireHTTP(waitCtx)
	accesslog.StatsFromContext(ctx).AddResizeWait(wait)
	if err != nil {
		if ctx.Err() != nil {
			return nil, "", ctx.Err()
		}
		return nil, "", errResizeBusy
	}
	defer release()
	var out []byte
	var contentType string
	err = s.time(ctx, "resize", func() error {
		var e error
		out, contentType, e = s.resizer.Resize(data, opts)
		return e
	})
	return out, contentType, err
}

func (s *Server) getNormalizedKey(groups map[string]string, regexType int) string {
	clientId := groups["clientId"]
	group := groups["group"]
	images := groups["images"]
	folder := groups["folder"]
	path := groups["path"]
	version := groups["version"]
	if version == "" {
		if regexType == 3 {
			version = "0"
		} else {
			version = "1"
		}
	}

	var sb strings.Builder
	sb.WriteString(clientId)
	if group != "" {
		sb.WriteString("-")
		sb.WriteString(group)
	}
	sb.WriteString("/")
	sb.WriteString(version)
	sb.WriteString("/")
	if images != "" {
		sb.WriteString(images)
	}
	if regexType == 1 {
		sb.WriteString(folder)
		sb.WriteString("/")
		sb.WriteString(groups["width"])
		sb.WriteString("/")
		sb.WriteString(groups["height"])
		sb.WriteString("/")
	} else if regexType == 3 {
		sb.WriteString(folder)
		sb.WriteString("/")
	}
	// The alpha override segment is part of the cache key so `flat/`, `alpha/`
	// and the default cache as distinct variants of the same source.
	if alpha := groups["alpha"]; alpha != "" {
		sb.WriteString(alpha)
		sb.WriteString("/")
	}
	sb.WriteString(path)
	return sb.String()
}

// splitOutputFormat separates the requested output format from a filename.
// The format is always the last dot-suffix. A compound extension such as
// "foo.png.webp" additionally strips the original extension to recover the
// source name; a plain "foo.jpg" keeps its name intact.
//
// Extracted from handleResize so the /_p/ route uses the same rule rather
// than a second implementation of it.
func splitOutputFormat(path string) (string, string) {
	parts := strings.Split(path, ".")
	if len(parts) < 2 {
		return path, ""
	}
	format := parts[len(parts)-1]
	// Only strip the extension if it is named like ".png.webp" or
	// ".jpg.avif" (3 or more parts)
	if len(parts) > 2 {
		return strings.Join(parts[:len(parts)-1], "."), format
	}
	return path, format
}

// originCandidateKeys returns, in priority order, every origin-bucket key
// the source image might live under. The upstream catalog system has used
// more than one layout over time, so a miss on the primary key is not
// conclusive.
//
// Extracted verbatim from handleResize so the /_p/ route resolves sources
// identically. Order matters: callers stop at the first key that resolves.
func originCandidateKeys(clientId, folder, path, format string) []string {
	var keys []string
	seen := make(map[string]bool)
	addKey := func(k string) {
		if k != "" && !seen[k] {
			keys = append(keys, k)
			seen[k] = true
		}
	}

	originalKey := clientId + "/catalog/" + folder + "/images/" + path
	addKey(originalKey)
	if format != "" {
		addKey(originalKey + "." + format)
	}
	altKey := clientId + "/images/" + folder + "/" + path
	addKey(altKey)
	if format != "" {
		addKey(altKey + "." + format)
	}

	// Fallback: if path has an extension, try common ones
	if lastDot := strings.LastIndex(path, "."); lastDot > 0 {
		basePath := path[:lastDot]
		for _, ext := range []string{"jpg", "jpeg", "png", "webp", "gif", "avif"} {
			addKey(clientId + "/catalog/" + folder + "/images/" + basePath + "." + ext)
			addKey(clientId + "/images/" + folder + "/" + basePath + "." + ext)
		}
		addKey(clientId + "/catalog/" + folder + "/images/" + basePath)
		addKey(clientId + "/images/" + folder + "/" + basePath)
	}
	return keys
}

func getNamedGroups(re *regexp.Regexp, s string) map[string]string {
	match := re.FindStringSubmatch(s)
	if match == nil {
		return nil
	}
	result := make(map[string]string)
	for i, name := range re.SubexpNames() {
		if i != 0 && name != "" {
			result[name] = match[i]
		}
	}
	return result
}

// time wraps an S3 or resize call site, recording the elapsed time under
// phase in the *Timings carried by ctx. When the access-log middleware is
// not installed (e.g. in unit tests that construct Server directly), the
// underlying Timings is a discard no-op so the call site behaves
// identically except for the closure indirection.
func (s *Server) time(ctx context.Context, phase string, fn func() error) error {
	return accesslog.TimingsFromContext(ctx).Track(phase, fn)
}

// isNotFoundErr classifies an error as "object does not exist". Mirrors
// the s3 package's classifier (typed errors first, string fallback for
// S3-compatible providers).
func isNotFoundErr(err error) bool {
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
