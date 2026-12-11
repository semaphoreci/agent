package jobmetrics

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/semaphoreci/agent/pkg/eventlogger"
	log "github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeLogs mimics the server's seq rules: skip below next, 409 past it.
type fakeLogs struct {
	mu         sync.Mutex
	stored     []string
	pushes     int
	answer     func(n int) int // status override for push n (0 = normal)
	loseAnswer func(n int) bool
	server     *httptest.Server
	// bytes of metrics sections seen
	metricsSeen int
}

func newFakeLogs(t *testing.T) *fakeLogs {
	f := &fakeLogs{}
	f.server = httptest.NewServer(http.HandlerFunc(f.handle))
	t.Cleanup(f.server.Close)
	return f
}

func (f *fakeLogs) handle(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch r.URL.Path {
	case "/api/v1/token/" + testJobID:
		_, _ = fmt.Fprint(w, `{"token":"ingest-1","expires_at":0}`)
	case "/api/v1/ingest/" + testJobID:
		f.pushes++
		if f.answer != nil {
			if code := f.answer(f.pushes); code != 0 {
				if code == http.StatusGone || code == http.StatusForbidden || code >= 500 {
					w.WriteHeader(code)
				} else {
					_, _ = fmt.Fprintf(w, `{"metrics":{"status":204},"logs":{"status":%d}}`, code)
				}
				return
			}
		}
		in, _, ok := ingestBody(r)
		if !ok {
			w.WriteHeader(http.StatusUnsupportedMediaType)
			return
		}
		if in.Metrics != nil {
			f.metricsSeen += len(in.Metrics.Raw)
		}
		b := in.Logs
		if b == nil {
			_, _ = fmt.Fprint(w, `{"metrics":{"status":204}}`)
			return
		}
		m := ""
		if in.Metrics != nil {
			m = `"metrics":{"status":204},`
		}
		if len(b.Events) == 0 || len(b.Events) > MaxLogEventsPerPush || len(b.Raw) > MaxLogBatchBytes {
			_, _ = fmt.Fprintf(w, `{%s"logs":{"status":422}}`, m)
			return
		}
		next := int64(len(f.stored))
		if b.Seq > next {
			_, _ = fmt.Fprintf(w, `{%s"logs":{"status":409,"next_seq":%d}}`, m, next)
			return
		}
		for _, e := range b.Events {
			var ev struct{ Directive, Output, Result string }
			_ = json.Unmarshal(e, &ev)
			if len(ev.Directive) > LogMaxDirectiveBytes || len(ev.Output) > LogMaxOutputBytes || len(ev.Result) > LogMaxResultBytes {
				_, _ = fmt.Fprintf(w, `{%s"logs":{"status":422}}`, m)
				return
			}
		}
		for i, e := range b.Events {
			if b.Seq+int64(i) >= next {
				f.stored = append(f.stored, string(e))
			}
		}
		if f.loseAnswer != nil && f.loseAnswer(f.pushes) {
			conn, _, err := w.(http.Hijacker).Hijack()
			if err == nil {
				_ = conn.Close()
			}
			return
		}
		_, _ = fmt.Fprintf(w, `{%s"logs":{"status":200,"next_seq":%d}}`, m, len(f.stored))
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (f *fakeLogs) lines() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string{}, f.stored...)
}

func newTestPusher(t *testing.T, url string) *LogPusher {
	c := newTestCollector(t, url, newFakeFS(t), nil)
	return c.Logs()
}

