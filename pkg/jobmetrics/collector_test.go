package jobmetrics

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testJobID = "job-1"

// fakeIngest mimics the metrics endpoint. Handlers return the status to answer.
type fakeIngest struct {
	mu        sync.Mutex
	exchanges int
	tokens    []string // ingest token of every push
	batches   []batch  // accepted batches
	sizes     []int
	exchange  func(n int) int // n = exchange number, from 1
	ingest    func(n int, token string) int
	pushes    int
	server    *httptest.Server

	lastT      int64    // newest stored sample, for the server's stale rule (409)
	bodies     [][]byte // every push body, in order
	wire       [][]byte // every push as sent (gzip), in order
	expiresAt  func() int64
	loseAnswer func(n int) bool // store push n, then drop the connection
	delay      time.Duration    // before answering a push
}

// batch is a decoded metrics section.
type batch struct {
	Agent   string
	Meta    *Meta
	Samples []Sample
	Events  []Event
}

// ingestBody reads a push the way the server does: protobuf, gzip or not.
// Returns the request, the bytes as sent and ok=false when the body is not
// one the server accepts.
func ingestBody(r *http.Request) (*Ingest, []byte, bool) {
	wire, err := io.ReadAll(r.Body)
	if err != nil || r.Header.Get("Content-Type") != ContentType {
		return nil, wire, false
	}
	in, err := DecodeIngest(r.Header.Get("Content-Encoding"), wire)
	if err != nil {
		return nil, wire, false
	}
	return in, wire, true
}

func newFakeIngest(t *testing.T) *fakeIngest {
	f := &fakeIngest{
		exchange: func(int) int { return http.StatusOK },
		ingest:   func(int, string) int { return http.StatusNoContent },
	}
	f.server = httptest.NewServer(http.HandlerFunc(f.handle))
	t.Cleanup(f.server.Close)
	return f
}

