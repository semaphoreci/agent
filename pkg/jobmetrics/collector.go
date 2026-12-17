// Package jobmetrics samples the machine's resource usage while a job runs and
// pushes it, tagged with the index of the running command, to a metrics
// endpoint.
//
// Authentication: the job's callback token is exchanged at
// POST <url>/api/v1/token/<job_id> for a short-lived ingest token scoped to
// the job, which authenticates POST <url>/api/v1/ingest/<job_id>: one request
// every 2 seconds carrying the pending metrics and the pending log events (see
// LogPusher), as a protobuf IngestRequest (ingest.proto, wire.go), gzipped
// when it is GzipMinBytes or larger. A 401 on push triggers a new exchange.
//
// The collector never blocks or fails the job: every error is logged and
// the data is buffered (bounded) or dropped. A panic anywhere in the
// collector is recovered and logged, and turns the collector off for the
// rest of the job.
package jobmetrics

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	pb "github.com/semaphoreci/agent/pkg/jobmetrics/ingestpb"
	"google.golang.org/protobuf/proto"
	"unicode/utf8"

	log "github.com/sirupsen/logrus"
)

// Wire format limits (must match the server).
const (
	MaxSamplesPerBatch = 60
	MaxEventsPerBatch  = 100
	MaxTextRunes       = 200
	MaxCommandIndex    = 10000
	MaxBatchBytes      = 64 * 1024 // encoded metrics section
	maxBytesDelta      = 64 << 30
	maxOpsDelta        = 100_000_000
	maxPktsDelta       = 1_000_000_000
	maxPeers           = 1_000_000
)

// Defaults.
const (
	DefaultSampleInterval = 2 * time.Second
	// Metrics and logs go out together every 2 s, one sample per push in
	// steady state. Nothing is flushed early: a burst of log output waits
	// for the next push (or for Stop).
	DefaultFlushInterval = 2 * time.Second
	// About 30 minutes of samples when the endpoint is unreachable.
	DefaultMaxBuffered = 900
	// Connection tracking is read on every this many samples (the table
	// can be large); the samples in between repeat the last reading.
	conntrackEvery = 5
	// Consecutive rejected batches before the collector gives up.
	maxConsecutiveRejects = 5
)

// Options configures a collector.
type Options struct {
	URL           string // base URL of the metrics endpoint
	JobID         string
	CallbackToken string
	AgentVersion  string
	Client        *http.Client
	UserAgent     string
	FS            ProcFS

	SampleInterval time.Duration
	FlushInterval  time.Duration
	MaxBuffered    int
	Now            func() time.Time
}

// Sample is one reading. Counters are deltas since the previous sample.
// CPU and Steal are percentages rounded to hundredths, as they are sent.
type Sample struct {
	T     int64   `json:"t"`
	CI    int64   `json:"ci"`
	CPU   float64 `json:"cpu"`
	Steal float64 `json:"st"`
	Mem   int64   `json:"mem"`
	DR    uint64  `json:"dr"`
	DW    uint64  `json:"dw"`
	DRO   uint64  `json:"dro"`
	DWO   uint64  `json:"dwo"`
	RX    uint64  `json:"rx"`
	TX    uint64  `json:"tx"`
	RXP   uint64  `json:"rxp"`
	TXP   uint64  `json:"txp"`
	Peers int64   `json:"peers"`
	UDP   int64   `json:"udp"`
}

// Event is a command boundary or the end of the job.
type Event struct {
	Type           string  `json:"type"`
	T              int64   `json:"t"`
	CI             *int64  `json:"ci,omitempty"`
	Text           *string `json:"text,omitempty"`
	Exit           *int64  `json:"exit,omitempty"`
	DurMs          *int64  `json:"dur_ms,omitempty"`
	SamplesTaken   *int64  `json:"samples_taken,omitempty"`
	SamplesDropped *int64  `json:"samples_dropped,omitempty"`
}

// Meta describes the machine.
type Meta struct {
	NCPU     int64 `json:"ncpu"`
	MemTotal int64 `json:"mem_total"`
}