// Each streamed line equals what the file backend writes for the same event.
func Test__LogsAreStreamedExactlyAsTheFileBackendWritesThem(t *testing.T) {
	srv := newFakeLogs(t)
	p := newTestPusher(t, srv.server.URL)
	events := []interface{}{
		&eventlogger.JobStartedEvent{Event: "job_started", Timestamp: 1},
		&eventlogger.CommandStartedEvent{Event: "cmd_started", Timestamp: 2, Directive: "echo <b> && ls"},
		&eventlogger.CommandOutputEvent{Event: "cmd_output", Timestamp: 2, Output: "\x1b[32mok\x1b[0m\nnext\r\n\x00"},
		&eventlogger.CommandFinishedEvent{Event: "cmd_finished", Timestamp: 3, Directive: "echo", ExitCode: 0, StartedAt: 2, FinishedAt: 3},
		&eventlogger.JobFinishedEvent{Event: "job_finished", Timestamp: 4, Result: "passed"},
	}
	var want []string
	for _, e := range events {
		p.LogEvent(e)
		b, _ := json.Marshal(e)
		want = append(want, string(b))
	}
	require.True(t, p.c.push(t.Context()))
	assert.Equal(t, want, srv.lines())
	assert.Contains(t, srv.lines()[2], `\u001b[32mok\u001b[0m\nnext\r\n\u0000`, "output verbatim")
}

func Test__LogTeeOnTheLogger(t *testing.T) {
	srv := newFakeLogs(t)
	p := newTestPusher(t, srv.server.URL)
	backend, err := eventlogger.NewInMemoryBackend()
	require.NoError(t, err)
	l := &eventlogger.Logger{Backend: backend, Tee: p}
	l.LogJobStarted()
	l.LogCommandStarted("make")
	l.LogCommandOutput("hi\n")
	l.LogCommandFinished("make", 0, 1, 2)
	l.LogJobFinished("passed")
	require.True(t, p.c.push(t.Context()))
	got := srv.lines()
	require.Len(t, got, 5)
	assert.Contains(t, got[4], `"event":"job_finished"`)
}

func Test__LostAnswerIsResentWithoutDuplicates(t *testing.T) {
	srv := newFakeLogs(t)
	srv.loseAnswer = func(n int) bool { return n == 1 }
	p := newTestPusher(t, srv.server.URL)
	for i := 0; i < 3; i++ {
		p.LogEvent(&eventlogger.CommandOutputEvent{Event: "cmd_output", Timestamp: i, Output: fmt.Sprint(i)})
	}
	assert.False(t, p.c.push(t.Context()), "unknown outcome: retry later")
	p.LogEvent(&eventlogger.CommandOutputEvent{Event: "cmd_output", Timestamp: 3, Output: "3"})
	require.True(t, p.c.push(t.Context()))
	got := srv.lines()
	require.Len(t, got, 4, "every event exactly once")
	assert.Contains(t, got[3], `"output":"3"`)
}

func Test__GapAnswerResyncsToTheServer(t *testing.T) {
	srv := newFakeLogs(t)
	p := newTestPusher(t, srv.server.URL)
	p.LogEvent(&eventlogger.JobStartedEvent{Event: "job_started", Timestamp: 1})
	require.True(t, p.c.push(t.Context()))
	// pretend the agent lost track: base ahead of the server
	p.mu.Lock()
	p.base, p.next = 5, 5
	p.mu.Unlock()
	p.LogEvent(&eventlogger.JobStartedEvent{Event: "job_started", Timestamp: 2})
	p.c.push(t.Context())
	p.mu.Lock()
	defer p.mu.Unlock()
	assert.True(t, p.stopped, "server behind what we already dropped: stop, never resend out of order")
}

func Test__StopAnswersStopStreaming(t *testing.T) {
	for _, code := range []int{http.StatusGone, http.StatusRequestEntityTooLarge, http.StatusUnprocessableEntity, http.StatusForbidden} {
		srv := newFakeLogs(t)
		srv.answer = func(int) int { return code }
		p := newTestPusher(t, srv.server.URL)
		p.LogEvent(&eventlogger.JobStartedEvent{Event: "job_started", Timestamp: 1})
		assert.True(t, p.c.push(t.Context()), "%d", code)
		p.LogEvent(&eventlogger.JobStartedEvent{Event: "job_started", Timestamp: 2})
		assert.True(t, p.c.push(t.Context()))
		srv.mu.Lock()
		assert.Equal(t, 1, srv.pushes, "%d: nothing more is sent", code)
		srv.mu.Unlock()
	}
}

