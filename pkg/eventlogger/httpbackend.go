package eventlogger

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/semaphoreci/agent/pkg/httputils"
	"github.com/semaphoreci/agent/pkg/random"
	log "github.com/sirupsen/logrus"
)

const (
	MaxLinesPerRequest           = 2000
	MaxBytesPerRequest           = 1024 * 1024
	MaxFlushTimeoutInSeconds     = 900
	DefaultFlushTimeoutInSeconds = 60

	// The end-of-job drain keeps going while the server keeps accepting logs,
	// but never longer than this.
	MaxFlushDuration = 15 * time.Minute

	// Batches read ahead of the one being sent. Each is at most MaxBytesPerRequest.
	batchQueueSize = 2

	// After a failed push, the next request carries half as many bytes, down to
	// this floor (a single larger event still goes out alone). A slow uplink can
	// then still get its logs through a server that reads request bodies under a
	// deadline (loghub2 reads for at most 5s). The size doubles again after
	// growAfterSuccesses accepted requests in a row, the last one under fastRequest.
	MinBytesPerRequest = 64 * 1024
	fastRequest        = time.Second
	growAfterSuccesses = 8
)

var errNoMoreSpace = errors.New("no more space available for logs - stopping")

//
// The HTTP backend writes every event to a local file first, so a job never
// waits on the log server. Two goroutines then push the file to the server,
// in order:
//
//   - the batcher reads complete events from the file into batches of at most
//     LinesPerRequest events and MaxBytesPerRequest bytes, and hands them over
//     on a bounded channel. A full batch goes out right away; a partial one
//     waits for the usual 1.5-3s interval, so quiet jobs do not send more
//     requests than before.
//
//   - the sender posts one batch at a time and retries it until the server
//     accepts it, the server says there is no more space (422), or we give up.
//     After a failure it sends the batch in smaller requests (see requestSizer),
//     so a slow uplink still gets through a server that reads bodies under a
//     deadline.
//
// Memory stays bounded by the batch size and the channel size; the backlog
// lives in the file.
//
// Request bodies are gzip-compressed once the server answers with
// "Accept-Encoding: gzip" (RFC 7694), until a compressed request goes wrong
// (see needsPlainResend). Batches are sized by their uncompressed bytes.
//

type logBatch struct {
	startFrom     int
	nextStartFrom int
	nextOffset    int64
	body          []byte
}

type HTTPBackend struct {
	client             *http.Client
	fileBackend        FileBackend
	config             HTTPBackendConfig
	maxBytesPerRequest int
	minBytesPerRequest int
	maxFlushDuration   time.Duration

	// Owned by the sender goroutine.
	startFrom         int
	sizer             *requestSizer
	serverAcceptsGzip bool
	gzipOff           bool
	gzipWriter        *gzip.Writer

	written      atomic.Int64
	writtenBytes atomic.Int64
	pushed       atomic.Int64
	useArtifact  atomic.Bool

	wake      chan struct{}
	batches   chan logBatch
	flushing  chan struct{}
	flushOnce sync.Once
	ctx       context.Context
	cancel    context.CancelFunc
	started   bool
	done      chan struct{}
	batcherWG sync.WaitGroup
}

type HTTPBackendConfig struct {
	URL             string
	UserAgent       string
	Token           string
	LinesPerRequest int

	// The end-of-job drain gives up when the server
	// accepts nothing for this many seconds.
	FlushTimeoutInSeconds int
	RefreshTokenFn        func() (string, error)
}

func NewHTTPBackend(config HTTPBackendConfig) (*HTTPBackend, error) {
	httpBackend, err := newHTTPBackend(config)
	if err != nil {
		return nil, err
	}

	httpBackend.start()

	return httpBackend, nil
}

