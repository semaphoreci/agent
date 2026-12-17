package jobmetrics

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"math"

	pb "github.com/semaphoreci/agent/pkg/jobmetrics/ingestpb"
	"google.golang.org/protobuf/proto"
)

// The ingest request is a protobuf IngestRequest (ingest.proto), built with
// the generated code in ingestpb (make pb.gen). testdata/golden.bin pins
// the bytes protoc produces for the same values.

// ContentType of an ingest request.
const ContentType = "application/x-protobuf"

// GzipMinBytes: requests this large or larger are sent gzipped. A
// metrics-only push (one sample, about 70 bytes) or one with a single log
// line (about 140-190 bytes) gets bigger with gzip's 18 bytes of framing;
// from two log lines on (about 300 bytes) gzip saves 20% and more, and 75%
// at ten lines.
const GzipMinBytes = 256

var eventTypes = map[string]pb.Event_Type{
	"cmd_started":  pb.Event_CMD_STARTED,
	"cmd_finished": pb.Event_CMD_FINISHED,
	"job_finished": pb.Event_JOB_FINISHED,
}

// hundredths is a percentage as sent: hundredths of a percent.
func hundredths(pct float64) uint32 {
	if !(pct > 0) {
		return 0
	}
	return uint32(math.Round(min(pct, 100) * 100))
}

func u64(v int64) uint64 {
	if v < 0 {
		return 0
	}
	return uint64(v)
}

func u64p(p *int64) uint64 {
	if p == nil {
		return 0
	}
	return u64(*p)
}

// encodeMetrics is a Metrics message holding copies of the values, so it
// stays the same when the buffers change.
func encodeMetrics(meta *Meta, samples []Sample, events []Event) *pb.Metrics {
	m := &pb.Metrics{}
	if meta != nil {
		m.Meta = &pb.Meta{Ncpu: uint32(min(u64(meta.NCPU), math.MaxUint32)), MemTotal: u64(meta.MemTotal)} // #nosec G115 -- clamped to uint32
	}
	for i := range samples {
		s := &samples[i]
		m.Samples = append(m.Samples, &pb.Sample{
			T: max(s.T, 0), Ci: s.CI, Cpu: hundredths(s.CPU), St: hundredths(s.Steal), Mem: u64(s.Mem),
			Dr: s.DR, Dw: s.DW, Dro: s.DRO, Dwo: s.DWO, Rx: s.RX, Tx: s.TX, Rxp: s.RXP, Txp: s.TXP,
			Peers: u64(s.Peers), Udp: u64(s.UDP),
		})
	}
	for i := range events {
		e := &events[i]
		x := &pb.Event{Type: eventTypes[e.Type], T: max(e.T, 0), Ci: u64p(e.CI), DurMs: u64p(e.DurMs),
			SamplesTaken: u64p(e.SamplesTaken), SamplesDropped: u64p(e.SamplesDropped)}
		if e.Text != nil {
			x.Text = *e.Text
		}
		if e.Exit != nil {
			x.Exit = *e.Exit
		}
		m.Events = append(m.Events, x)
	}
	return m
}

// encodeLogs is a Logs message.
func encodeLogs(seq int64, events [][]byte) *pb.Logs {
	return &pb.Logs{Seq: u64(seq), Events: events}
}

// logEventCost is what one event adds to a Logs message besides its bytes:
// the tag and the length (at most 3 bytes below 2 MiB).
const logEventCost = 1 + 3

// encodeRequest is an IngestRequest from its sections (nil = absent). The
// same messages always encode to the same bytes.
func encodeRequest(agent string, metrics *pb.Metrics, logs *pb.Logs) ([]byte, error) {
	// An empty section carries nothing: not sent.
	if metrics != nil && proto.Size(metrics) == 0 {
		metrics = nil
	}
	if logs != nil && proto.Size(logs) == 0 {
		logs = nil
	}
	// Only invalid UTF-8 fails, and the agent version and command text are
	// sanitized to valid UTF-8; the caller handles it anyway.
	b, err := proto.Marshal(&pb.IngestRequest{Agent: agent, Metrics: metrics, Logs: logs})
	if err != nil {
		return nil, fmt.Errorf("job metrics: encode: %w", err)
	}
	return b, nil
}