func (f *fakeIngest) handle(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	auth := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	switch r.URL.Path {
	case "/api/v1/token/" + testJobID:
		if auth != "callback-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		f.exchanges++
		code := f.exchange(f.exchanges)
		if code != http.StatusOK {
			w.WriteHeader(code)
			return
		}
		var exp int64
		if f.expiresAt != nil {
			exp = f.expiresAt()
		}
		_, _ = fmt.Fprintf(w, `{"token":"ingest-%d","expires_at":%d}`, f.exchanges, exp)
	case "/api/v1/ingest/" + testJobID:
		if f.delay > 0 {
			f.mu.Unlock()
			time.Sleep(f.delay)
			f.mu.Lock()
		}
		f.pushes++
		in, wire, ok := ingestBody(r)
		if !ok {
			w.WriteHeader(http.StatusUnsupportedMediaType)
			return
		}
		f.wire = append(f.wire, wire)
		var body []byte
		if in.Metrics != nil {
			body = in.Metrics.Raw
		}
		f.bodies = append(f.bodies, body)
		f.tokens = append(f.tokens, auth)
		code := f.ingest(f.pushes, auth)
		if code == http.StatusNoContent {
			var b batch
			if in.Metrics != nil {
				b = batch{Agent: in.Agent, Meta: in.Metrics.Meta, Samples: in.Metrics.Samples, Events: in.Metrics.Events}
			}
			switch {
			case in.Metrics == nil:
				code = http.StatusUnprocessableEntity
			case len(b.Samples) > 0 && f.lastT > 0 && b.Samples[0].T-f.lastT < 1000:
				code = http.StatusConflict
			default:
				f.batches = append(f.batches, b)
				f.sizes = append(f.sizes, len(body))
				if len(b.Samples) > 0 {
					f.lastT = b.Samples[len(b.Samples)-1].T
				}
			}
		}
		if code == http.StatusNoContent && f.loseAnswer != nil && f.loseAnswer(f.pushes) {
			conn, _, err := w.(http.Hijacker).Hijack()
			if err == nil {
				_ = conn.Close()
			}
			return
		}
		switch code {
		case http.StatusNoContent, http.StatusConflict, http.StatusUnprocessableEntity, http.StatusRequestEntityTooLarge:
			// per-section answers
			_, _ = fmt.Fprintf(w, `{"metrics":{"status":%d}}`, code)
		default:
			// whole-request answers (401, 403, 410, 429, 5xx)
			w.WriteHeader(code)
		}
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (f *fakeIngest) snapshot() (exchanges, pushes int, batches []batch) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.exchanges, f.pushes, append([]batch{}, f.batches...)
}

// clock advances 2 s on every call, so every sample is kept.
type clock struct{ ms atomic.Int64 }

func newClock() *clock {
	c := &clock{}
	c.ms.Store(1795000000000)
	return c
}

func (c *clock) now() time.Time { return time.UnixMilli(c.ms.Add(2000)) }

func newTestCollector(t *testing.T, url string, f *fakeFS, mod func(*Options)) *Collector {
	o := Options{
		URL:            url,
		JobID:          testJobID,
		CallbackToken:  "callback-token",
		AgentVersion:   "v2.6.0",
		FS:             f.fs(),
		SampleInterval: time.Hour, // tests drive sampling by hand
		FlushInterval:  time.Hour,
		Now:            newClock().now,
	}
	if mod != nil {
		mod(&o)
	}
	c := New(o)
	require.NotNil(t, c)
	return c
}

func Test__NewIsDisabledWithoutURLOrToken(t *testing.T) {
	f := newFakeFS(t)
	assert.Nil(t, New(Options{URL: "", JobID: "j", CallbackToken: "t", FS: f.fs()}))
	assert.Nil(t, New(Options{URL: "http://x", JobID: "j", CallbackToken: "", FS: f.fs()}))
	assert.Nil(t, New(Options{URL: "http://x", JobID: "", CallbackToken: "t", FS: f.fs()}))
	assert.NotNil(t, New(Options{URL: "http://x", JobID: "j", CallbackToken: "t", FS: f.fs()}))

	// A disabled collector is safe to use.
	var c *Collector
	c.Start()
	c.CommandStarted("echo")
	c.CommandFinished(0)
	c.Stop(time.Second)
	taken, dropped := c.Stats()
	assert.Zero(t, taken+dropped)
}

func Test__SamplesAreDeltasTaggedWithTheRunningCommand(t *testing.T) {
	f := newFakeFS(t)
	c := newTestCollector(t, "http://unused", f, nil)

	c.sample()                                                 // baseline, not a sample
	f.write("proc/stat", "cpu  150 0 150 800 100 0 0 0 0 0\n") // +100 busy, +100 idle

	c.CommandStarted("make test")
	c.sample()
	c.CommandFinished(2)
	c.sample()
	c.CommandStarted("make lint")
	c.sample()

	require.Len(t, c.samples, 3)
	assert.Equal(t, int64(0), c.samples[0].CI)
	assert.InDelta(t, 50.0, c.samples[0].CPU, 0.001)
	assert.Equal(t, int64(-1), c.samples[1].CI)
	assert.Zero(t, c.samples[1].CPU, "no jiffies elapsed")
	assert.Equal(t, int64(1), c.samples[2].CI)
	assert.Equal(t, int64(1048576*1024), c.samples[0].Mem)

	require.Len(t, c.events, 3)
	assert.Equal(t, "cmd_started", c.events[0].Type)
	assert.Equal(t, "make test", *c.events[0].Text)
	assert.Equal(t, "cmd_finished", c.events[1].Type)
	assert.Equal(t, int64(2), *c.events[1].Exit)
	assert.Equal(t, int64(0), *c.events[1].CI)
	assert.Equal(t, int64(1), *c.events[2].CI)
}

func Test__SamplesStayWithinTheServerLimits(t *testing.T) {
	f := newFakeFS(t)
	c := newTestCollector(t, "http://unused", f, nil)
	c.sample()
	// Counters going back (reset) and absurd jumps.
	f.write("proc/stat", "cpu  0 0 0 0 0 0 0 0 0 0\n")
	f.write("proc/diskstats", " 8 0 sda 999999999999 0 999999999999 0 0 0 0 0 0 0 0\n")
	f.device("sys/block/sda")
	c.sample()

	require.Len(t, c.samples, 1)
	s := c.samples[0]
	assert.Zero(t, s.CPU)
	assert.Equal(t, uint64(maxOpsDelta), s.DRO)
	assert.Equal(t, uint64(maxBytesDelta), s.DR)
	assert.LessOrEqual(t, s.Mem, c.meta.MemTotal)

	// Command text is truncated and the exit code kept in range.
	c.CommandStarted(strings.Repeat("é", 500))
	c.CommandFinished(9999)
	assert.Equal(t, MaxTextRunes, len([]rune(*c.events[0].Text)))
	assert.Equal(t, int64(-1), *c.events[1].Exit)
}

func Test__SamplesCloserThanOneSecondAreSkipped(t *testing.T) {
	f := newFakeFS(t)
	ms := int64(1795000000000)
	c := newTestCollector(t, "http://unused", f, func(o *Options) {
		o.Now = func() time.Time { ms += 300; return time.UnixMilli(ms) }
	})
	for i := 0; i < 10; i++ {
		c.sample()
	}
	// 10 reads 300 ms apart (2.7 s): the baseline, then a sample at most every second.
	assert.Len(t, c.samples, 3)
	for i := 1; i < len(c.samples); i++ {
		assert.GreaterOrEqual(t, c.samples[i].T-c.samples[i-1].T, int64(1000))
	}
}

func Test__BufferIsBounded(t *testing.T) {
	f := newFakeFS(t)
	c := newTestCollector(t, "http://unused", f, func(o *Options) { o.MaxBuffered = 3 })
	for i := 0; i < 6; i++ { // baseline + 5 samples
		c.sample()
	}
	assert.Len(t, c.samples, 3)
	taken, dropped := c.Stats()
	assert.Equal(t, int64(5), taken)
	assert.Equal(t, int64(2), dropped)
	for i := 0; i < 5; i++ {
		c.CommandStarted("x")
	}
	assert.Len(t, c.events, 3)
}

func Test__PushExchangesTheCallbackTokenOnceAndSendsMetaOnce(t *testing.T) {
	srv := newFakeIngest(t)
	f := newFakeFS(t)
	c := newTestCollector(t, srv.server.URL+"/", f, nil)
	c.sample()
	c.sample()
	require.True(t, c.push(t.Context()))
	c.sample()
	require.True(t, c.push(t.Context()))

	exchanges, pushes, batches := srv.snapshot()
	assert.Equal(t, 1, exchanges)
	assert.Equal(t, 2, pushes)
	require.Len(t, batches, 2)
	assert.Equal(t, "v2.6.0", batches[0].Agent)
	require.NotNil(t, batches[0].Meta)
	assert.Equal(t, int64(4194304*1024), batches[0].Meta.MemTotal)
	assert.Nil(t, batches[1].Meta)
	assert.Len(t, batches[0].Samples, 1)
	assert.Len(t, batches[1].Samples, 1)
	assert.Equal(t, []string{"ingest-1", "ingest-1"}, srv.tokens)
}

func Test__ExpiredIngestTokenIsRefreshed(t *testing.T) {
	srv := newFakeIngest(t)
	srv.ingest = func(_ int, token string) int {
		if token == "ingest-1" {
			return http.StatusUnauthorized
		}
		return http.StatusNoContent
	}
	f := newFakeFS(t)
	c := newTestCollector(t, srv.server.URL, f, nil)
	c.sample()
	c.sample()
	require.True(t, c.push(t.Context()))

	exchanges, _, batches := srv.snapshot()
	assert.Equal(t, 2, exchanges)
	assert.Len(t, batches, 1)
	assert.Equal(t, []string{"ingest-1", "ingest-2"}, srv.tokens)
	assert.Empty(t, c.samples)
}

func Test__RejectedCallbackTokenStopsTheCollector(t *testing.T) {
	srv := newFakeIngest(t)
	f := newFakeFS(t)
	c := newTestCollector(t, srv.server.URL, f, func(o *Options) { o.CallbackToken = "wrong" })
	c.sample()
	c.sample()
	assert.True(t, c.push(t.Context()))
	assert.True(t, c.stopped)

	// Nothing else is sampled or sent.
	c.sample()
	assert.True(t, c.push(t.Context()))
	_, pushes, _ := srv.snapshot()
	assert.Zero(t, pushes)
}

func Test__ExchangeAnswers(t *testing.T) {
	cases := []struct {
		code    int
		stopped bool
	}{
		{http.StatusForbidden, true},            // self-hosted job
		{http.StatusNotFound, true},             // unknown job
		{http.StatusConflict, false},            // not running yet: retry later
		{http.StatusTooManyRequests, false},     // retry later
		{http.StatusInternalServerError, false}, // retry later
	}
	for _, tc := range cases {
		t.Run(fmt.Sprint(tc.code), func(t *testing.T) {
			srv := newFakeIngest(t)
			srv.exchange = func(int) int { return tc.code }
			f := newFakeFS(t)
			c := newTestCollector(t, srv.server.URL, f, nil)
			c.sample()
			c.sample()
			done := c.push(t.Context())
			assert.Equal(t, tc.stopped, done)
			assert.Equal(t, tc.stopped, c.stopped)
			if !tc.stopped {
				assert.Len(t, c.samples, 1, "kept for the next push")
			}
		})
	}
}

func Test__IngestAnswers(t *testing.T) {
	cases := []struct {
		name    string
		code    int
		done    bool // push returned true
		stopped bool
		kept    bool // samples still buffered
	}{
		{"stored", http.StatusNoContent, true, false, false},
		{"duplicate batch is dropped", http.StatusConflict, true, false, false},
		{"invalid batch is dropped", http.StatusUnprocessableEntity, true, false, false},
		{"job closed stops", http.StatusGone, true, true, false},
		{"too large stops", http.StatusRequestEntityTooLarge, true, true, false},
		{"rate limited retries", http.StatusTooManyRequests, false, false, true},
		{"server error retries", http.StatusBadGateway, false, false, true},
		{"unsupported encoding drops the batch, no retry loop", http.StatusUnsupportedMediaType, true, false, false},
		{"bad request drops the batch, no retry loop", http.StatusBadRequest, true, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := newFakeIngest(t)
			srv.ingest = func(int, string) int { return tc.code }
			f := newFakeFS(t)
			c := newTestCollector(t, srv.server.URL, f, nil)
			c.sample()
			c.sample()
			assert.Equal(t, tc.done, c.push(t.Context()))
			assert.Equal(t, tc.stopped, c.stopped)
			assert.Equal(t, tc.kept, len(c.samples) == 1)
		})
	}
}

