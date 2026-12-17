package jobmetrics

import (
	"bytes"
	"compress/gzip"
	"math"
	"os"
	"strings"
	"testing"

	pb "github.com/semaphoreci/agent/pkg/jobmetrics/ingestpb"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func i64p(v int64) *int64   { return &v }
func strp(v string) *string { return &v }

// goldenRequest is testdata/golden.txtpb as the collector holds it.
func goldenRequest() (string, *Meta, []Sample, []Event, int64, [][]byte) {
	samples := []Sample{
		{T: 1800000002000, CI: -1},
		{T: 1800000004000, CI: 0, CPU: 100, Steal: 0.01, Mem: 274877906944, DR: 68719476736, DW: 68719476736,
			DRO: 100000000, DWO: 100000000, RX: 68719476736, TX: 68719476736, RXP: 1000000000, TXP: 1000000000,
			Peers: 1000000, UDP: 1000000},
		{T: 1800000006000, CI: 10000, CPU: 33.33, Steal: 12.5, Mem: 1073741824, DR: 4096, DW: 1, DRO: 1,
			RX: 127, TX: 128, RXP: 16383, TXP: 16384, Peers: 3, UDP: 1},
		{T: 1800000008000, CI: 7, CPU: 37.5, Steal: 0.05, Mem: 123456789, DR: 999999999, DWO: 7, RX: 1, RXP: 1},
	}
	events := []Event{
		{Type: "cmd_started", T: 1800000001000, CI: i64p(0), Text: strp("")},
		{Type: "cmd_started", T: 1800000001500, CI: i64p(10000), Text: strp(`make test && echo "ünï <b>" | tee out`)},
		{Type: "cmd_finished", T: 1800000005000, CI: i64p(0), Exit: i64p(0), DurMs: i64p(0)},
		{Type: "cmd_finished", T: 1800000007000, CI: i64p(10000), Exit: i64p(-1), DurMs: i64p(172800000)},
		{Type: "cmd_finished", T: 1800000007500, CI: i64p(7), Exit: i64p(255), DurMs: i64p(1)},
		{Type: "job_finished", T: 1800000009000, SamplesTaken: i64p(0), SamplesDropped: i64p(0)},
		{Type: "job_finished", T: 1800000009500, SamplesTaken: i64p(172800), SamplesDropped: i64p(172800)},
	}
	// The server's log lines for the same events (byte-identical to the
	// file backend), one per line.
	raw, _ := os.ReadFile("testdata/golden_log_lines.ndjson")
	logs := bytes.Split(bytes.TrimSuffix(raw, []byte("\n")), []byte("\n"))
	return "v2.7.0+golden", &Meta{NCPU: 64, MemTotal: 274877906944}, samples, events, 300, logs
}

// testdata/golden.bin is protoc --encode of testdata/golden.txtpb with
// ingest.proto; the server decodes the same file and checks it stores what
// the JSON ingest stored. The collector's encoding must be those bytes.
func Test__EncodingMatchesProtoc(t *testing.T) {
	want, err := os.ReadFile("testdata/golden.bin")
	require.NoError(t, err)
	agent, meta, samples, events, seq, logs := goldenRequest()
	got := mustEncodeRequest(agent, encodeMetrics(meta, samples, events), encodeLogs(seq, logs))
	assert.Equal(t, want, got)
}

func Test__GoldenDecodesToWhatWasEncoded(t *testing.T) {
	bin, err := os.ReadFile("testdata/golden.bin")
	require.NoError(t, err)
	in, err := DecodeIngest("", bin)
	require.NoError(t, err)
	agent, meta, samples, events, seq, logs := goldenRequest()
	assert.Equal(t, agent, in.Agent)
	assert.Equal(t, meta, in.Metrics.Meta)
	assert.Equal(t, samples, in.Metrics.Samples)
	assert.Equal(t, events, in.Metrics.Events)
	assert.Equal(t, seq, in.Logs.Seq)
	assert.Equal(t, logs, in.Logs.Events)
}

func Test__RoundTripZeroAndLargeValues(t *testing.T) {
	zero := Sample{CI: -1}
	big := Sample{T: math.MaxInt64, CI: math.MaxInt64, CPU: 100, Steal: 99.99, Mem: math.MaxInt64,
		DR: math.MaxUint64, DW: math.MaxUint64, DRO: math.MaxUint64, DWO: math.MaxUint64,
		RX: math.MaxUint64, TX: math.MaxUint64, RXP: math.MaxUint64, TXP: math.MaxUint64,
		Peers: math.MaxInt64, UDP: math.MaxInt64}
	minCI := Sample{T: 1, CI: math.MinInt64}
	meta := &Meta{NCPU: 1, MemTotal: math.MaxInt64}
	events := []Event{
		{Type: "cmd_finished", T: 5, CI: i64p(0), Exit: i64p(-1), DurMs: i64p(0)},
		{Type: "cmd_finished", T: 6, CI: i64p(math.MaxInt64), Exit: i64p(math.MinInt64), DurMs: i64p(math.MaxInt64)},
	}
	for _, gz := range []bool{false, true} {
		body := mustEncodeRequest("v1", encodeMetrics(meta, []Sample{zero, big, minCI}, events), encodeLogs(0, [][]byte{{}, []byte("x")}))
		enc := ""
		if gz {
			var err error
			body, err = gzipBody(body)
			require.NoError(t, err)
			enc = "gzip"
		}
		in, err := DecodeIngest(enc, body)
		require.NoError(t, err)
		assert.Equal(t, meta, in.Metrics.Meta)
		assert.Equal(t, []Sample{zero, big, minCI}, in.Metrics.Samples)
		assert.Equal(t, events, in.Metrics.Events)
		assert.EqualValues(t, 0, in.Logs.Seq)
		assert.Equal(t, [][]byte{{}, []byte("x")}, in.Logs.Events)
	}
}

func Test__SectionsAreOptional(t *testing.T) {
	in, err := DecodeIngest("", mustEncodeRequest("v1", nil, encodeLogs(3, [][]byte{[]byte("{}")})))
	require.NoError(t, err)
	assert.Nil(t, in.Metrics)
	assert.EqualValues(t, 3, in.Logs.Seq)
	in, err = DecodeIngest("", mustEncodeRequest("v1", encodeMetrics(&Meta{NCPU: 2, MemTotal: 1 << 30}, nil, nil), nil))
	require.NoError(t, err)
	assert.Nil(t, in.Logs)
	assert.Empty(t, in.Metrics.Samples)
	assert.NotNil(t, in.Metrics.Meta)
}

// Percentages travel as hundredths; what the server stores (k/100) is the
// value the sampler computed.
func Test__PercentagesAreExactInHundredths(t *testing.T) {
	for k := 0; k <= 10000; k++ {
		v := pct(float64(k) / 100)
		require.Equal(t, uint32(k), hundredths(v), "%d", k)
		require.Equal(t, float64(k)/100, v, "%d", k)
	}
	for total := uint64(1); total <= 2000; total += 7 {
		for busy := uint64(0); busy <= total; busy += 3 {
			v := pct(float64(busy) * 100 / float64(total))
			require.Equal(t, v, float64(hundredths(v))/100, "%d/%d", busy, total)
		}
	}
	assert.Equal(t, 0.0, pct(-1))
	assert.Equal(t, 0.0, pct(math.NaN()))
	assert.Equal(t, 100.0, pct(101))
	assert.Equal(t, 33.33, pct(100.0/3))
	assert.Equal(t, 66.67, pct(200.0/3))
}

func Test__LogSectionStaysWithinTheServerCap(t *testing.T) {
	// Events sized so the cap falls right after an event.
	for _, size := range []int{MaxLogBatchBytes/3 - logEventCost, MaxLogBatchBytes / 3, 100 << 10, maxLogEventBytes} {
		c := newTestCollector(t, "http://unused", newFakeFS(t), nil)
		p := c.Logs()
		p.max = 64 << 20
		line := []byte(`"` + strings.Repeat("x", size-2) + `"`)
		for i := 0; i < 8; i++ {
			p.mu.Lock()
			p.events = append(p.events, line)
			p.next++
			p.mu.Unlock()
		}
		sec := p.section()
		require.NotNil(t, sec)
		assert.LessOrEqual(t, proto.Size(sec), MaxLogBatchBytes, "event size %d", size)
		in, err := DecodeIngest("", mustEncodeRequest("v1", nil, sec))
		require.NoError(t, err)
		assert.NotEmpty(t, in.Logs.Events)
		// One more event would not have fitted (the size estimate counts
		// 11 bytes for seq).
		if len(in.Logs.Events) < 8 {
			assert.Greater(t, proto.Size(sec)+len(line)+logEventCost+11, MaxLogBatchBytes, "event size %d: section as full as allowed", size)
		}
	}
}

func Test__GzipThreshold(t *testing.T) {
	assert.Equal(t, 256, GzipMinBytes)
	small := mustEncodeRequest("v2.7.0", encodeMetrics(nil, []Sample{{T: 1800000000000, CI: 3, CPU: 12.5, Mem: 1 << 30, DW: 4096}}, nil), nil)
	assert.Less(t, len(small), 100, "one steady-state sample")
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	_, _ = zw.Write(small)
	_ = zw.Close()
	assert.Greater(t, buf.Len(), len(small), "gzip makes a one-sample push bigger")
}

// mustEncodeRequest is encodeRequest for inputs that are known to encode.
func mustEncodeRequest(agent string, metrics *pb.Metrics, logs *pb.Logs) []byte {
	b, err := encodeRequest(agent, metrics, logs)
	if err != nil {
		panic(err)
	}
	return b
}

func Test__EncodeRequestReturnsAnErrorInsteadOfPanicking(t *testing.T) {
	m := encodeMetrics(&Meta{NCPU: 2, MemTotal: 1 << 30}, nil, nil)

	b, err := encodeRequest("v1", m, nil)
	require.NoError(t, err)
	assert.NotEmpty(t, b)

	// Invalid UTF-8 in a protobuf string field is the one marshal error.
	assert.NotPanics(t, func() {
		b, err = encodeRequest("v\xff", m, nil)
	})
	assert.Error(t, err)
	assert.Nil(t, b)
}