func newHTTPBackend(config HTTPBackendConfig) (*HTTPBackend, error) {
	if config.LinesPerRequest <= 0 || config.LinesPerRequest > MaxLinesPerRequest {
		return nil, fmt.Errorf("config.LinesPerRequest must be between 1 and %d", MaxLinesPerRequest)
	}

	if config.FlushTimeoutInSeconds <= 0 || config.FlushTimeoutInSeconds > MaxFlushTimeoutInSeconds {
		return nil, fmt.Errorf("config.FlushTimeoutInSeconds must be between 1 and %d", MaxFlushTimeoutInSeconds)
	}

	path := filepath.Join(os.TempDir(), fmt.Sprintf("job_log_%d.json", time.Now().UnixNano()))

	// The API will instruct the HTTP backend when to stop
	// streaming logs due to their size hitting the limits.
	// We don't need to impose any limits on the underlying file backend.
	fileBackend, err := NewFileBackend(path, math.MaxInt32)
	if err != nil {
		return nil, err
	}

	ctx, cancel := context.WithCancel(context.Background())

	httpBackend := HTTPBackend{
		client: &http.Client{
			Timeout: 30 * time.Second,
		},
		fileBackend:        *fileBackend,
		startFrom:          0,
		config:             config,
		maxBytesPerRequest: MaxBytesPerRequest,
		minBytesPerRequest: MinBytesPerRequest,
		maxFlushDuration:   MaxFlushDuration,
		wake:               make(chan struct{}, 1),
		batches:            make(chan logBatch, batchQueueSize),
		flushing:           make(chan struct{}),
		ctx:                ctx,
		cancel:             cancel,
		done:               make(chan struct{}),
	}

	return &httpBackend, nil
}

func (l *HTTPBackend) start() {
	log.Infof("Logs will be pushed to %s", l.config.URL)

	l.started = true
	l.batcherWG.Add(1)
	go l.readBatches()
	go l.sendBatches()
}

func (l *HTTPBackend) Open() error {
	return l.fileBackend.Open()
}

func (l *HTTPBackend) Write(event interface{}) error {
	n, err := l.fileBackend.write(event)
	if err != nil {
		return err
	}

	l.writtenBytes.Add(int64(n))
	l.written.Add(1)

	// Wake the batcher up, without ever blocking the writer.
	select {
	case l.wake <- struct{}{}:
	default:
	}

	return nil
}

func (l *HTTPBackend) Read(startFrom, maxLines int, writer io.Writer) (int, error) {
	return l.fileBackend.Read(startFrom, maxLines, writer)
}

func (l *HTTPBackend) Iterate(fn func([]byte) error) error {
	return l.fileBackend.Iterate(fn)
}

func (l *HTTPBackend) isFlushing() bool {
	select {
	case <-l.flushing:
		return true
	default:
		return false
	}
}

// readBatches is the batcher goroutine.
func (l *HTTPBackend) readBatches() {
	defer l.batcherWG.Done()
	defer close(l.batches)

	offset := int64(0)
	line := 0
	nextSendAt := time.Time{}

	for {
		// Read the flushing state before the counters: once flushing,
		// no more events are written, so the counters are final.
		flushing := l.isFlushing()
		pendingLines := l.written.Load() - int64(line)
		pendingBytes := l.writtenBytes.Load() - offset

		if pendingLines == 0 {
			if flushing {
				return
			}

			select {
			case <-l.wake:
			case <-l.flushing:
			case <-l.ctx.Done():
				return
			}

			continue
		}

		full := pendingLines >= int64(l.config.LinesPerRequest) || pendingBytes >= int64(l.maxBytesPerRequest)
		if !full && !flushing {
			if wait := time.Until(nextSendAt); wait > 0 {
				timer := time.NewTimer(wait)
				select {
				case <-timer.C:
				case <-l.wake:
				case <-l.flushing:
				case <-l.ctx.Done():
					timer.Stop()
					return
				}

				timer.Stop()
				continue
			}
		}

		batch, err := l.readBatch(offset, line)
		if err != nil {
			log.Errorf("Error reading logs to push: %v", err)
			if !l.sleep(time.Second) {
				return
			}

			continue
		}

		if batch.nextStartFrom == line {
			// The event is still being written.
			if !l.sleep(10 * time.Millisecond) {
				return
			}

			continue
		}

		select {
		case l.batches <- batch:
		case <-l.ctx.Done():
			return
		}

		offset = batch.nextOffset
		line = batch.nextStartFrom
		nextSendAt = time.Now().Add(l.delay())
	}
}

