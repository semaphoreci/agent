package jobmetrics

import (
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"math"
	"unicode/utf8"

	"google.golang.org/protobuf/encoding/protowire"
)

// The ingest request is a protobuf IngestRequest (ingest.proto), written by
// hand with protowire: fields in number order, zero scalars omitted, the
// same bytes protoc produces (testdata/golden.bin).

// ContentType of an ingest request.
const ContentType = "application/x-protobuf"

// GzipMinBytes: requests this large or larger are sent gzipped. A
// metrics-only push (one sample, about 70 bytes) or one with a single log
// line (about 140-190 bytes) gets bigger with gzip's 18 bytes of framing;
// from two log lines on (about 300 bytes) gzip saves 20% and more, and 75%
// at ten lines.
const GzipMinBytes = 256

// Field numbers (ingest.proto).
const (
	reqAgent   = 1
	reqMetrics = 2
	reqLogs    = 3

	metMeta    = 1
	metSamples = 2
	metEvents  = 3

	metaNCPU     = 1
	metaMemTotal = 2

	logSeq    = 1
	logEvents = 2

	evType           = 1
	evT              = 2
	evCI             = 3
	evText           = 4
	evExit           = 5
	evDurMs          = 6
	evSamplesTaken   = 7
	evSamplesDropped = 8
)

// Sample field numbers, in ingest.proto order.
const (
	sT = iota + 1
	sCI
	sCPU
	sSt
	sMem
	sDR
	sDW
	sDRO
	sDWO
	sRX
	sTX
	sRXP
	sTXP
	sPeers
	sUDP
)

var eventTypes = map[string]uint64{"cmd_started": 1, "cmd_finished": 2, "job_finished": 3}

func appendVarint(b []byte, num protowire.Number, v uint64) []byte {
	if v == 0 {
		return b
	}
	b = protowire.AppendTag(b, num, protowire.VarintType)
	return protowire.AppendVarint(b, v)
}

func appendField(b []byte, num protowire.Number, data []byte) []byte {
	b = protowire.AppendTag(b, num, protowire.BytesType)
	return protowire.AppendBytes(b, data)
}

// hundredths is a percentage as sent: hundredths of a percent.
func hundredths(pct float64) uint64 {
	if !(pct > 0) {
		return 0
	}
	return uint64(math.Round(min(pct, 100) * 100))
}

func u64(v int64) uint64 {
	if v < 0 {
		return 0
	}
	return uint64(v)
}

// encodeMetrics is a Metrics message.
func encodeMetrics(meta *Meta, samples []Sample, events []Event) []byte {
	var b, x []byte
	if meta != nil {
		x = appendVarint(x[:0], metaNCPU, u64(meta.NCPU))
		x = appendVarint(x, metaMemTotal, u64(meta.MemTotal))
		b = appendField(b, metMeta, x)
	}
	for i := range samples {
		s := &samples[i]
		x = appendVarint(x[:0], sT, u64(s.T))
		x = appendVarint(x, sCI, protowire.EncodeZigZag(s.CI))
		x = appendVarint(x, sCPU, hundredths(s.CPU))
		x = appendVarint(x, sSt, hundredths(s.Steal))
		x = appendVarint(x, sMem, u64(s.Mem))
		x = appendVarint(x, sDR, s.DR)
		x = appendVarint(x, sDW, s.DW)
		x = appendVarint(x, sDRO, s.DRO)
		x = appendVarint(x, sDWO, s.DWO)
		x = appendVarint(x, sRX, s.RX)
		x = appendVarint(x, sTX, s.TX)
		x = appendVarint(x, sRXP, s.RXP)
		x = appendVarint(x, sTXP, s.TXP)
		x = appendVarint(x, sPeers, u64(s.Peers))
		x = appendVarint(x, sUDP, u64(s.UDP))
		b = appendField(b, metSamples, x)
	}
	for i := range events {
		e := &events[i]
		x = appendVarint(x[:0], evType, eventTypes[e.Type])
		x = appendVarint(x, evT, u64(e.T))
		if e.CI != nil {
			x = appendVarint(x, evCI, u64(*e.CI))
		}
		if e.Text != nil && *e.Text != "" {
			x = protowire.AppendTag(x, evText, protowire.BytesType)
			x = protowire.AppendString(x, *e.Text)
		}
		if e.Exit != nil {
			x = appendVarint(x, evExit, protowire.EncodeZigZag(*e.Exit))
		}
		if e.DurMs != nil {
			x = appendVarint(x, evDurMs, u64(*e.DurMs))
		}
		if e.SamplesTaken != nil {
			x = appendVarint(x, evSamplesTaken, u64(*e.SamplesTaken))
		}
		if e.SamplesDropped != nil {
			x = appendVarint(x, evSamplesDropped, u64(*e.SamplesDropped))
		}
		b = appendField(b, metEvents, x)
	}
	return b
}

// encodeLogs is a Logs message.
func encodeLogs(seq int64, events [][]byte) []byte {
	b := appendVarint(nil, logSeq, u64(seq))
	for _, e := range events {
		b = appendField(b, logEvents, e)
	}
	return b
}

// logEventCost is what one event adds to a Logs message besides its bytes:
// the tag and the length (at most 3 bytes below 2 MiB).
const logEventCost = 1 + 3