// Collector samples and pushes. Safe for concurrent use.
type Collector struct {
	opts Options

	mu          sync.Mutex
	ci          int64
	nextCI      int64
	cmdStart    time.Time
	samples     []Sample
	events      []Event
	meta        *Meta
	metaSent    bool
	taken       int64
	dropped     int64
	prev        *Counters
	reads       int64 // counter reads, for the conntrack cadence
	lastSampleT int64
	token       string
	tokenExp    time.Time // zero when unknown
	finishing   bool      // the job finished: no early token refresh
	stopped     bool      // endpoint told us to stop, or too many rejects
	rejects     int

	// A batch whose outcome is unknown (timeout, connection error, 5xx)
	// is resent byte for byte (the same message, which holds copies of
	// the values, encodes to the same bytes), so a 409 on the resend means
	// the server stored exactly that batch. pinNS and pinNE are the
	// buffered samples and events it holds, always at the head of the
	// buffers.
	pinBody *pb.Metrics
	pinNS   int
	pinNE   int

	logs *LogPusher

	// Set after a recovered panic: the collector does nothing more for
	// this job. Read without c.mu, so a panic that left state half
	// updated never blocks the job.
	disabled atomic.Bool

	pushMu    sync.Mutex // one push at a time
	cancel    context.CancelFunc
	done      chan struct{}
	startOnce sync.Once
	stopOnce  sync.Once
}

// New returns a collector, or nil when metrics are not configured for this job.
func New(o Options) *Collector {
	if o.URL == "" || o.JobID == "" || o.CallbackToken == "" {
		return nil
	}
	// The sampler reads Linux's /proc; elsewhere only a custom root works.
	if runtime.GOOS != "linux" && o.FS.Proc == "" {
		return nil
	}
	if o.Client == nil {
		o.Client = &http.Client{Timeout: 10 * time.Second}
	}
	if o.FS.Proc == "" {
		o.FS = DefaultFS
	}
	if o.SampleInterval <= 0 {
		o.SampleInterval = DefaultSampleInterval
	}
	if o.FlushInterval <= 0 {
		o.FlushInterval = DefaultFlushInterval
	}
	if o.MaxBuffered <= 0 {
		o.MaxBuffered = DefaultMaxBuffered
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	o.URL = strings.TrimRight(o.URL, "/")
	o.AgentVersion = agentVersion(o.AgentVersion)
	return &Collector{opts: o, ci: -1}
}

// Start begins sampling and pushing in the background.
func (c *Collector) Start() {
	if c == nil || c.disabled.Load() {
		return
	}
	defer c.recoverPanic("start")
	c.startOnce.Do(func() {
		ctx, cancel := context.WithCancel(context.Background())
		c.mu.Lock()
		c.cancel = cancel
		c.done = make(chan struct{})
		c.mu.Unlock()
		// The loop starts even when the baseline panics, so done always
		// closes; a disabled loop returns at once.
		defer func() { go c.loop(ctx) }()
		c.sample() // baseline for the deltas
	})
}

// loop samples and pushes on separate goroutines, so a slow endpoint
// never delays a sample. A panic in either one turns the collector off and
// ends both.
func (c *Collector) loop(ctx context.Context) {
	defer close(c.done)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var wg sync.WaitGroup
	run := func(where string, d time.Duration, fn func()) {
		defer wg.Done()
		defer cancel()
		defer c.recoverPanic(where)
		c.every(ctx, d, fn)
	}
	wg.Add(2)
	go run("sampler", c.opts.SampleInterval, c.sample)
	go run("pusher", c.opts.FlushInterval, func() { c.push(ctx) })
	wg.Wait()
}

func (c *Collector) every(ctx context.Context, d time.Duration, fn func()) {
	t := time.NewTicker(d)
	defer t.Stop()
	for !c.disabled.Load() {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if !c.disabled.Load() {
				fn()
			}
		}
	}
}