func Test__TooManyRejectedBatchesStopTheCollector(t *testing.T) {
	srv := newFakeIngest(t)
	srv.ingest = func(int, string) int { return http.StatusUnprocessableEntity }
	f := newFakeFS(t)
	c := newTestCollector(t, srv.server.URL, f, nil)
	c.sample()
	for i := 0; i < maxConsecutiveRejects; i++ {
		c.sample()
		c.push(t.Context())
	}
	assert.True(t, c.stopped)

	// A success in between resets the count.
	srv2 := newFakeIngest(t)
	srv2.ingest = func(n int, _ string) int {
		if n%2 == 0 {
			return http.StatusNoContent
		}
		return http.StatusUnprocessableEntity
	}
	c2 := newTestCollector(t, srv2.server.URL, f, nil)
	c2.sample()
	for i := 0; i < 3*maxConsecutiveRejects; i++ {
		c2.sample()
		c2.push(t.Context())
	}
	assert.False(t, c2.stopped)
}

func Test__BatchesRespectCountAndSizeLimits(t *testing.T) {
	srv := newFakeIngest(t)
	f := newFakeFS(t)
	c := newTestCollector(t, srv.server.URL, f, func(o *Options) { o.MaxBuffered = 1000 })
	c.sample()
	for i := 0; i < 150; i++ {
		c.sample()
	}
	// 250 events with the longest text, each rune escaped by JSON.
	long := strings.Repeat("\x01", MaxTextRunes)
	for i := 0; i < 250; i++ {
		c.CommandStarted(long)
		c.CommandFinished(0)
	}
	require.True(t, c.push(t.Context()))

	_, _, batches := srv.snapshot()
	samples, events := 0, 0
	for i, b := range batches {
		assert.LessOrEqual(t, len(b.Samples), MaxSamplesPerBatch)
		assert.LessOrEqual(t, len(b.Events), MaxEventsPerBatch)
		assert.LessOrEqual(t, srv.sizes[i], MaxBatchBytes)
		samples += len(b.Samples)
		events += len(b.Events)
	}
	assert.Equal(t, 150, samples)
	assert.Equal(t, 500, events)
}