// encodeRequest is an IngestRequest from encoded sections (nil = absent).
func encodeRequest(agent string, metrics, logs []byte) []byte {
	b := make([]byte, 0, len(agent)+len(metrics)+len(logs)+16)
	if agent != "" {
		b = protowire.AppendTag(b, reqAgent, protowire.BytesType)
		b = protowire.AppendString(b, agent)
	}
	if metrics != nil {
		b = appendField(b, reqMetrics, metrics)
	}
	if logs != nil {
		b = appendField(b, reqLogs, logs)
	}
	return b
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
	Raw     []byte // the section as encoded
}

// LogsSection is the decoded logs section.
type LogsSection struct {
	Seq    int64
	Events [][]byte
	Raw    []byte // the section as encoded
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
	in := &Ingest{}
	err := walk(body, func(num protowire.Number, v uint64, data []byte) error {
		switch num {
		case reqAgent:
			if !utf8.Valid(data) {
				return errMalformed
			}
			in.Agent = string(data)
		case reqMetrics:
			m, err := decodeMetrics(data)
			in.Metrics = m
			return err
		case reqLogs:
			l := &LogsSection{Events: [][]byte{}, Raw: data}
			in.Logs = l
			return walk(data, func(num protowire.Number, v uint64, data []byte) error {
				switch num {
				case logSeq:
					l.Seq = s64(v)
				case logEvents:
					l.Events = append(l.Events, data)
				}
				return nil
			})
		}
		return nil
	})
	return in, err
}

var errMalformed = errors.New("malformed protobuf")

// s64 reads an int64 field: two's complement on the wire.
func s64(v uint64) int64 {
	return int64(v) // #nosec G115 -- the proto int64 encoding
}

// walk calls fn for every varint and length-delimited field.
func walk(b []byte, fn func(num protowire.Number, v uint64, data []byte) error) error {
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 || !num.IsValid() {
			return errMalformed
		}
		b = b[n:]
		var v uint64
		var data []byte
		switch typ {
		case protowire.VarintType:
			v, n = protowire.ConsumeVarint(b)
		case protowire.BytesType:
			data, n = protowire.ConsumeBytes(b)
		default:
			n = protowire.ConsumeFieldValue(num, typ, b)
		}
		if n < 0 {
			return errMalformed
		}
		b = b[n:]
		if err := fn(num, v, data); err != nil {
			return err
		}
	}
	return nil
}

func decodeMetrics(b []byte) (*MetricsSection, error) {
	m := &MetricsSection{Samples: []Sample{}, Events: []Event{}, Raw: b}
	err := walk(b, func(num protowire.Number, _ uint64, data []byte) error {
		switch num {
		case metMeta:
			meta := &Meta{}
			m.Meta = meta
			return walk(data, func(num protowire.Number, v uint64, _ []byte) error {
				switch num {
				case metaNCPU:
					meta.NCPU = s64(v)
				case metaMemTotal:
					meta.MemTotal = s64(v)
				}
				return nil
			})
		case metSamples:
			var v [sUDP + 1]uint64
			if err := walk(data, func(num protowire.Number, x uint64, _ []byte) error {
				if num >= sT && num <= sUDP {
					v[num] = x
				}
				return nil
			}); err != nil {
				return err
			}
			m.Samples = append(m.Samples, Sample{
				T: s64(v[sT]), CI: protowire.DecodeZigZag(v[sCI]),
				CPU: float64(v[sCPU]) / 100, Steal: float64(v[sSt]) / 100, Mem: s64(v[sMem]),
				DR: v[sDR], DW: v[sDW], DRO: v[sDRO], DWO: v[sDWO], RX: v[sRX], TX: v[sTX], RXP: v[sRXP], TXP: v[sTXP],
				Peers: s64(v[sPeers]), UDP: s64(v[sUDP]),
			})
		case metEvents:
			e, err := decodeEvent(data)
			if err != nil {
				return err
			}
			m.Events = append(m.Events, e)
		}
		return nil
	})
	return m, err
}

func decodeEvent(b []byte) (Event, error) {
	var e Event
	set := func(v int64) *int64 { return &v }
	err := walk(b, func(num protowire.Number, v uint64, data []byte) error {
		switch num {
		case evType:
			for name, n := range eventTypes {
				if n == v {
					e.Type = name
				}
			}
		case evT:
			e.T = s64(v)
		case evCI:
			e.CI = set(s64(v))
		case evText:
			if !utf8.Valid(data) {
				return errMalformed
			}
			s := string(data)
			e.Text = &s
		case evExit:
			e.Exit = set(protowire.DecodeZigZag(v))
		case evDurMs:
			e.DurMs = set(s64(v))
		case evSamplesTaken:
			e.SamplesTaken = set(s64(v))
		case evSamplesDropped:
			e.SamplesDropped = set(s64(v))
		}
		return nil
	})
	// Absent scalars are zero: fill the fields each type always carries.
	orZero := func(p **int64) {
		if *p == nil {
			*p = set(0)
		}
	}
	switch e.Type {
	case "cmd_started":
		orZero(&e.CI)
		if e.Text == nil {
			s := ""
			e.Text = &s
		}
	case "cmd_finished":
		orZero(&e.CI)
		orZero(&e.Exit)
		orZero(&e.DurMs)
	case "job_finished":
		orZero(&e.SamplesTaken)
		orZero(&e.SamplesDropped)
	}
	return e, err
}
