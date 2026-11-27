package jobmetrics

import (
	"context"
	"encoding/json"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/semaphoreci/agent/pkg/eventlogger"

	log "github.com/sirupsen/logrus"
)

// Log push limits (must match the server).
const (
	LogSchemaVersion    = 1
	MaxLogEventsPerPush = 1000
	MaxLogBatchBytes    = 1 << 20
	// Text field limits, equal to the metrics endpoint's own limits.
	// Longer fields are cut here, on a rune boundary, ending in
	// LogTruncatedMarker, so every event is accepted and the seq numbering
	// never has a hole.
	LogMaxDirectiveBytes = 64 << 10
	LogMaxOutputBytes    = 256 << 10
	LogMaxResultBytes    = 64
	LogTruncatedMarker   = " [truncated]"
	// A single encoded event must also fit in a batch: escaping can make an
	// output's JSON up to 6x its bytes (control characters as \u00XX).
	maxLogEventBytes = MaxLogBatchBytes - 1024
	// Bounded memory: past this the pusher stops streaming. The local log
	// file stays complete and is archived as before.
	DefaultMaxLogBuffered = 8 << 20
)

// LogPusher queues the job's log events, numbered from 0, for the
// collector's combined push (the logs section of POST <url>/api/v1/ingest). The
// local file backend stays the source of truth; this never blocks or fails
// the job. Every event is sent as the file backend writes it (json.Marshal
// of the event struct), so output keeps newlines and ANSI.
type LogPusher struct {
	c *Collector

	mu      sync.Mutex
	events  [][]byte // pending, events[0] has seq base
	base    int64
	next    int64 // seq of the next event written
	bytes   int
	max     int
	stopped bool

	stopOnce sync.Once
}

// Logs returns the collector's log pusher (nil when metrics are off).
func (c *Collector) Logs() *LogPusher {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.logs == nil {
		c.logs = &LogPusher{c: c, max: DefaultMaxLogBuffered}
	}
	return c.logs
}

// LogEvent queues one event. Safe for concurrent use; never blocks on I/O.
func (p *LogPusher) LogEvent(event interface{}) {
	if p == nil {
		return
	}
	line, err := encodeEvent(event)
	if err != nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.stopped {
		return
	}
	if p.bytes+len(line) > p.max {
		log.Warn("Job logs: push buffer full, streaming stops (the local log is complete)")
		p.stopped = true
		p.events, p.bytes = nil, 0
		return
	}
	p.events = append(p.events, line)
	p.bytes += len(line)
	p.next++
}

// encodeEvent marshals an event exactly like the file backend, after
// cutting its text fields to the server's limits. Events within the limits
// are encoded byte for byte as the file backend writes them.
func encodeEvent(event interface{}) ([]byte, error) {
	switch e := event.(type) {
	case *eventlogger.CommandStartedEvent:
		c := *e
		c.Directive = clip(c.Directive, LogMaxDirectiveBytes)
		event = &c
	case *eventlogger.CommandFinishedEvent:
		c := *e
		c.Directive = clip(c.Directive, LogMaxDirectiveBytes)
		event = &c
	case *eventlogger.JobFinishedEvent:
		c := *e
		c.Result = clip(c.Result, LogMaxResultBytes)
		event = &c
	case *eventlogger.CommandOutputEvent:
		c := *e
		c.Output = clip(c.Output, LogMaxOutputBytes)
		line, err := json.Marshal(&c)
		// Escaping can still push the encoded line past a batch: cut more.
		for limit := len(c.Output) / 2; err == nil && len(line) > maxLogEventBytes && limit > 0; limit /= 2 {
			c.Output = clip(e.Output, limit)
			line, err = json.Marshal(&c)
		}
		return line, err
	}
	return json.Marshal(event)
}

// clip mirrors the server's logs.Clip: unchanged when it fits, else the
// longest rune-whole prefix that fits with LogTruncatedMarker.
func clip(s string, max int) string {
	if len(s) <= max {
		return s
	}
	cut := max - len(LogTruncatedMarker)
	if cut < 0 {
		cut = 0
	}
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + LogTruncatedMarker
}

// Stop pushes what is left, bounded by timeout. Call it after the job's
// job_finished event was logged; the collector's own loop has usually
// stopped by then.
func (p *LogPusher) Stop(timeout time.Duration) {
	if p == nil {
		return
	}
	p.stopOnce.Do(func() {
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		for i := 0; i < 5 && ctx.Err() == nil; i++ {
			if p.c.push(ctx) {
				return
			}
			select {
			case <-ctx.Done():
			case <-time.After(500 * time.Millisecond):
			}
		}
		log.Warn("Job logs: could not push everything before the deadline")
	})
}

type logBatch struct {
	V      int               `json:"v"`
	Agent  string            `json:"agent"`
	Seq    int64             `json:"seq"`
	Events []json.RawMessage `json:"events"`
}

// section encodes the pending events as a log section, nil when there is
// nothing to send.
func (p *LogPusher) section() []byte {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.stopped || len(p.events) == 0 {
		return nil
	}
	b := logBatch{V: LogSchemaVersion, Agent: p.c.opts.AgentVersion, Seq: p.base}
	size := 128
	for _, e := range p.events {
		if len(b.Events) == MaxLogEventsPerPush || (len(b.Events) > 0 && size+len(e)+1 > MaxLogBatchBytes) {
			break
		}
		b.Events = append(b.Events, e)
		size += len(e) + 1
	}
	body, err := json.Marshal(&b)
	if err != nil {
		return nil
	}
	return body
}

// apply books the outcome of a log section.
func (p *LogPusher) apply(res result, next int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	switch res {
	case resultOK:
		p.ack(next)
	case resultStop, resultDrop:
		p.stopped = true
		p.events, p.bytes = nil, 0
	}
}

// ack drops events below next; callers hold p.mu. A server behind what we
// already dropped cannot be repaired from here: stop streaming.
func (p *LogPusher) ack(next int64) {
	// The server never answers 200 without taking the batch's first event,
	// and a 409 always reports a seq below ours: anything else is a bug that
	// resending cannot fix.
	if next <= p.base || next > p.next {
		log.Warnf("Job logs: server expects seq %d outside %d-%d, stopping", next, p.base, p.next)
		p.stopped = true
		p.events, p.bytes = nil, 0
		return
	}
	n := int(next - p.base)
	for _, e := range p.events[:n] {
		p.bytes -= len(e)
	}
	p.events = p.events[n:]
	p.base = next
}