func Test__StopFlushesAndEndsWithJobFinished(t *testing.T) {
	srv := newFakeIngest(t)
	f := newFakeFS(t)
	c := newTestCollector(t, srv.server.URL, f, nil)
	c.Start()
	c.CommandStarted("make")
	c.sample()
	c.sample()
	c.CommandFinished(0)
	c.Stop(5 * time.Second)
	c.Stop(5 * time.Second) // idempotent

	_, _, batches := srv.snapshot()
	require.NotEmpty(t, batches)
	last := batches[len(batches)-1]
	require.NotEmpty(t, last.Events)
	end := last.Events[len(last.Events)-1]
	assert.Equal(t, "job_finished", end.Type)
	require.NotNil(t, end.SamplesTaken)
	assert.Equal(t, int64(3), *end.SamplesTaken, "two samples plus the one Stop takes")
	assert.Equal(t, int64(0), *end.SamplesDropped)

	n := 0
	for _, b := range batches {
		for _, e := range b.Events {
			if e.Type == "job_finished" {
				n++
			}
		}
	}
	assert.Equal(t, 1, n)
	assert.Empty(t, c.samples)
	assert.Empty(t, c.events)
}

func Test__StopIsBoundedWhenTheEndpointIsDown(t *testing.T) {
	// Accepts connections and never answers.
	hang := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer hang.Close()
	// Refuses connections.
	closed := httptest.NewServer(http.NotFoundHandler())
	closedURL := closed.URL
	closed.Close()

	for _, url := range []string{hang.URL, closedURL} {
		f := newFakeFS(t)
		c := newTestCollector(t, url, f, nil)
		c.Start()
		c.sample()
		started := time.Now()
		c.Stop(time.Second)
		assert.Less(t, time.Since(started), 3*time.Second)
	}
}