// recoverPanic is deferred by every entry point of the collector: the job
// path calls (Start, the command hooks, Stop) and the background loops. It
// recovers a panic, logs it with the stack, and turns the collector off for
// the rest of the job. The job and the agent go on.
func (c *Collector) recoverPanic(where string) {
	r := recover()
	if r == nil {
		return
	}
	c.disabled.Store(true)
	msg := fmt.Sprintf("Job metrics: panic in the %s, job metrics are off for the rest of the job: %v\n%s", where, r, debug.Stack())
	log.Error(c.redact(msg))
}

// redact removes the job's tokens from a panic report. It never waits for
// c.mu: the panic may have happened while it was held.
func (c *Collector) redact(s string) string {
	if c.opts.CallbackToken != "" {
		s = strings.ReplaceAll(s, c.opts.CallbackToken, "[redacted]")
	}
	if c.mu.TryLock() {
		tok := c.token
		c.mu.Unlock()
		if tok != "" {
			s = strings.ReplaceAll(s, tok, "[redacted]")
		}
	}
	return s
}

// CommandStarted records the start of the next command.
func (c *Collector) CommandStarted(directive string) {
	if c == nil || c.disabled.Load() {
		return
	}
	defer c.recoverPanic("command started hook")
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.nextCI > MaxCommandIndex {
		c.ci = -1
		return
	}
	c.ci = c.nextCI
	c.nextCI++
	c.cmdStart = c.opts.Now()
	ci, text := c.ci, truncate(directive, MaxTextRunes)
	c.addEvent(Event{Type: "cmd_started", T: c.cmdStart.UnixMilli(), CI: &ci, Text: &text})
}

// CommandFinished records the end of the running command.
func (c *Collector) CommandFinished(exitCode int) {
	if c == nil || c.disabled.Load() {
		return
	}
	defer c.recoverPanic("command finished hook")
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ci < 0 {
		return
	}
	now := c.opts.Now()
	ci := c.ci
	exit := int64(exitCode)
	if exit < -1 || exit > 255 {
		exit = -1
	}
	dur := now.Sub(c.cmdStart).Milliseconds()
	if dur < 0 {
		dur = 0
	}
	c.addEvent(Event{Type: "cmd_finished", T: now.UnixMilli(), CI: &ci, Exit: &exit, DurMs: &dur})
	c.ci = -1
}

// Stop takes a last sample, records the end of the job and pushes what is
// buffered, giving up after timeout.
func (c *Collector) Stop(timeout time.Duration) {
	if c == nil {
		return
	}
	defer c.recoverPanic("final flush")
	c.stopOnce.Do(func() { c.stop(timeout) })
}

func (c *Collector) stop(timeout time.Duration) {
	c.mu.Lock()
	cancel, done := c.cancel, c.done
	c.mu.Unlock()
	if cancel == nil {
		return // never started
	}
	cancel()
	<-done
	if c.disabled.Load() {
		return
	}
	c.sample()
	func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.finishing = true
		taken, dropped := c.taken, c.dropped
		c.addEvent(Event{Type: "job_finished", T: c.opts.Now().UnixMilli(), SamplesTaken: &taken, SamplesDropped: &dropped})
	}()

	ctx, cancelPush := context.WithTimeout(context.Background(), timeout)
	defer cancelPush()
	for i := 0; i < 5 && ctx.Err() == nil; i++ {
		if c.push(ctx) {
			return
		}
		select {
		case <-ctx.Done():
		case <-time.After(500 * time.Millisecond):
		}
	}
	log.Warn("Job metrics: could not push everything before the deadline")
}