// readBatch reads complete events from the file, starting at offset.
func (l *HTTPBackend) readBatch(offset int64, startFrom int) (logBatch, error) {
	batch := logBatch{startFrom: startFrom, nextStartFrom: startFrom, nextOffset: offset}

	// #nosec
	file, err := os.Open(l.fileBackend.path)
	if err != nil {
		return batch, err
	}

	defer file.Close()

	if _, err := file.Seek(offset, io.SeekStart); err != nil {
		return batch, err
	}

	reader := bufio.NewReaderSize(file, 64*1024)
	body := bytes.NewBuffer(make([]byte, 0, 64*1024))

	for batch.nextStartFrom-startFrom < l.config.LinesPerRequest {
		event, err := reader.ReadBytes('\n')
		if err != nil {
			if err == io.EOF {
				// A partial event is still being written; it goes in a later batch.
				break
			}

			return batch, err
		}

		if body.Len() > 0 && body.Len()+len(event) > l.maxBytesPerRequest {
			break
		}

		body.Write(event)
		batch.nextStartFrom++
		batch.nextOffset += int64(len(event))
	}

	batch.body = body.Bytes()
	return batch, nil
}

// sendBatches is the sender goroutine.
func (l *HTTPBackend) sendBatches() {
	defer close(l.done)

	l.sizer = newRequestSizer(l.minBytesPerRequest, l.maxBytesPerRequest)
	sizer := l.sizer

	for batch := range l.batches {
		for {
			part, rest := splitBatch(batch, sizer.limit)

			startedAt := time.Now()
			err := l.sendBatch(part)
			if err == nil {
				sizer.succeeded(time.Since(startedAt))
				if len(rest.body) == 0 {
					break
				}

				batch = rest
				continue
			}

			if errors.Is(err, errNoMoreSpace) {
				log.Errorf("Error pushing logs: %v", err)
				l.cancel()
				return
			}

			if l.ctx.Err() != nil {
				return
			}

			// Retried, smaller, until the server accepts it or we give up on close.
			sizer.failed()
			log.Errorf("Error pushing logs: %v - next request up to %d bytes", err, sizer.limit)
			if !l.sleep(l.delay()) {
				return
			}
		}
	}

	log.Info("Stopped pushing logs.")
}

// splitBatch returns the leading events of batch that fit in limit bytes
// (always at least one event) and the rest of the batch.
func splitBatch(batch logBatch, limit int) (logBatch, logBatch) {
	if len(batch.body) <= limit {
		return batch, logBatch{startFrom: batch.nextStartFrom, nextStartFrom: batch.nextStartFrom, nextOffset: batch.nextOffset}
	}

	cut := 0
	events := 0
	for cut < len(batch.body) {
		end := bytes.IndexByte(batch.body[cut:], '\n')
		if end < 0 {
			end = len(batch.body)
		} else {
			end += cut + 1
		}

		if events > 0 && end > limit {
			break
		}

		cut = end
		events++
	}

	part := logBatch{
		startFrom:     batch.startFrom,
		nextStartFrom: batch.startFrom + events,
		body:          batch.body[:cut],
	}

	rest := logBatch{
		startFrom:     part.nextStartFrom,
		nextStartFrom: batch.nextStartFrom,
		nextOffset:    batch.nextOffset,
		body:          batch.body[cut:],
	}

	return part, rest
}

// requestSizer picks the byte size of the next push request:
// halved after a failure, doubled after growAfterSuccesses accepted requests
// in a row of which the last took under fastRequest, within
// [min, max] (min is lowered to max if larger). Owned by the sender goroutine.
type requestSizer struct {
	limit  int
	min    int
	max    int
	streak int
}

func newRequestSizer(min, max int) *requestSizer {
	if max < min {
		min = max
	}

	return &requestSizer{limit: max, min: min, max: max}
}