func Test__StopWithoutStartDoesNothing(t *testing.T) {
	srv := newFakeIngest(t)
	f := newFakeFS(t)
	c := newTestCollector(t, srv.server.URL, f, nil)
	c.Stop(time.Second)
	_, pushes, _ := srv.snapshot()
	assert.Zero(t, pushes)
}

func Test__BackgroundLoopSamplesAndPushes(t *testing.T) {
	srv := newFakeIngest(t)
	f := newFakeFS(t)
	c := newTestCollector(t, srv.server.URL, f, func(o *Options) {
		o.SampleInterval = 5 * time.Millisecond
		o.FlushInterval = 20 * time.Millisecond
	})
	c.Start()
	assert.Eventually(t, func() bool {
		_, _, batches := srv.snapshot()
		return len(batches) >= 2
	}, 5*time.Second, 10*time.Millisecond)
	c.Stop(5 * time.Second)
}

func Test__AgentVersionIsSanitized(t *testing.T) {
	assert.Equal(t, "v2.6.0", agentVersion("v2.6.0"))
	assert.Equal(t, "dev", agentVersion(""))
	assert.Equal(t, "v2.6.0abcdef", agentVersion("v2.6.0 (abcdef)"))
	assert.Equal(t, "dev", agentVersion("   "))
	assert.Len(t, agentVersion(strings.Repeat("a", 100)), 64)
}

func Test__CommandTextIsSanitized(t *testing.T) {
	cases := map[string]struct{ in, out string }{
		"multi-line":   {"set -e\nmake test\r\n\tmake lint", "set -e make test   make lint"},
		"NUL":          {"echo a\x00b", "echo a b"},
		"DEL and C1":   {"a\x7fb\u0085c", "a b c"},
		"bidi":         {"echo \u202egnp.exe\u202c \u2066x\u2069 \u200fy", "echo  gnp.exe   x   y"},
		"invalid UTF8": {"ok\xff\xfe", "ok"},
		"plain":        {"bundle exec rspec", "bundle exec rspec"},
		"unicode kept": {"echo café ✓", "echo café ✓"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.out, truncate(tc.in, MaxTextRunes))
		})
	}

	// The cap counts characters after sanitizing.
	long := truncate(strings.Repeat("\n\u202e", MaxTextRunes), MaxTextRunes)
	assert.Equal(t, strings.Repeat(" ", MaxTextRunes), long)
}

func Test__SanitizedCommandTextIsAcceptedByTheServerRule(t *testing.T) {
	srv := newFakeIngest(t)
	f := newFakeFS(t)
	c := newTestCollector(t, srv.server.URL, f, nil)
	c.CommandStarted("make \\\n  test\x00 \u202e" + strings.Repeat("x", 500))
	c.CommandFinished(0)
	require.True(t, c.push(t.Context()))

	_, _, batches := srv.snapshot()
	require.Len(t, batches, 1)
	text := *batches[0].Events[0].Text
	assert.LessOrEqual(t, utf8.RuneCountInString(text), MaxTextRunes)
	for _, r := range text {
		assert.False(t, unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r), "rune %U", r)
	}
	assert.True(t, strings.HasPrefix(text, "make \\   test  "))
}

func Test__GoneFromExchangeStopsWithoutRetries(t *testing.T) {
	srv := newFakeIngest(t)
	srv.exchange = func(int) int { return http.StatusGone }
	f := newFakeFS(t)
	c := newTestCollector(t, srv.server.URL, f, nil)
	c.Start()
	c.sample()
	c.Stop(5 * time.Second)

	exchanges, pushes, _ := srv.snapshot()
	assert.Equal(t, 1, exchanges, "no retry after 410")
	assert.Zero(t, pushes)
	assert.True(t, c.stopped)
	c.sample()
	assert.Empty(t, c.samples)
}

