package eventlogger

import (
	"bufio"
	"bytes"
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
//
// Memory stays bounded by the batch size and the channel size; the backlog
// lives in the file.
//

type logBatch struct {
	startFrom     int
	nextStartFrom int
	nextOffset    int64
	full          bool
	body          []byte
}

type HTTPBackend struct {
	client             *http.Client
	fileBackend        FileBackend
	config             HTTPBackendConfig
	maxBytesPerRequest int
	maxFlushDuration   time.Duration

	// Owned by the sender goroutine.
	startFrom int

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
			batch.full = true
			break
		}

		body.Write(event)
		batch.nextStartFrom++
		batch.nextOffset += int64(len(event))
	}

	if batch.nextStartFrom-startFrom >= l.config.LinesPerRequest {
		batch.full = true
	}

	batch.body = body.Bytes()
	return batch, nil
}

// sendBatches is the sender goroutine.
func (l *HTTPBackend) sendBatches() {
	defer close(l.done)

	for batch := range l.batches {
		for {
			err := l.sendBatch(batch)
			if err == nil {
				break
			}

			if errors.Is(err, errNoMoreSpace) {
				log.Errorf("Error pushing logs: %v", err)
				l.cancel()
				return
			}

			if l.ctx.Err() != nil {
				return
			}

			// Retried until the server accepts it or we give up on close.
			log.Errorf("Error pushing logs: %v", err)
			if !l.sleep(l.delay()) {
				return
			}
		}
	}

	log.Info("Stopped pushing logs.")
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
	log.Infof("Pushing next batch of logs with %d log events (%d bytes)...", batch.nextStartFrom-batch.startFrom, len(batch.body))

	url := fmt.Sprintf("%s?start_from=%d", l.config.URL, batch.startFrom)
	response, err := l.post(url, batch.body)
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
		response, err = l.post(url, batch.body)
		if err != nil {
			return err
		}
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

// post sends one batch of logs. The response body is drained and closed
// before returning, so callers can only inspect the status.
func (l *HTTPBackend) post(url string, body []byte) (*http.Response, error) {
	request, err := http.NewRequestWithContext(l.ctx, "POST", url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}

	request.Header.Set("Content-Type", "text/plain")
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

	if l.started {
		log.Printf("Waiting for all logs to be flushed...")
		_ = l.waitForPush()

		// Stop both goroutines before the file goes away.
		l.cancel()
		<-l.done
		l.batcherWG.Wait()
	}

	l.cancel()

	if options.OnClose != nil {
		options.OnClose(l.useArtifact.Load())
	}

	return l.fileBackend.Close()
}

func (l *HTTPBackend) Close() error {
	return l.CloseWithOptions(CloseOptions{})
}