// Stats returns how many samples were taken and dropped so far.
func (c *Collector) Stats() (taken, dropped int64) {
	if c == nil {
		return 0, 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.taken, c.dropped
}

// addEvent keeps at most MaxBuffered events; callers hold c.mu.
func (c *Collector) addEvent(e Event) {
	if len(c.events) >= c.opts.MaxBuffered {
		c.events = c.events[1:]
		if c.pinNE > 0 {
			c.pinNE--
		}
	}
	c.events = append(c.events, e)
}

func (c *Collector) sample() {
	if c.disabled.Load() {
		return
	}
	c.mu.Lock()
	withConntrack := c.reads%conntrackEvery == 0
	c.reads++
	c.mu.Unlock()
	cur, err := c.opts.FS.read(withConntrack)
	if err != nil {
		log.Debugf("Job metrics: reading counters: %v", err)
		return
	}
	now := c.opts.Now().UnixMilli()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.stopped {
		return
	}
	if c.meta == nil {
		c.meta = &Meta{NCPU: int64(runtime.NumCPU()), MemTotal: cur.MemTotal}
	}
	prev := c.prev
	if !withConntrack && prev != nil {
		cur.Peers, cur.UDP = prev.Peers, prev.UDP
	}
	c.prev = cur
	if prev == nil {
		return
	}
	// The server accepts at most one sample per second.
	if now-c.lastSampleT < 1000 {
		return
	}
	s := Sample{
		T: now, CI: c.ci, Mem: cur.MemUsed,
		DR: capped(cur.DiskRead, prev.DiskRead, maxBytesDelta), DW: capped(cur.DiskWrite, prev.DiskWrite, maxBytesDelta),
		DRO: capped(cur.DiskROps, prev.DiskROps, maxOpsDelta), DWO: capped(cur.DiskWOps, prev.DiskWOps, maxOpsDelta),
		RX: capped(cur.NetRX, prev.NetRX, maxBytesDelta), TX: capped(cur.NetTX, prev.NetTX, maxBytesDelta),
		RXP: capped(cur.NetRXP, prev.NetRXP, maxPktsDelta), TXP: capped(cur.NetTXP, prev.NetTXP, maxPktsDelta),
		Peers: min(max(cur.Peers, 0), maxPeers), UDP: min(max(cur.UDP, 0), maxPeers),
	}
	if total := delta(cur.CPUTotal, prev.CPUTotal); total > 0 {
		busy := total - min(delta(cur.CPUIdle, prev.CPUIdle), total)
		s.CPU = pct(float64(busy) * 100 / float64(total))
		s.Steal = pct(float64(delta(cur.CPUSteal, prev.CPUSteal)) * 100 / float64(total))
	}
	s.Mem = min(max(s.Mem, 0), c.meta.MemTotal)
	c.lastSampleT = now
	c.taken++
	if len(c.samples) >= c.opts.MaxBuffered {
		c.samples = c.samples[1:]
		c.dropped++
		if c.pinNS > 0 {
			c.pinNS--
		}
	}
	c.samples = append(c.samples, s)
}

// push sends everything buffered, batch by batch. Returns true when nothing is left.
func (c *Collector) push(ctx context.Context) bool {
	c.pushMu.Lock()
	defer c.pushMu.Unlock()
	for ctx.Err() == nil {
		if c.disabled.Load() {
			return true
		}
		mbody, mpending := c.nextMetrics()

		// Logs section: rebuilt every time, the server dedupes by seq.
		lbody := c.logs.section()

		if !mpending && lbody == nil {
			return true
		}
		mres, lres, lnext := resultDrop, resultOK, int64(0)
		if mbody != nil || lbody != nil {
			mres, lres, lnext = c.send(ctx, mbody, lbody)
		}
		if mpending {
			c.applyMetrics(mbody, mres)
		}
		if lbody != nil {
			c.logs.apply(lres, lnext)
		}
		if (mpending && mres == resultRetry) || (lbody != nil && lres == resultRetry) {
			return false
		}
	}
	return false
}

// nextMetrics is the metrics section to send: the pinned batch (outcome
// unknown, resent byte for byte) or the next one from the buffers.
func (c *Collector) nextMetrics() (*pb.Metrics, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.stopped {
		return nil, false
	}
	if c.pinBody != nil {
		return c.pinBody, true
	}
	if len(c.samples) > 0 || len(c.events) > 0 || (!c.metaSent && c.meta != nil) {
		var meta *Meta
		if !c.metaSent {
			meta = c.meta
		}
		var mbody *pb.Metrics
		mbody, c.pinNS, c.pinNE = c.encode(meta)
		return mbody, true
	}
	return nil, false
}

// applyMetrics books the outcome of the metrics section; mbody is the
// batch that was sent.
func (c *Collector) applyMetrics(body *pb.Metrics, res result) {
	c.mu.Lock()
	defer c.mu.Unlock()
	ns, ne := c.pinNS, c.pinNE
	c.pinBody, c.pinNS, c.pinNE = nil, 0, 0
	switch res {
	case resultRetry:
		// Maybe stored: resend the same bytes next time.
		c.pinBody, c.pinNS, c.pinNE = body, ns, ne
	case resultOK, resultDuplicate, resultDrop:
		c.samples = c.samples[ns:]
		c.events = c.events[ne:]
		// The meta went out with this batch. Stored, or the server
		// already has it (409), or it is invalid and resending it
		// gets the same answer (422).
		c.metaSent = true
		if res != resultDrop {
			c.rejects = 0
		} else {
			c.rejects++
			if c.rejects >= maxConsecutiveRejects {
				log.Warn("Job metrics: too many rejected batches, stopping")
				c.stopped = true
			}
		}
	case resultStop:
		// Nothing more is accepted for this job: free the buffers.
		c.stopped = true
		c.samples, c.events = nil, nil
	}
}

type result int

const (
	resultOK result = iota
	resultRetry
	resultDuplicate // the server already has newer samples: drop the batch
	resultDrop      // invalid batch: drop it
	resultStop
)

// encode builds the next batch from the head of the buffers, as large as the
// server takes. Callers hold c.mu.
func (c *Collector) encode(meta *Meta) (*pb.Metrics, int, int) {
	ns := min(len(c.samples), MaxSamplesPerBatch)
	ne := min(len(c.events), MaxEventsPerBatch)
	for {
		body := encodeMetrics(meta, c.samples[:ns], c.events[:ne])
		if proto.Size(body) <= MaxBatchBytes || ns+ne <= 1 {
			return body, ns, ne
		}
		if ne >= ns {
			ne /= 2
		} else {
			ns /= 2
		}
	}
}

type sectionAnswer struct {
	Status  int    `json:"status"`
	NextSeq *int64 `json:"next_seq"`
}

type ingestAnswer struct {
	Metrics *sectionAnswer `json:"metrics"`
	Logs    *sectionAnswer `json:"logs"`
}

// send posts one combined request with the sections that are not nil.
// Returns the metrics outcome, the logs outcome and the server's next log seq.
func (c *Collector) send(ctx context.Context, mbody *pb.Metrics, lbody *pb.Logs) (result, result, int64) {
	// Batch limits apply to the encoded sections. The body is built once,
	// so every attempt sends the same bytes.
	body, err := encodeRequest(c.opts.AgentVersion, mbody, lbody)
	if err != nil {
		// Resending the same sections fails the same way, as with a
		// request the endpoint refuses: stop the logs and send the metrics
		// alone, or drop a metrics-only batch.
		log.Warnf("Job metrics: encoding the request: %v", err)
		if lbody != nil && mbody != nil {
			return resultRetry, resultStop, 0
		}
		return resultDrop, resultStop, 0
	}
	gzipped := len(body) >= GzipMinBytes
	if gzipped {
		var err error
		if body, err = gzipBody(body); err != nil {
			return resultRetry, resultRetry, 0
		}
	}
	for attempt := 0; attempt < 2; attempt++ {
		token, err := c.ingestToken(ctx, attempt > 0)
		if err != nil {
			log.Debugf("Job metrics: token: %v", err)
			if errors.Is(err, errStop) {
				return resultStop, resultStop, 0
			}
			return resultRetry, resultRetry, 0
		}
		var ans ingestAnswer
		code, err := c.post(ctx, c.opts.URL+"/api/v1/ingest/"+c.opts.JobID, token, body, gzipped, &ans)
		if err != nil {
			log.Debugf("Job metrics: push: %v", err)
			return resultRetry, resultRetry, 0
		}
		switch code {
		case http.StatusOK:
			lres, next := logsOutcome(ans.Logs)
			return metricsOutcome(ans.Metrics), lres, next
		case http.StatusUnauthorized:
			continue // exchange again once
		case http.StatusGone:
			log.Infof("Job metrics: server answered %d, stopping", code)
			return resultStop, resultStop, 0
		case http.StatusForbidden, http.StatusRequestEntityTooLarge, http.StatusUnprocessableEntity,
			http.StatusBadRequest, http.StatusUnsupportedMediaType:
			// Refused as a whole, by the endpoint or by a filter in front of
			// it (body size, content rules, or a body it cannot decode, 400
			// and 415). Resending the same bytes gets the same answer, so
			// never loop on it. Log content is the likely trigger: stop the logs
			// (the local log is complete) and resend the metrics alone. A
			// metrics-only request refused this way is dropped, and too many
			// of those stop the collector.
			log.Warnf("Job metrics: request refused (%d)", code)
			if lbody != nil && mbody != nil {
				return resultRetry, resultStop, 0
			}
			return resultDrop, resultStop, 0
		default:
			return resultRetry, resultRetry, 0
		}
	}
	return resultRetry, resultRetry, 0
}

func metricsOutcome(a *sectionAnswer) result {
	if a == nil {
		return resultRetry
	}
	switch a.Status {
	case http.StatusNoContent, http.StatusOK:
		return resultOK
	case http.StatusConflict:
		// Samples not newer than the stored ones: this exact batch
		// was stored by an attempt whose answer got lost.
		return resultDuplicate
	case http.StatusUnprocessableEntity:
		log.Warn("Job metrics: batch rejected by the server")
		return resultDrop
	case http.StatusGone, http.StatusRequestEntityTooLarge, http.StatusForbidden:
		log.Infof("Job metrics: server answered %d, stopping", a.Status)
		return resultStop
	default:
		return resultRetry
	}
}

func logsOutcome(a *sectionAnswer) (result, int64) {
	if a == nil {
		return resultRetry, 0
	}
	switch a.Status {
	case http.StatusOK, http.StatusConflict:
		// 409: a gap; next_seq tells where the server is. Both ack to it.
		if a.NextSeq == nil {
			return resultRetry, 0
		}
		return resultOK, *a.NextSeq
	case http.StatusUnprocessableEntity:
		log.Warn("Job logs: batch rejected by the server, stopping")
		return resultStop, 0
	case http.StatusGone, http.StatusRequestEntityTooLarge, http.StatusForbidden:
		log.Infof("Job logs: server answered %d, stopping", a.Status)
		return resultStop, 0
	default:
		return resultRetry, 0
	}
}

var errStop = errors.New("metrics not accepted for this job")

// Ingest tokens are renewed this long before they expire, while the job
// runs. After the job finished the exchange is refused, so the last flush
// keeps the token it has.
const tokenRenewBefore = 2 * time.Minute

func (c *Collector) ingestToken(ctx context.Context, refresh bool) (string, error) {
	c.mu.Lock()
	tok, exp, finishing := c.token, c.tokenExp, c.finishing
	c.mu.Unlock()
	valid := tok != "" && (exp.IsZero() || time.Now().Before(exp))
	renew := !finishing && !exp.IsZero() && time.Now().After(exp.Add(-tokenRenewBefore))
	if tok != "" && !refresh && !renew {
		return tok, nil
	}
	fresh, err := c.exchange(ctx)
	if err != nil && !refresh && valid && !errors.Is(err, errStop) {
		return tok, nil // early renewal failed: the current token still works
	}
	return fresh, err
}

func (c *Collector) exchange(ctx context.Context) (string, error) {
	var resp struct {
		Token     string `json:"token"`
		ExpiresAt int64  `json:"expires_at"`
	}
	code, err := c.post(ctx, c.opts.URL+"/api/v1/token/"+c.opts.JobID, c.opts.CallbackToken, nil, false, &resp)
	if err != nil {
		return "", err
	}
	switch {
	case code == http.StatusOK && resp.Token != "":
		c.mu.Lock()
		c.token = resp.Token
		c.tokenExp = time.Time{}
		if resp.ExpiresAt > 0 {
			c.tokenExp = time.Unix(resp.ExpiresAt, 0)
		}
		c.mu.Unlock()
		return resp.Token, nil
	case code == http.StatusForbidden, code == http.StatusNotFound, code == http.StatusConflict,
		code == http.StatusUnauthorized, code == http.StatusGone:
		// 410: the job is finished or archived, nothing more is accepted.
		// 409 is also "not started yet"; the job keeps running, so retry
		// later unless the server is sure this job never gets metrics.
		if code == http.StatusConflict {
			return "", fmt.Errorf("token exchange: HTTP %d", code)
		}
		return "", errStop
	default:
		return "", fmt.Errorf("token exchange: HTTP %d", code)
	}
}

// gzipWriters keeps compressors between pushes (one push every 2 seconds).
var gzipWriters = sync.Pool{New: func() interface{} {
	w, _ := gzip.NewWriterLevel(io.Discard, gzip.BestSpeed)
	return w
}}

// gzipBody compresses an ingest request body.
func gzipBody(b []byte) ([]byte, error) {
	zw := gzipWriters.Get().(*gzip.Writer)
	defer func() {
		zw.Reset(io.Discard)
		gzipWriters.Put(zw)
	}()
	var buf bytes.Buffer
	buf.Grow(len(b)/4 + 64)
	zw.Reset(&buf)
	if _, err := zw.Write(b); err != nil {
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func (c *Collector) post(ctx context.Context, url, token string, body []byte, gzipped bool, out interface{}) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if body != nil {
		req.Header.Set("Content-Type", ContentType)
	}
	if gzipped {
		req.Header.Set("Content-Encoding", "gzip")
	}
	if c.opts.UserAgent != "" {
		req.Header.Set("User-Agent", c.opts.UserAgent)
	}
	res, err := c.opts.Client.Do(req)
	if err != nil {
		return 0, err
	}
	defer res.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(res.Body, 64<<10))
	if out != nil && res.StatusCode == http.StatusOK {
		if err := json.Unmarshal(data, out); err != nil {
			return 0, err
		}
	}
	return res.StatusCode, nil
}

// agentVersion keeps what the server accepts: 1-64 of [A-Za-z0-9._+-].
func agentVersion(v string) string {
	v = strings.Map(func(r rune) rune {
		if r < utf8.RuneSelf && (r == '.' || r == '_' || r == '+' || r == '-' ||
			(r >= '0' && r <= '9') || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z')) {
			return r
		}
		return -1
	}, v)
	if len(v) > 64 {
		v = v[:64]
	}
	if v == "" {
		return "dev"
	}
	return v
}

func capped(cur, prev, limit uint64) uint64 {
	return min(delta(cur, prev), limit)
}

func delta(cur, prev uint64) uint64 {
	if cur < prev {
		return 0 // counter reset
	}
	return cur - prev
}

// pct clamps a percentage to 0-100 and rounds it to the hundredths it is
// sent with.
func pct(v float64) float64 {
	if !(v > 0) {
		return 0
	}
	if v > 100 {
		return 100
	}
	return math.Round(v*100) / 100
}

// truncate makes a command text the server accepts: valid UTF-8 without
// control characters (C0 including NUL, newlines and tabs, DEL, C1) or
// bidirectional formatting characters, each replaced by a space, and at
// most n characters. Valid UTF-8 matters: the server refuses a request whose
// protobuf string fields (the agent version, command text) are not UTF-8.
func truncate(s string, n int) string {
	s = strings.ToValidUTF8(s, "")
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r) {
			return ' '
		}
		return r
	}, s)
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return string(r[:n])
}