// Ingest is a decoded IngestRequest. The agent never decodes requests; this
// is for tests and tools that stand in for the endpoint.
type Ingest struct {
	Agent   string
	Metrics *MetricsSection
	Logs    *LogsSection
}

// MetricsSection is the decoded metrics section.
type MetricsSection struct {
	Meta    *Meta
	Samples []Sample
	Events  []Event
	Raw     []byte // the section encoded
}

// LogsSection is the decoded logs section.
type LogsSection struct {
	Seq    int64
	Events [][]byte
	Raw    []byte // the section encoded
}

// DecodeIngest reads a request body as the endpoint does: gzip when
// contentEncoding is gzip, else as is.
func DecodeIngest(contentEncoding string, body []byte) (*Ingest, error) {
	switch contentEncoding {
	case "gzip":
		zr, err := gzip.NewReader(bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		if body, err = io.ReadAll(zr); err != nil {
			return nil, err
		}
	case "":
	default:
		return nil, fmt.Errorf("content encoding %q", contentEncoding)
	}
	var req pb.IngestRequest
	if err := proto.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	in := &Ingest{Agent: req.Agent}
	if m := req.Metrics; m != nil {
		raw, err := proto.Marshal(m)
		if err != nil {
			return nil, err
		}
		in.Metrics = decodeMetrics(m, raw)
	}
	if l := req.Logs; l != nil {
		raw, err := proto.Marshal(l)
		if err != nil {
			return nil, err
		}
		events := l.Events
		if events == nil {
			events = [][]byte{}
		}
		in.Logs = &LogsSection{Seq: s64(l.Seq), Events: events, Raw: raw}
	}
	return in, nil
}

// s64 reads a uint64 field as int64: two's complement.
func s64(v uint64) int64 {
	return int64(v) // #nosec G115 -- the proto int64 encoding
}

func decodeMetrics(m *pb.Metrics, raw []byte) *MetricsSection {
	out := &MetricsSection{Samples: []Sample{}, Events: []Event{}, Raw: raw}
	if m.Meta != nil {
		out.Meta = &Meta{NCPU: int64(m.Meta.Ncpu), MemTotal: s64(m.Meta.MemTotal)}
	}
	for _, s := range m.Samples {
		out.Samples = append(out.Samples, Sample{
			T: s.T, CI: s.Ci, CPU: float64(s.Cpu) / 100, Steal: float64(s.St) / 100, Mem: s64(s.Mem),
			DR: s.Dr, DW: s.Dw, DRO: s.Dro, DWO: s.Dwo, RX: s.Rx, TX: s.Tx, RXP: s.Rxp, TXP: s.Txp,
			Peers: s64(s.Peers), UDP: s64(s.Udp),
		})
	}
	for _, e := range m.Events {
		out.Events = append(out.Events, decodeEvent(e))
	}
	return out
}

// decodeEvent sets the fields each type carries (zero when absent, as
// proto3 scalars are) and any other field only when it is not zero.
func decodeEvent(e *pb.Event) Event {
	out := Event{T: e.T}
	var want map[string]bool
	for name, n := range eventTypes {
		if n == e.Type {
			out.Type = name
		}
	}
	switch e.Type {
	case pb.Event_CMD_STARTED:
		want = map[string]bool{"ci": true, "text": true}
	case pb.Event_CMD_FINISHED:
		want = map[string]bool{"ci": true, "exit": true, "dur_ms": true}
	case pb.Event_JOB_FINISHED:
		want = map[string]bool{"samples_taken": true, "samples_dropped": true}
	}
	num := func(name string, v int64) *int64 {
		if v == 0 && !want[name] {
			return nil
		}
		return &v
	}
	out.CI = num("ci", s64(e.Ci))
	out.Exit = num("exit", e.Exit)
	out.DurMs = num("dur_ms", s64(e.DurMs))
	out.SamplesTaken = num("samples_taken", s64(e.SamplesTaken))
	out.SamplesDropped = num("samples_dropped", s64(e.SamplesDropped))
	if e.Text != "" || want["text"] {
		s := e.Text
		out.Text = &s
	}
	return out
}