func Test__ServerErrorsRetryAndKeepEvents(t *testing.T) {
	srv := newFakeLogs(t)
	srv.answer = func(n int) int {
		if n == 1 {
			return http.StatusServiceUnavailable
		}
		return 0
	}
	p := newTestPusher(t, srv.server.URL)
	p.LogEvent(&eventlogger.JobStartedEvent{Event: "job_started", Timestamp: 1})
	assert.False(t, p.c.push(t.Context()))
	require.True(t, p.c.push(t.Context()))
	assert.Len(t, srv.lines(), 1)
}

func Test__BuffersAreBoundedAndBatchesRespectLimits(t *testing.T) {
	srv := newFakeLogs(t)
	p := newTestPusher(t, srv.server.URL)
	big := strings.Repeat("x", 300<<10) // over the per-event cap: truncated, seq kept
	p.LogEvent(&eventlogger.CommandOutputEvent{Event: "cmd_output", Timestamp: 1, Output: big})
	for i := 0; i < MaxLogEventsPerPush+10; i++ {
		p.LogEvent(&eventlogger.CommandOutputEvent{Event: "cmd_output", Timestamp: i, Output: "l\n"})
	}
	require.True(t, p.c.push(t.Context()))
	got := srv.lines()
	require.Len(t, got, MaxLogEventsPerPush+11)
	assert.LessOrEqual(t, len(got[0]), LogMaxOutputBytes+100)
	assert.True(t, strings.HasPrefix(got[0], `{"event":"cmd_output","timestamp":1,"output":"xxx`))
	srv.mu.Lock()
	assert.GreaterOrEqual(t, srv.pushes, 2, "split at the event count limit")
	srv.mu.Unlock()

	hook := &warnHook{}
	log.AddHook(hook)
	t.Cleanup(func() { log.StandardLogger().ReplaceHooks(make(log.LevelHooks)) })
	q := newTestPusher(t, srv.server.URL)
	q.max = 1000
	defer func() { overflowWarnings = nil }()
	hook.into = &overflowWarnings
	for i := 0; i < 100; i++ {
		q.LogEvent(&eventlogger.CommandOutputEvent{Event: "cmd_output", Timestamp: i, Output: "0123456789"})
	}
	q.mu.Lock()
	require.NotEmpty(t, overflowWarnings)
	assert.Len(t, overflowWarnings, 1, "logged once per job")
	assert.Contains(t, overflowWarnings[0], "push buffer full (")
	assert.True(t, q.stopped, "past the buffer cap streaming stops")
	assert.Empty(t, q.events)
	q.mu.Unlock()
}

func Test__LogStopIsBoundedWhenTheEndpointIsDown(t *testing.T) {
	srv := newFakeLogs(t)
	url := srv.server.URL
	srv.server.Close()
	p := newTestPusher(t, url)
	p.LogEvent(&eventlogger.JobStartedEvent{Event: "job_started", Timestamp: 1})
	start := time.Now()
	p.Stop(time.Second)
	assert.Less(t, time.Since(start), 3*time.Second)
	p.Stop(time.Second) // idempotent
}

func Test__NilPusherIsSafe(t *testing.T) {
	var c *Collector
	p := c.Logs()
	p.LogEvent(&eventlogger.JobStartedEvent{})
	p.Stop(time.Second)
}

func Test__MetricsAndLogsGoOutInOneRequest(t *testing.T) {
	srv := newFakeLogs(t)
	c := newTestCollector(t, srv.server.URL, newFakeFS(t), nil)
	c.sample()
	c.sample()
	c.Logs().LogEvent(&eventlogger.JobStartedEvent{Event: "job_started", Timestamp: 1})
	require.True(t, c.push(t.Context()))
	srv.mu.Lock()
	assert.Equal(t, 1, srv.pushes, "one request for both")
	assert.Positive(t, srv.metricsSeen)
	srv.mu.Unlock()
	assert.Len(t, srv.lines(), 1)
}

func Test__MetricsNeverWaitForLogs(t *testing.T) {
	srv := newFakeLogs(t)
	c := newTestCollector(t, srv.server.URL, newFakeFS(t), nil)
	c.sample()
	c.sample()
	require.True(t, c.push(t.Context()), "no log events: metrics go out alone")
	srv.mu.Lock()
	assert.Equal(t, 1, srv.pushes)
	assert.Positive(t, srv.metricsSeen)
	srv.mu.Unlock()

	assert.True(t, c.push(t.Context()), "nothing pending: no request")
	srv.mu.Lock()
	assert.Equal(t, 1, srv.pushes)
	srv.mu.Unlock()
}