func Test__ResendAfterALostAnswerKeepsEverySampleOnce(t *testing.T) {
	srv := newFakeIngest(t)
	srv.loseAnswer = func(n int) bool { return n == 1 } // stored, answer lost
	f := newFakeFS(t)
	c := newTestCollector(t, srv.server.URL, f, nil)
	c.sample()
	c.CommandStarted("one")
	c.sample()
	c.sample()
	assert.False(t, c.push(t.Context()), "outcome unknown")
	require.NotNil(t, c.pinBody)

	// More data arrives before the next push.
	c.CommandFinished(0)
	c.CommandStarted("two")
	c.sample()
	c.sample()
	c.CommandFinished(1)
	require.True(t, c.push(t.Context()))

	_, _, batches := srv.snapshot()
	srv.mu.Lock()
	bodies := srv.bodies
	srv.mu.Unlock()
	require.GreaterOrEqual(t, len(bodies), 3)
	assert.Equal(t, bodies[0], bodies[1], "the unknown batch is resent byte for byte")

	var ts []int64
	var events []string
	for _, b := range batches {
		for _, s := range b.Samples {
			ts = append(ts, s.T)
		}
		for _, e := range b.Events {
			events = append(events, e.Type)
		}
	}
	assert.Len(t, ts, 4, "every sample stored once")
	for i := 1; i < len(ts); i++ {
		assert.Greater(t, ts[i], ts[i-1])
	}
	assert.Equal(t, []string{"cmd_started", "cmd_finished", "cmd_started", "cmd_finished"}, events)
	assert.Empty(t, c.samples)
	assert.Empty(t, c.events)
	assert.Nil(t, c.pinBody)
}

func Test__UnknownBatchSurvivesBufferEviction(t *testing.T) {
	srv := newFakeIngest(t)
	srv.loseAnswer = func(n int) bool { return n == 1 }
	f := newFakeFS(t)
	c := newTestCollector(t, srv.server.URL, f, func(o *Options) { o.MaxBuffered = 3 })
	c.sample()
	c.sample()
	c.sample()
	assert.False(t, c.push(t.Context()))
	require.Equal(t, 2, c.pinNS)
	for i := 0; i < 5; i++ { // evicts the pinned samples from the buffer
		c.sample()
	}
	assert.Equal(t, 0, c.pinNS)
	require.True(t, c.push(t.Context()))
	_, _, batches := srv.snapshot()
	n := 0
	for _, b := range batches {
		n += len(b.Samples)
	}
	assert.Equal(t, 2+3, n, "the first batch plus what the buffer kept")
}

func Test__ConflictWithoutAResendDropsTheBatch(t *testing.T) {
	srv := newFakeIngest(t)
	srv.ingest = func(int, string) int { return http.StatusConflict }
	f := newFakeFS(t)
	c := newTestCollector(t, srv.server.URL, f, nil)
	c.sample()
	c.sample()
	assert.True(t, c.push(t.Context()))
	assert.Empty(t, c.samples)
	assert.False(t, c.stopped, "409 is not a reject")
}

func Test__SlowEndpointDoesNotDelaySampling(t *testing.T) {
	srv := newFakeIngest(t)
	srv.delay = 400 * time.Millisecond
	f := newFakeFS(t)
	c := newTestCollector(t, srv.server.URL, f, func(o *Options) {
		o.SampleInterval = 10 * time.Millisecond
		o.FlushInterval = 10 * time.Millisecond
	})
	c.Start()
	time.Sleep(800 * time.Millisecond)
	taken, _ := c.Stats()
	c.Stop(2 * time.Second)
	// One loop would take a sample only between pushes: about 2 here.
	assert.Greater(t, taken, int64(30))
}

func Test__IngestTokenIsRenewedBeforeItExpiresWhileTheJobRuns(t *testing.T) {
	srv := newFakeIngest(t)
	// Every token expires within the renewal window.
	srv.expiresAt = func() int64 { return time.Now().Add(time.Minute).Unix() }
	f := newFakeFS(t)
	c := newTestCollector(t, srv.server.URL, f, nil)
	c.sample()
	c.sample()
	require.True(t, c.push(t.Context()))
	c.sample()
	require.True(t, c.push(t.Context()))
	exchanges, _, _ := srv.snapshot()
	assert.Equal(t, 2, exchanges, "renewed early")

	// After the job finished, the exchange is refused: keep the token.
	c.mu.Lock()
	c.finishing = true
	c.mu.Unlock()
	c.sample()
	require.True(t, c.push(t.Context()))
	exchanges, _, _ = srv.snapshot()
	assert.Equal(t, 2, exchanges)

	// A failed early renewal falls back to the token that still works.
	c.mu.Lock()
	c.finishing = false
	c.mu.Unlock()
	srv.mu.Lock()
	srv.exchange = func(int) int { return http.StatusInternalServerError }
	srv.mu.Unlock()
	c.sample()
	require.True(t, c.push(t.Context()))
	assert.Equal(t, "ingest-2", srv.tokens[len(srv.tokens)-1])
}

