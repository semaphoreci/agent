package jobmetrics

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/semaphoreci/agent/pkg/eventlogger"
	log "github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// panicTransport panics on every request, with the request's credentials in
// the panic value, the way a bug deep in a client could.
type panicTransport struct{ calls atomic.Int32 }

func (p *panicTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	p.calls.Add(1)
	panic(fmt.Sprintf("transport bug, auth %q", r.Header.Get("Authorization")))
}

// panicClock is the test clock until armed, then panics.
type panicClock struct {
	clock *clock
	armed atomic.Bool
}

func (p *panicClock) now() time.Time {
	if p.armed.Load() {
		panic("clock bug")
	}
	return p.clock.now()
}

func captureLogs(t *testing.T) *logtest.Hook {
	hook := logtest.NewGlobal()
	t.Cleanup(func() { log.StandardLogger().ReplaceHooks(make(log.LevelHooks)) })
	return hook
}

// panicReport is the one error the collector logged for a recovered panic.
func panicReport(t *testing.T, hook *logtest.Hook) string {
	t.Helper()
	var reports []string
	for _, e := range hook.AllEntries() {
		if e.Level == log.ErrorLevel && strings.Contains(e.Message, "Job metrics: panic in the ") {
			reports = append(reports, e.Message)
		}
	}
	require.Len(t, reports, 1)
	assert.Contains(t, reports[0], "goroutine ", "with the stack")
	assert.Contains(t, reports[0], "job metrics are off for the rest of the job")
	assert.NotContains(t, reports[0], "callback-token")
	return reports[0]
}

func Test__PanicInTheSamplerTurnsTheCollectorOff(t *testing.T) {
	hook := captureLogs(t)
	srv := newFakeIngest(t)
	clk := &panicClock{clock: newClock()}
	c := newTestCollector(t, srv.server.URL, newFakeFS(t), func(o *Options) {
		o.SampleInterval = 5 * time.Millisecond
		o.Now = clk.now
	})
	c.Start()
	clk.armed.Store(true)
	require.Eventually(t, c.disabled.Load, 5*time.Second, 5*time.Millisecond)

	// The job goes on: its calls into the collector return and do nothing.
	assert.NotPanics(t, func() {
		c.CommandStarted("make")
		c.CommandFinished(0)
	})
	started := time.Now()
	assert.NotPanics(t, func() { c.Stop(5 * time.Second) })
	assert.Less(t, time.Since(started), time.Second)
	_, pushes, _ := srv.snapshot()
	assert.Zero(t, pushes)
	assert.Contains(t, panicReport(t, hook), "panic in the sampler")
}

func Test__PanicInThePusherTurnsTheCollectorOff(t *testing.T) {
	hook := captureLogs(t)
	rt := &panicTransport{}
	c := newTestCollector(t, "http://metrics.invalid", newFakeFS(t), func(o *Options) {
		o.FlushInterval = 5 * time.Millisecond
		o.Client = &http.Client{Transport: rt}
	})
	c.Start() // the baseline sample leaves the meta to push
	require.Eventually(t, c.disabled.Load, 5*time.Second, 5*time.Millisecond)

	assert.NotPanics(t, func() {
		c.CommandStarted("make")
		c.sample()
		c.CommandFinished(1)
		c.Stop(5 * time.Second)
	})
	assert.Equal(t, int32(1), rt.calls.Load(), "nothing is sent after the panic")
	report := panicReport(t, hook)
	assert.Contains(t, report, "panic in the pusher")
	assert.Contains(t, report, "[redacted]", "the token in the panic value is removed")
}

func Test__PanicInTheFinalFlushIsContained(t *testing.T) {
	hook := captureLogs(t)
	rt := &panicTransport{}
	c := newTestCollector(t, "http://metrics.invalid", newFakeFS(t), func(o *Options) {
		o.Client = &http.Client{Transport: rt}
	})
	c.Start()
	c.CommandStarted("make")
	c.sample()
	c.CommandFinished(0)
	require.False(t, c.disabled.Load())

	started := time.Now()
	assert.NotPanics(t, func() { c.Stop(5 * time.Second) })
	assert.Less(t, time.Since(started), time.Second, "no retries after the panic")
	assert.True(t, c.disabled.Load())
	assert.Equal(t, int32(1), rt.calls.Load())
	assert.Contains(t, panicReport(t, hook), "panic in the final flush")

	// The log pusher's flush shares the collector's fate.
	assert.NotPanics(t, func() { c.Logs().Stop(time.Second) })
	assert.Equal(t, int32(1), rt.calls.Load())
}