func Test__StoppedLogsKeepMetricsGoing(t *testing.T) {
	srv := newFakeLogs(t)
	srv.answer = func(n int) int {
		if n == 1 {
			return http.StatusRequestEntityTooLarge // logs section: job log cap
		}
		return 0
	}
	c := newTestCollector(t, srv.server.URL, newFakeFS(t), nil)
	c.Logs().LogEvent(&eventlogger.JobStartedEvent{Event: "job_started", Timestamp: 1})
	require.True(t, c.push(t.Context()))
	c.Logs().LogEvent(&eventlogger.JobStartedEvent{Event: "job_started", Timestamp: 2})
	c.sample()
	c.sample()
	require.True(t, c.push(t.Context()))
	srv.mu.Lock()
	defer srv.mu.Unlock()
	assert.Equal(t, 2, srv.pushes, "metrics still pushed")
	assert.Positive(t, srv.metricsSeen)
	assert.Empty(t, srv.stored, "no more logs after the cap")
}

func Test__DefaultCadenceIsOnePushPerSample(t *testing.T) {
	assert.Equal(t, 2*time.Second, DefaultFlushInterval)
	assert.Equal(t, 2*time.Second, DefaultSampleInterval)
}

func Test__LongCommandKeepsTheLogStreaming(t *testing.T) {
	srv := newFakeLogs(t) // 422s any text field over the server limits
	p := newTestPusher(t, srv.server.URL)
	dir := strings.Repeat("d", LogMaxDirectiveBytes+1)
	p.LogEvent(&eventlogger.CommandStartedEvent{Event: "cmd_started", Timestamp: 1, Directive: dir})
	p.LogEvent(&eventlogger.CommandOutputEvent{Event: "cmd_output", Timestamp: 1, Output: strings.Repeat("é", LogMaxOutputBytes)})
	p.LogEvent(&eventlogger.CommandFinishedEvent{Event: "cmd_finished", Timestamp: 2, Directive: dir, ExitCode: 0, StartedAt: 1, FinishedAt: 2})
	p.LogEvent(&eventlogger.JobFinishedEvent{Event: "job_finished", Timestamp: 3, Result: strings.Repeat("r", 100)})
	require.True(t, p.c.push(t.Context()))
	p.mu.Lock()
	assert.False(t, p.stopped, "streaming continues")
	p.mu.Unlock()
	got := srv.lines()
	require.Len(t, got, 4)
	for _, l := range got {
		var ev struct{ Directive, Output, Result string }
		require.NoError(t, json.Unmarshal([]byte(l), &ev))
		for _, f := range []string{ev.Directive, ev.Output, ev.Result} {
			if f != "" {
				assert.True(t, strings.HasSuffix(f, LogTruncatedMarker), "cut, not dropped")
				assert.True(t, utf8.ValidString(f))
			}
		}
	}
}

func Test__EscapedOutputStillFitsABatch(t *testing.T) {
	srv := newFakeLogs(t)
	p := newTestPusher(t, srv.server.URL)
	// 256 KiB of control characters encodes to ~1.5 MiB of JSON.
	p.LogEvent(&eventlogger.CommandOutputEvent{Event: "cmd_output", Timestamp: 1, Output: strings.Repeat("\x01", LogMaxOutputBytes)})
	p.LogEvent(&eventlogger.CommandOutputEvent{Event: "cmd_output", Timestamp: 2, Output: "after\n"})
	require.True(t, p.c.push(t.Context()))
	got := srv.lines()
	require.Len(t, got, 2)
	assert.LessOrEqual(t, len(got[0]), MaxLogBatchBytes)
	assert.Contains(t, got[1], "after")
}