func (s *requestSizer) failed() {
	s.streak = 0
	s.limit /= 2
	if s.limit < s.min {
		s.limit = s.min
	}
}

func (s *requestSizer) succeeded(took time.Duration) {
	s.streak++
	if s.streak < growAfterSuccesses || took >= fastRequest || s.limit >= s.max {
		return
	}

	s.streak = 0
	s.limit *= 2
	if s.limit > s.max {
		s.limit = s.max
	}
}

func (l *HTTPBackend) sleep(d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()

	select {
	case <-timer.C:
		return true
	case <-l.ctx.Done():
		return false
	}
}

/*
 * The delay before sending a partial batch, or retrying a failed one.
 * Note that this isn't a rate,
 * but a delay between the end of one request and the start of the next one.
 */
func (l *HTTPBackend) delay() time.Duration {

	/*
	 * if we are flushing,
	 * we use a tighter range of 250ms - 500ms.
	 */
	if l.isFlushing() {
		delay, _ := random.DurationInRange(250, 500)
		return *delay
	}

	/*
	 * if we are not flushing,
	 * we use a wider range of 1500ms - 3000ms.
	 */
	delay, _ := random.DurationInRange(1500, 3000)
	return *delay
}

func (l *HTTPBackend) sendBatch(batch logBatch) error {
	url := fmt.Sprintf("%s?start_from=%d", l.config.URL, batch.startFrom)
	body, compressed := l.encode(batch.body)
	if compressed {
		log.Infof("Pushing next batch of logs with %d log events (%d bytes, %d gzipped)...", batch.nextStartFrom-batch.startFrom, len(batch.body), len(body))
	} else {
		log.Infof("Pushing next batch of logs with %d log events (%d bytes)...", batch.nextStartFrom-batch.startFrom, len(batch.body))
	}

	response, err := l.post(url, body, compressed)
	if err != nil {
		return err
	}

	// The token issued for the agent expired.
	// Refresh it and resend the same batch once, immediately.
	if response.StatusCode == http.StatusUnauthorized {
		newToken, err := l.config.RefreshTokenFn()
		if err != nil {
			return fmt.Errorf("request to %s failed: %s; token refresh failed: %w", url, response.Status, err)
		}

		l.config.Token = newToken
		log.Infof("Retrying log push with refreshed token...")
		response, err = l.post(url, body, compressed)
		if err != nil {
			return err
		}
	}

	// Plain bodies work with every server. Sending the batch again at the same
	// position replaces whatever a server that did not decode it stored.
	if compressed && needsPlainResend(response) {
		log.Warnf("Compressed log push got %s without gzip support in the answer - sending logs uncompressed from now on", response.Status)
		l.gzipOff = true
		response, err = l.post(url, batch.body, false)
		if err != nil {
			return err
		}
	}

	if httputils.AcceptsGzip(response.Header) {
		l.serverAcceptsGzip = true
	}

	switch response.StatusCode {

	// Everything went fine,
	// just update the index and move on.
	case http.StatusOK:
		l.startFrom = batch.nextStartFrom
		l.pushed.Store(int64(batch.nextStartFrom))
		return nil

	// No more space is available for this job's logs.
	// The API will keep rejecting the requests if we keep sending them, so just stop.
	case http.StatusUnprocessableEntity:
		l.useArtifact.Store(true)
		return errNoMoreSpace

	// The refreshed token was rejected too.
	case http.StatusUnauthorized:
		return fmt.Errorf("request to %s failed after token refresh: %s", url, response.Status)

	// something else went wrong
	default:
		return fmt.Errorf("request to %s failed: %s", url, response.Status)
	}
}

// needsPlainResend reports whether the answer to a compressed batch leaves
// doubt that the server decoded it: an accepted batch without the server
// saying it reads gzip, or a client error that may come from the encoding.
func needsPlainResend(response *http.Response) bool {
	switch response.StatusCode {
	case http.StatusOK:
		return !httputils.AcceptsGzip(response.Header)
	case http.StatusUnauthorized, http.StatusUnprocessableEntity:
		return false
	default:
		return response.StatusCode >= 400 && response.StatusCode < 500
	}
}