func Test__PanicInACommandHookIsContained(t *testing.T) {
	for name, hook := range map[string]func(c *Collector){
		"started":  func(c *Collector) { c.CommandStarted("make") },
		"finished": func(c *Collector) { c.CommandFinished(0) },
	} {
		t.Run(name, func(t *testing.T) {
			logs := captureLogs(t)
			srv := newFakeIngest(t)
			clk := &panicClock{clock: newClock()}
			c := newTestCollector(t, srv.server.URL, newFakeFS(t), func(o *Options) { o.Now = clk.now })
			c.Start()
			c.CommandStarted("make")
			clk.armed.Store(true)

			assert.NotPanics(t, func() { hook(c) })
			assert.True(t, c.disabled.Load())
			assert.NotPanics(t, func() { c.Stop(5 * time.Second) })
			_, pushes, _ := srv.snapshot()
			assert.Zero(t, pushes)
			assert.Contains(t, panicReport(t, logs), "panic in the command "+name+" hook")
		})
	}
}

func Test__WithoutAPanicTheCollectorStaysOn(t *testing.T) {
	logs := captureLogs(t)
	srv := newFakeIngest(t)
	c := newTestCollector(t, srv.server.URL, newFakeFS(t), func(o *Options) {
		o.SampleInterval = 5 * time.Millisecond
		o.FlushInterval = 20 * time.Millisecond
	})
	c.Start()
	c.CommandStarted("make")
	assert.Eventually(t, func() bool {
		_, _, batches := srv.snapshot()
		return len(batches) >= 2
	}, 5*time.Second, 10*time.Millisecond)
	c.CommandFinished(0)
	c.Stop(5 * time.Second)

	assert.False(t, c.disabled.Load())
	_, _, batches := srv.snapshot()
	last := batches[len(batches)-1]
	require.NotEmpty(t, last.Events)
	assert.Equal(t, "job_finished", last.Events[len(last.Events)-1].Type)
	for _, e := range logs.AllEntries() {
		assert.NotContains(t, e.Message, "panic")
	}
}

func Test__EncodeErrorDropsTheRequestInsteadOfPanicking(t *testing.T) {
	logs := captureLogs(t)
	srv := newFakeIngest(t)
	c := newTestCollector(t, srv.server.URL, newFakeFS(t), nil)
	c.opts.AgentVersion = "v\xff" // past the sanitizer: the request cannot be encoded
	c.sample()
	c.sample()
	c.Logs().LogEvent(&eventlogger.CommandOutputEvent{Event: "cmd_output", Timestamp: 1, Output: "x"})

	// As with a request the endpoint refuses: the logs stop and the metrics
	// batch is kept for the next push, alone.
	var done bool
	assert.NotPanics(t, func() { done = c.push(context.Background()) })
	assert.False(t, done)
	c.mu.Lock()
	assert.NotNil(t, c.pinBody)
	c.mu.Unlock()

	// Alone it still cannot be encoded: dropped, like a refused batch.
	assert.NotPanics(t, func() { done = c.push(context.Background()) })
	assert.True(t, done)
	_, pushes, _ := srv.snapshot()
	assert.Zero(t, pushes, "nothing that cannot be encoded is sent")
	assert.False(t, c.disabled.Load(), "an encode error is handled, not a panic")
	c.mu.Lock()
	assert.Empty(t, c.samples)
	assert.Nil(t, c.pinBody)
	assert.Equal(t, 1, c.rejects)
	c.mu.Unlock()
	c.logs.mu.Lock()
	assert.True(t, c.logs.stopped)
	c.logs.mu.Unlock()

	warned := 0
	for _, e := range logs.AllEntries() {
		if strings.Contains(e.Message, "Job metrics: encoding the request") {
			warned++
		}
	}
	assert.Equal(t, 2, warned)
}