func Test__EventsWithinLimitsAreUnchanged(t *testing.T) {
	for _, e := range []interface{}{
		&eventlogger.CommandStartedEvent{Event: "cmd_started", Timestamp: 1, Directive: strings.Repeat("d", LogMaxDirectiveBytes)},
		&eventlogger.CommandOutputEvent{Event: "cmd_output", Timestamp: 1, Output: strings.Repeat("o", LogMaxOutputBytes)},
		&eventlogger.CommandFinishedEvent{Event: "cmd_finished", Timestamp: 2, Directive: "make", ExitCode: 2, StartedAt: 1, FinishedAt: 2},
		&eventlogger.JobFinishedEvent{Event: "job_finished", Timestamp: 3, Result: "passed"},
		&eventlogger.JobStartedEvent{Event: "job_started", Timestamp: 0},
	} {
		want, _ := json.Marshal(e)
		got, err := encodeEvent(e)
		require.NoError(t, err)
		assert.Equal(t, string(want), string(got), "byte for byte the file backend line")
	}
}

// The server applies the same limits and marker.
// Changing one side means changing both.
func Test__LogLimitsMatchTheServer(t *testing.T) {
	assert.Equal(t, 64<<10, LogMaxDirectiveBytes)
	assert.Equal(t, 256<<10, LogMaxOutputBytes)
	assert.Equal(t, 64, LogMaxResultBytes)
	assert.Equal(t, " [truncated]", LogTruncatedMarker)
}

// An edge filter in front of the endpoint refuses requests whose log section
// it does not like (403). Metrics must keep flowing without the logs.
func Test__RefusedRequestStopsLogsButKeepsMetrics(t *testing.T) {
	for _, code := range []int{http.StatusForbidden, http.StatusRequestEntityTooLarge, http.StatusUnprocessableEntity,
		http.StatusBadRequest, http.StatusUnsupportedMediaType} {
		var mu sync.Mutex
		metricsOnly := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/v1/token/"+testJobID {
				_, _ = fmt.Fprint(w, `{"token":"t","expires_at":0}`)
				return
			}
			in, _, ok := ingestBody(r)
			if !ok {
				w.WriteHeader(http.StatusUnsupportedMediaType)
				return
			}
			if in.Logs != nil {
				w.WriteHeader(code)
				return
			}
			mu.Lock()
			metricsOnly++
			mu.Unlock()
			_, _ = fmt.Fprint(w, `{"metrics":{"status":204}}`)
		}))
		c := newTestCollector(t, srv.URL, newFakeFS(t), nil)
		c.Logs().LogEvent(&eventlogger.CommandOutputEvent{Event: "cmd_output", Timestamp: 1, Output: "select * from users where 1=1"})
		c.sample()
		c.sample()
		assert.False(t, c.push(t.Context()), "%d: metrics pinned for a resend", code)
		require.True(t, c.push(t.Context()), "%d", code)
		c.sample()
		require.True(t, c.push(t.Context()), "%d", code)
		mu.Lock()
		assert.Equal(t, 2, metricsOnly, "%d: metrics resent alone, then keep flowing", code)
		mu.Unlock()
		c.mu.Lock()
		assert.False(t, c.stopped, "%d", code)
		c.mu.Unlock()
		c.Logs().mu.Lock()
		assert.True(t, c.Logs().stopped, "%d: logs stop", code)
		c.Logs().mu.Unlock()
		srv.Close()
	}
}

func Test__GoneStopsEverything(t *testing.T) {
	srv := newFakeLogs(t)
	srv.answer = func(int) int { return http.StatusGone }
	c := newTestCollector(t, srv.server.URL, newFakeFS(t), nil)
	c.Logs().LogEvent(&eventlogger.JobStartedEvent{Event: "job_started", Timestamp: 1})
	c.sample()
	c.sample()
	require.True(t, c.push(t.Context()))
	c.mu.Lock()
	assert.True(t, c.stopped)
	c.mu.Unlock()
}

var overflowWarnings []string

// warnHook collects warning messages.
type warnHook struct{ into *[]string }

func (h *warnHook) Levels() []log.Level { return []log.Level{log.WarnLevel} }

func (h *warnHook) Fire(e *log.Entry) error {
	if h.into != nil && strings.Contains(e.Message, "push buffer full") {
		*h.into = append(*h.into, e.Message)
	}
	return nil
}