// encode returns the body to send and whether it is gzip-compressed.
func (l *HTTPBackend) encode(body []byte) ([]byte, bool) {
	if !l.serverAcceptsGzip || l.gzipOff {
		return body, false
	}

	buffer := bytes.NewBuffer(make([]byte, 0, len(body)/4))
	if l.gzipWriter == nil {
		// BestSpeed is a valid level, so this never fails.
		l.gzipWriter, _ = gzip.NewWriterLevel(buffer, gzip.BestSpeed)
	} else {
		l.gzipWriter.Reset(buffer)
	}

	if _, err := l.gzipWriter.Write(body); err != nil {
		log.Errorf("Error compressing logs: %v - sending them uncompressed", err)
		return body, false
	}

	if err := l.gzipWriter.Close(); err != nil {
		log.Errorf("Error compressing logs: %v - sending them uncompressed", err)
		return body, false
	}

	return buffer.Bytes(), true
}

// post sends one batch of logs. The response body is drained and closed
// before returning, so callers can only inspect the status and headers.
func (l *HTTPBackend) post(url string, body []byte, compressed bool) (*http.Response, error) {
	request, err := http.NewRequestWithContext(l.ctx, "POST", url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}

	request.Header.Set("Content-Type", "text/plain")
	if compressed {
		request.Header.Set("Content-Encoding", "gzip")
	}

	request.Header.Set("Authorization", fmt.Sprintf("Bearer %s", l.config.Token))
	request.Header.Set("User-Agent", l.config.UserAgent)
	response, err := l.client.Do(request)
	if err != nil {
		return nil, err
	}

	// Draining lets the connection be reused; the cap bounds the cost of a large error page.
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 4<<10))
	_ = response.Body.Close()

	return response, nil
}

// waitForPush waits until every event was pushed. It gives up when the server
// accepts nothing for FlushTimeoutInSeconds, or after maxFlushDuration overall.
func (l *HTTPBackend) waitForPush() bool {
	stallTimeout := time.Duration(l.config.FlushTimeoutInSeconds) * time.Second
	start := time.Now()
	lastProgress := start
	lastPushed := l.pushed.Load()

	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-l.done:
			return true

		case <-ticker.C:
			if pushed := l.pushed.Load(); pushed != lastPushed {
				lastPushed = pushed
				lastProgress = time.Now()
			}

			if time.Since(lastProgress) > stallTimeout {
				log.Errorf(
					"Could not push all logs to %s - giving up: no progress for %v, %d of %d log events pushed",
					l.config.URL, stallTimeout, lastPushed, l.written.Load(),
				)
				return false
			}

			if time.Since(start) > l.maxFlushDuration {
				log.Errorf(
					"Could not push all logs to %s - giving up: still pushing after %v, %d of %d log events pushed",
					l.config.URL, l.maxFlushDuration, lastPushed, l.written.Load(),
				)
				return false
			}
		}
	}
}

func (l *HTTPBackend) CloseWithOptions(options CloseOptions) error {
	/*
	 * Push all the remaining logs. We keep going while the server keeps
	 * accepting them, and give up if it stops (see waitForPush).
	 */
	l.flushOnce.Do(func() { close(l.flushing) })

	pushedAll := true
	if l.started {
		log.Printf("Waiting for all logs to be flushed...")
		pushedAll = l.waitForPush()

		// Stop both goroutines before the file goes away.
		l.cancel()
		<-l.done
		l.batcherWG.Wait()
	}

	l.cancel()

	// If we gave up before the server had every event, the log on the server
	// is incomplete: treat it as trimmed, so the full log goes up as an artifact.
	if options.OnClose != nil {
		options.OnClose(l.useArtifact.Load() || !pushedAll)
	}

	return l.fileBackend.Close()
}

func (l *HTTPBackend) Close() error {
	return l.CloseWithOptions(CloseOptions{})
}
