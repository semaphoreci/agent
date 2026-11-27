package jobmetrics

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync"
	"time"

	log "github.com/sirupsen/logrus"
)

// Log push limits (must match the server).
const (
	LogSchemaVersion    = 1
	MaxLogEventsPerPush = 1000
	MaxLogBatchBytes    = 1 << 20
	// The server rejects events larger than this; such an event is replaced
	// by a truncated copy so the seq numbering never has a hole.
	maxLogOutputBytes = 256 << 10
	// Bounded memory: past this the pusher stops streaming. The local log
	// file stays complete and is archived as before.
	DefaultMaxLogBuffered = 8 << 20
	DefaultLogFlush       = time.Second
)

// LogPusher streams the job's log events, numbered from 0, to
// POST <url>/api/v1/logs/<job_id> with the collector's ingest token. The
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

	pushMu    sync.Mutex
	cancel    context.CancelFunc
	done      chan struct{}
	startOnce sync.Once
	stopOnce  sync.Once
	flush     time.Duration
}

// Logs returns the collector's log pusher (nil when metrics are off).
func (c *Collector) Logs() *LogPusher {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.logs == nil {
		c.logs = &LogPusher{c: c, max: DefaultMaxLogBuffered, flush: DefaultLogFlush}
	}
	return c.logs
}

// LogEvent queues one event. Safe for concurrent use; never blocks on I/O.
func (p *LogPusher) LogEvent(event interface{}) {
	if p == nil {
		return
	}
	line, err := json.Marshal(event)
	if err != nil {
		return
	}
	if len(line) > maxLogOutputBytes {
		line = truncateEvent(line)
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

// truncateEvent keeps an oversized output event's head so the seq stays
// contiguous; anything else oversized becomes an empty output event.
func truncateEvent(line []byte) []byte {
	var m map[string]interface{}
	if json.Unmarshal(line, &m) != nil {
		return line
	}
	if out, ok := m["output"].(string); ok {
		cut := maxLogOutputBytes / 2
		for cut > 0 && !utf8Start(out[cut]) {
			cut--
		}
		m["output"] = out[:cut]
		if b, err := marshalOutput(m); err == nil {
			return b
		}
	}
	return line
}

func utf8Start(b byte) bool { return b&0xC0 != 0x80 }

// marshalOutput re-encodes a cmd_output with the agent's field order.
func marshalOutput(m map[string]interface{}) ([]byte, error) {
	ts, _ := m["timestamp"].(float64)
	return json.Marshal(struct {
		Event     string `json:"event"`
		Timestamp int    `json:"timestamp"`
		Output    string `json:"output"`
	}{Event: "cmd_output", Timestamp: int(ts), Output: m["output"].(string)})
}

// Start pushes in the background.
func (p *LogPusher) Start() {
	if p == nil {
		return
	}
	p.startOnce.Do(func() {
		ctx, cancel := context.WithCancel(context.Background())
		p.mu.Lock()
		p.cancel = cancel
		p.done = make(chan struct{})
		p.mu.Unlock()
		go func() {
			defer close(p.done)
			every(ctx, p.flush, func() { p.push(ctx) })
		}()
	})
}

// Stop pushes what is left, bounded by timeout. Call it after the job's
// job_finished event was logged.
func (p *LogPusher) Stop(timeout time.Duration) {
	if p == nil {
		return
	}
	p.stopOnce.Do(func() {
		p.mu.Lock()
		cancel, done := p.cancel, p.done
		p.mu.Unlock()
		if cancel != nil {
			cancel()
			<-done
		}
		ctx, cancelPush := context.WithTimeout(context.Background(), timeout)
		defer cancelPush()
		for i := 0; i < 5 && ctx.Err() == nil; i++ {
			if p.push(ctx) {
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

// push sends pending events until none are left. Returns false when it has
// to retry later.
func (p *LogPusher) push(ctx context.Context) bool {
	p.pushMu.Lock()
	defer p.pushMu.Unlock()
	for ctx.Err() == nil {
		p.mu.Lock()
		if p.stopped || len(p.events) == 0 {
			p.mu.Unlock()
			return true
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
		p.mu.Unlock()

		body, err := json.Marshal(&b)
		if err != nil {
			return true
		}
		next, res := p.send(ctx, body)
		p.mu.Lock()
		switch res {
		case resultOK:
			p.ack(next)
		case resultStop, resultDrop:
			p.stopped = true
			p.events, p.bytes = nil, 0
		}
		p.mu.Unlock()
		if res == resultRetry {
			return false
		}
	}
	return false
}

// ack drops events below next; callers hold p.mu. A server behind what we
// already dropped cannot be repaired from here: stop streaming.
func (p *LogPusher) ack(next int64) {
	if next < p.base || next > p.next {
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

func (p *LogPusher) send(ctx context.Context, body []byte) (int64, result) {
	c := p.c
	for attempt := 0; attempt < 2; attempt++ {
		token, err := c.ingestToken(ctx, attempt > 0)
		if err != nil {
			if errors.Is(err, errStop) {
				return 0, resultStop
			}
			return 0, resultRetry
		}
		code, next, err := p.post(ctx, token, body)
		if err != nil {
			log.Debugf("Job logs: push: %v", err)
			return 0, resultRetry
		}
		switch code {
		case http.StatusOK, http.StatusConflict:
			// 409: a gap; next tells where the server is. Both ack to next.
			return next, resultOK
		case http.StatusUnauthorized:
			continue
		case http.StatusUnprocessableEntity:
			log.Warn("Job logs: batch rejected by the server, stopping")
			return 0, resultDrop
		case http.StatusGone, http.StatusRequestEntityTooLarge, http.StatusForbidden:
			log.Infof("Job logs: server answered %d, stopping", code)
			return 0, resultStop
		default:
			return 0, resultRetry
		}
	}
	return 0, resultRetry
}

func (p *LogPusher) post(ctx context.Context, token string, body []byte) (int, int64, error) {
	var resp struct {
		NextSeq *int64 `json:"next_seq"`
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.c.opts.URL+"/api/v1/logs/"+p.c.opts.JobID, bytes.NewReader(body))
	if err != nil {
		return 0, 0, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	if p.c.opts.UserAgent != "" {
		req.Header.Set("User-Agent", p.c.opts.UserAgent)
	}
	res, err := p.c.opts.Client.Do(req)
	if err != nil {
		return 0, 0, err
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusOK || res.StatusCode == http.StatusConflict {
		if err := json.NewDecoder(res.Body).Decode(&resp); err != nil || resp.NextSeq == nil {
			return 0, 0, errBadNext
		}
		return res.StatusCode, *resp.NextSeq, nil
	}
	return res.StatusCode, 0, nil
}

var errBadNext = errors.New("logs response without next_seq")