func Test__ConntrackIsReadEveryFewSamples(t *testing.T) {
	f := newFakeFS(t)
	f.write("proc/net/nf_conntrack", "ipv4 2 udp 17 29 src=10.0.0.5 dst=8.8.8.8 sport=3 dport=53\n")
	c := newTestCollector(t, "http://unused", f, nil)
	c.sample() // read 0: conntrack
	f.write("proc/net/nf_conntrack", "")
	for i := 0; i < conntrackEvery-1; i++ {
		c.sample()
	}
	for _, s := range c.samples {
		assert.Equal(t, int64(1), s.Peers, "repeats the last reading")
		assert.Equal(t, int64(1), s.UDP)
	}
	c.sample() // read 5: conntrack again
	last := c.samples[len(c.samples)-1]
	assert.Zero(t, last.Peers)
	assert.Zero(t, last.UDP)
}

func BenchmarkReadConntrack(b *testing.B) {
	root := b.TempDir()
	var sb strings.Builder
	for i := 0; i < maxConntrackLines; i++ {
		fmt.Fprintf(&sb, "ipv4     2 tcp      6 431999 ESTABLISHED src=10.0.0.5 dst=52.%d.%d.%d sport=%d dport=443 src=52.0.0.1 dst=10.0.0.5 sport=443 dport=1 [ASSURED] mark=0 use=1\n",
			i%7, (i/7)%250, i%250, 30000+i%30000)
	}
	p := filepath.Join(root, "proc", "net", "nf_conntrack")
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		b.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(sb.String()), 0o644); err != nil {
		b.Fatal(err)
	}
	fs := ProcFS{Proc: filepath.Join(root, "proc")}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		var c Counters
		fs.readConntrack(&c)
	}
}

func Test__PushIsProtobufGzippedOnlyWhenLarge(t *testing.T) {
	for _, c := range []struct {
		samples int
		gzipped bool
	}{{2, false}, {60, true}} {
		var got struct {
			encoding, contentType string
			wire                  []byte
		}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/v1/token/"+testJobID {
				assert.Empty(t, r.Header.Get("Content-Encoding"), "the token call has no body to compress")
				_, _ = fmt.Fprint(w, `{"token":"t","expires_at":0}`)
				return
			}
			got.encoding, got.contentType = r.Header.Get("Content-Encoding"), r.Header.Get("Content-Type")
			got.wire, _ = io.ReadAll(r.Body)
			_, _ = fmt.Fprint(w, `{"metrics":{"status":204}}`)
		}))
		t.Cleanup(srv.Close)
		col := newTestCollector(t, srv.URL, newFakeFS(t), nil)
		for i := 0; i <= c.samples; i++ {
			col.sample()
		}
		col.mu.Lock()
		local := append([]Sample{}, col.samples...)
		col.mu.Unlock()
		require.Len(t, local, c.samples)
		require.True(t, col.push(t.Context()))

		assert.Equal(t, "application/x-protobuf", got.contentType)
		in, err := DecodeIngest(got.encoding, got.wire)
		require.NoError(t, err)
		if c.gzipped {
			assert.Equal(t, "gzip", got.encoding)
			assert.Equal(t, []byte{0x1f, 0x8b}, got.wire[:2], "gzip magic")
			plain := mustEncodeRequest(in.Agent, encodeMetrics(in.Metrics.Meta, in.Metrics.Samples, in.Metrics.Events), nil)
			assert.GreaterOrEqual(t, len(plain), GzipMinBytes)
			assert.Less(t, len(got.wire), len(plain), "compressed")
		} else {
			assert.Empty(t, got.encoding, "a small push goes uncompressed")
			assert.Less(t, len(got.wire), GzipMinBytes)
		}
		assert.Equal(t, "v2.6.0", in.Agent)
		require.NotNil(t, in.Metrics)
		assert.Nil(t, in.Logs)
		assert.Equal(t, local, in.Metrics.Samples, "decodes to the samples the collector took")
	}
}

func Test__RetriesResendTheSameValidBody(t *testing.T) {
	t.Run("401 then exchange again inside one push", func(t *testing.T) {
		srv := newFakeIngest(t)
		srv.ingest = func(n int, _ string) int {
			if n == 1 {
				return http.StatusUnauthorized
			}
			return http.StatusNoContent
		}
		c := newTestCollector(t, srv.server.URL, newFakeFS(t), nil)
		c.sample()
		c.sample()
		c.sample()
		require.True(t, c.push(t.Context()))
		require.Len(t, srv.wire, 2)
		assert.Equal(t, srv.wire[0], srv.wire[1], "the second attempt sends the full body again")
		assert.Equal(t, srv.bodies[0], srv.bodies[1])
		require.Len(t, srv.batches, 1)
		assert.Len(t, srv.batches[0].Samples, 2)
	})
	t.Run("401 then exchange again: a gzipped body is resent byte for byte", func(t *testing.T) {
		srv := newFakeIngest(t)
		srv.ingest = func(n int, _ string) int {
			if n == 1 {
				return http.StatusUnauthorized
			}
			return http.StatusNoContent
		}
		c := newTestCollector(t, srv.server.URL, newFakeFS(t), nil)
		for i := 0; i <= MaxSamplesPerBatch; i++ {
			c.sample()
		}
		require.True(t, c.push(t.Context()))
		require.Len(t, srv.wire, 2)
		assert.Equal(t, []byte{0x1f, 0x8b}, srv.wire[0][:2], "large enough to be gzipped")
		assert.Equal(t, srv.wire[0], srv.wire[1])
		require.Len(t, srv.batches, 1)
		assert.Len(t, srv.batches[0].Samples, MaxSamplesPerBatch)
	})
	t.Run("server error, then the next push", func(t *testing.T) {
		srv := newFakeIngest(t)
		srv.ingest = func(n int, _ string) int {
			if n == 1 {
				return http.StatusBadGateway
			}
			return http.StatusNoContent
		}
		c := newTestCollector(t, srv.server.URL, newFakeFS(t), nil)
		c.sample()
		c.sample()
		c.sample()
		require.False(t, c.push(t.Context()))
		require.True(t, c.push(t.Context()))
		require.Len(t, srv.bodies, 2)
		assert.Equal(t, srv.bodies[0], srv.bodies[1], "same batch, decoded fine both times")
		require.Len(t, srv.batches, 1)
		assert.Len(t, srv.batches[0].Samples, 2)
	})
}

func Test__GzipBodyRoundTripsAndIsSafeConcurrently(t *testing.T) {
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				in := []byte(strings.Repeat(fmt.Sprintf(`{"i":%d,"j":%d}`, i, j), 100+i*j))
				out, err := gzipBody(in)
				if !assert.NoError(t, err) {
					return
				}
				zr, err := gzip.NewReader(bytes.NewReader(out))
				if !assert.NoError(t, err) {
					return
				}
				back, err := io.ReadAll(zr)
				assert.NoError(t, err)
				assert.Equal(t, in, back)
			}
		}(i)
	}
	wg.Wait()
	empty, err := gzipBody(nil)
	require.NoError(t, err)
	zr, err := gzip.NewReader(bytes.NewReader(empty))
	require.NoError(t, err)
	back, err := io.ReadAll(zr)
	require.NoError(t, err)
	assert.Empty(t, back)
}

func Test__UndecodableBodyAnswersStopTheCollectorInsteadOfLooping(t *testing.T) {
	for _, code := range []int{http.StatusBadRequest, http.StatusUnsupportedMediaType} {
		srv := newFakeIngest(t)
		srv.ingest = func(int, string) int { return code }
		// whole-request answer, like the server's 400/415
		srv.server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/v1/ingest/"+testJobID {
				srv.mu.Lock()
				srv.pushes++
				srv.mu.Unlock()
				w.WriteHeader(code)
				return
			}
			srv.handle(w, r)
		})
		c := newTestCollector(t, srv.server.URL, newFakeFS(t), nil)
		c.sample()
		for i := 0; i < maxConsecutiveRejects; i++ {
			c.sample()
			assert.True(t, c.push(t.Context()), "%d: dropped, not pinned for a resend", code)
		}
		assert.True(t, c.stopped, "%d", code)
		assert.Equal(t, maxConsecutiveRejects, srv.pushes, "%d: one request per batch, no retries", code)
	}
}
