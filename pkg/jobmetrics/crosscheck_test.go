package jobmetrics

// Cross-checks of the encoder (the mapping from the collector's types to
// the generated messages) and of the test decoder, DecodeIngest, against
// google.golang.org/protobuf's dynamic messages, driven by ingest.proto's
// descriptor (testdata/ingest.desc = protoc --include_imports
// --descriptor_set_out of ingest.proto).
//
// What the encoder knowingly does beyond plain proto3:
//   - negative values of uint64 fields (mem, peers, udp, event ci and
//     durations, meta) are sent as 0; the sampler never produces them;
//   - cpu and steal are clamped to 0-100 % (NaN is 0) and sent as
//     hundredths;
//   - an empty metrics or logs section is not sent at all.
// The proto has no repeated scalars, so there is no packed encoding.

import (
	"bytes"
	"math"
	"math/rand"
	"os"
	"testing"

	pb "github.com/semaphoreci/agent/pkg/jobmetrics/ingestpb"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/dynamicpb"
)

func descriptor(t testing.TB) protoreflect.MessageDescriptor {
	t.Helper()
	raw, err := os.ReadFile("testdata/ingest.desc")
	require.NoError(t, err)
	var set descriptorpb.FileDescriptorSet
	require.NoError(t, proto.Unmarshal(raw, &set))
	files, err := protodesc.NewFiles(&set)
	require.NoError(t, err)
	d, err := files.FindDescriptorByName("jobmetrics.ingest.v1.IngestRequest")
	require.NoError(t, err)
	return d.(protoreflect.MessageDescriptor)
}

func set(m *dynamicpb.Message, name string, v protoreflect.Value, zero bool) {
	if !zero {
		m.Set(m.Descriptor().Fields().ByName(protoreflect.Name(name)), v)
	}
}

func child(m *dynamicpb.Message, name string) *dynamicpb.Message {
	fd := m.Descriptor().Fields().ByName(protoreflect.Name(name))
	c := dynamicpb.NewMessage(fd.Message())
	m.Set(fd, protoreflect.ValueOfMessage(c))
	return c
}

func appendChild(m *dynamicpb.Message, name string) *dynamicpb.Message {
	fd := m.Descriptor().Fields().ByName(protoreflect.Name(name))
	c := dynamicpb.NewMessage(fd.Message())
	m.Mutable(fd).List().Append(protoreflect.ValueOfMessage(c))
	return c
}

func deref(p *int64) int64 {
	if p == nil {
		return 0
	}
	return *p
}

// toDynamic is the library message with the values in. Values must be in
// the encoder's domain (see the file comment).
func toDynamic(d protoreflect.MessageDescriptor, in *Ingest) *dynamicpb.Message {
	m := dynamicpb.NewMessage(d)
	set(m, "agent", protoreflect.ValueOfString(in.Agent), in.Agent == "")
	if in.Metrics != nil {
		mm := child(m, "metrics")
		if meta := in.Metrics.Meta; meta != nil {
			x := child(mm, "meta")
			set(x, "ncpu", protoreflect.ValueOfUint32(uint32(meta.NCPU)), meta.NCPU == 0)
			set(x, "mem_total", protoreflect.ValueOfUint64(uint64(meta.MemTotal)), meta.MemTotal == 0)
		}
		for _, s := range in.Metrics.Samples {
			x := appendChild(mm, "samples")
			set(x, "t", protoreflect.ValueOfInt64(s.T), s.T == 0)
			set(x, "ci", protoreflect.ValueOfInt64(s.CI), s.CI == 0)
			set(x, "cpu", protoreflect.ValueOfUint32(uint32(hundredths(s.CPU))), hundredths(s.CPU) == 0)
			set(x, "st", protoreflect.ValueOfUint32(uint32(hundredths(s.Steal))), hundredths(s.Steal) == 0)
			for name, v := range map[string]uint64{"mem": uint64(s.Mem), "dr": s.DR, "dw": s.DW, "dro": s.DRO, "dwo": s.DWO,
				"rx": s.RX, "tx": s.TX, "rxp": s.RXP, "txp": s.TXP, "peers": uint64(s.Peers), "udp": uint64(s.UDP)} {
				set(x, name, protoreflect.ValueOfUint64(v), v == 0)
			}
		}
		for _, e := range in.Metrics.Events {
			x := appendChild(mm, "events")
			typ := protoreflect.EnumNumber(eventTypes[e.Type])
			set(x, "type", protoreflect.ValueOfEnum(typ), typ == 0)
			set(x, "t", protoreflect.ValueOfInt64(e.T), e.T == 0)
			set(x, "ci", protoreflect.ValueOfUint64(uint64(deref(e.CI))), deref(e.CI) == 0)
			if e.Text != nil {
				set(x, "text", protoreflect.ValueOfString(*e.Text), *e.Text == "")
			}
			set(x, "exit", protoreflect.ValueOfInt64(deref(e.Exit)), deref(e.Exit) == 0)
			set(x, "dur_ms", protoreflect.ValueOfUint64(uint64(deref(e.DurMs))), deref(e.DurMs) == 0)
			set(x, "samples_taken", protoreflect.ValueOfUint64(uint64(deref(e.SamplesTaken))), deref(e.SamplesTaken) == 0)
			set(x, "samples_dropped", protoreflect.ValueOfUint64(uint64(deref(e.SamplesDropped))), deref(e.SamplesDropped) == 0)
		}
	}
	if in.Logs != nil {
		l := child(m, "logs")
		set(l, "seq", protoreflect.ValueOfUint64(uint64(in.Logs.Seq)), in.Logs.Seq == 0)
		list := l.Mutable(l.Descriptor().Fields().ByName("events")).List()
		for _, e := range in.Logs.Events {
			list.Append(protoreflect.ValueOfBytes(e))
		}
	}
	return m
}

// encode is what the collector sends for in.
func encode(in *Ingest) []byte {
	var m *pb.Metrics
	var l *pb.Logs
	if in.Metrics != nil {
		m = encodeMetrics(in.Metrics.Meta, in.Metrics.Samples, in.Metrics.Events)
	}
	if in.Logs != nil {
		l = encodeLogs(in.Logs.Seq, in.Logs.Events)
	}
	return mustEncodeRequest(in.Agent, m, l)
}

func randomIngest(rng *rand.Rand) *Ingest {
	nonNeg := func() int64 {
		switch rng.Intn(5) {
		case 0:
			return 0
		case 1:
			return math.MaxInt64
		case 2:
			return int64(rng.Intn(300))
		default:
			return rng.Int63()
		}
	}
	any64 := func() int64 {
		switch rng.Intn(6) {
		case 0:
			return 0
		case 1:
			return math.MaxInt64
		case 2:
			return math.MinInt64
		case 3:
			return -1
		default:
			return rng.Int63() - rng.Int63()
		}
	}
	u := func() uint64 {
		switch rng.Intn(4) {
		case 0:
			return 0
		case 1:
			return math.MaxUint64
		default:
			return rng.Uint64() >> uint(rng.Intn(64))
		}
	}
	str := func() string {
		alphabet := []rune("ab z0_.-+ü✓日\"\\<>&")
		out := make([]rune, rng.Intn(12))
		for i := range out {
			out[i] = alphabet[rng.Intn(len(alphabet))]
		}
		return string(out)
	}
	in := &Ingest{}
	if rng.Intn(4) > 0 {
		in.Agent = str()
	}
	ms := &MetricsSection{Samples: []Sample{}, Events: []Event{}}
	if rng.Intn(2) == 0 {
		ms.Meta = &Meta{NCPU: int64(rng.Uint32()), MemTotal: nonNeg()}
	}
	for i, n := 0, rng.Intn(MaxSamplesPerBatch+1); i < n; i++ {
		ms.Samples = append(ms.Samples, Sample{T: nonNeg(), CI: any64(),
			CPU: float64(rng.Intn(10001)) / 100, Steal: float64(rng.Intn(10001)) / 100, Mem: nonNeg(),
			DR: u(), DW: u(), DRO: u(), DWO: u(), RX: u(), TX: u(), RXP: u(), TXP: u(), Peers: nonNeg(), UDP: nonNeg()})
	}
	for i, n := 0, rng.Intn(MaxEventsPerBatch+1); i < n; i++ {
		e := Event{T: nonNeg()}
		switch rng.Intn(3) {
		case 0:
			e.Type, e.CI, e.Text = "cmd_started", i64p(nonNeg()), strp(str())
		case 1:
			e.Type, e.CI, e.Exit, e.DurMs = "cmd_finished", i64p(nonNeg()), i64p(any64()), i64p(nonNeg())
		default:
			e.Type, e.SamplesTaken, e.SamplesDropped = "job_finished", i64p(nonNeg()), i64p(nonNeg())
		}
		ms.Events = append(ms.Events, e)
	}
	if ms.Meta != nil || len(ms.Samples) > 0 || len(ms.Events) > 0 {
		in.Metrics = ms
	}
	if n := rng.Intn(30); n > 0 {
		in.Logs = &LogsSection{Seq: nonNeg(), Events: [][]byte{}}
		for i := 0; i < n; i++ {
			in.Logs.Events = append(in.Logs.Events, []byte(str()))
		}
	}
	return in
}

func requireSame(t *testing.T, want, got *Ingest, msg string) {
	t.Helper()
	require.Equal(t, want.Agent, got.Agent, msg)
	if want.Metrics == nil {
		require.Nil(t, got.Metrics, msg)
	} else {
		require.NotNil(t, got.Metrics, msg)
		require.Equal(t, want.Metrics.Meta, got.Metrics.Meta, msg)
		require.Equal(t, want.Metrics.Samples, got.Metrics.Samples, msg)
		require.Equal(t, want.Metrics.Events, got.Metrics.Events, msg)
	}
	if want.Logs == nil {
		require.Nil(t, got.Logs, msg)
	} else {
		require.NotNil(t, got.Logs, msg)
		require.Equal(t, want.Logs.Seq, got.Logs.Seq, msg)
		require.Equal(t, len(want.Logs.Events), len(got.Logs.Events), msg)
		for i := range want.Logs.Events {
			require.True(t, bytes.Equal(want.Logs.Events[i], got.Logs.Events[i]), msg)
		}
	}
}

func Test__CrossCheckWithTheProtobufLibrary(t *testing.T) {
	d := descriptor(t)
	rng := rand.New(rand.NewSource(1))
	for i := 0; i < 2000; i++ {
		in := randomIngest(rng)
		want := toDynamic(d, in)

		// Ours -> library.
		lib := dynamicpb.NewMessage(d)
		require.NoError(t, proto.Unmarshal(encode(in), lib), "case %d", i)
		require.True(t, proto.Equal(want, lib), "case %d: library read different values", i)

		// Library -> ours (the library's own field order).
		libBytes, err := proto.Marshal(want)
		require.NoError(t, err)
		got, err := DecodeIngest("", libBytes)
		require.NoError(t, err, "case %d", i)
		requireSame(t, in, got, "case")
	}
}

func Test__GoldenAgreesWithTheLibrary(t *testing.T) {
	d := descriptor(t)
	bin, err := os.ReadFile("testdata/golden.bin")
	require.NoError(t, err)
	lib := dynamicpb.NewMessage(d)
	require.NoError(t, proto.Unmarshal(bin, lib))
	agent, meta, samples, events, seq, logs := goldenRequest()
	in := &Ingest{Agent: agent, Metrics: &MetricsSection{Meta: meta, Samples: samples, Events: events}, Logs: &LogsSection{Seq: seq, Events: logs}}
	assert.True(t, proto.Equal(lib, toDynamic(d, in)))
}

// What the encoder does outside the plain proto3 domain.
func Test__EncoderClampsOutOfDomainValues(t *testing.T) {
	d := descriptor(t)
	in := &Ingest{Agent: "v1", Metrics: &MetricsSection{
		Meta:    &Meta{NCPU: -1, MemTotal: -5},
		Samples: []Sample{{T: -1, CI: -1, CPU: math.NaN(), Steal: 250, Mem: -7, Peers: -1, UDP: math.MinInt64}},
		Events: []Event{{Type: "cmd_finished", T: 1, CI: i64p(-3), Exit: i64p(-1), DurMs: i64p(-9)},
			{Type: "unknown", T: 2}},
	}}
	lib := dynamicpb.NewMessage(d)
	require.NoError(t, proto.Unmarshal(encode(in), lib))
	want := &Ingest{Agent: "v1", Metrics: &MetricsSection{
		Meta:    &Meta{},
		Samples: []Sample{{CI: -1, Steal: 100}},
		Events:  []Event{{Type: "cmd_finished", T: 1, Exit: i64p(-1)}, {T: 2}},
	}}
	assert.True(t, proto.Equal(toDynamic(d, want), lib))
}

func Test__EmptySectionsAreNotSent(t *testing.T) {
	assert.Empty(t, encode(&Ingest{Metrics: &MetricsSection{}}))
	assert.Empty(t, encode(&Ingest{Logs: &LogsSection{}}))
	in, err := DecodeIngest("", encode(&Ingest{Agent: "v1", Metrics: &MetricsSection{Meta: &Meta{}}}))
	require.NoError(t, err)
	assert.NotNil(t, in.Metrics.Meta, "an empty meta is still sent: the section is not empty")
}

func tag(b []byte, num protowire.Number, typ protowire.Type) []byte {
	return protowire.AppendTag(b, num, typ)
}

func bytesField(num protowire.Number, data []byte) []byte {
	return protowire.AppendBytes(tag(nil, num, protowire.BytesType), data)
}

func varintField(num protowire.Number, v uint64) []byte {
	return protowire.AppendVarint(tag(nil, num, protowire.VarintType), v)
}

func cat(parts ...[]byte) []byte { return bytes.Join(parts, nil) }

// Fields out of order, singular scalars sent twice (last wins) and unknown
// fields of every wire type at every level: same values as the library.
func Test__DecoderAgreesOnOrderRepeatsAndUnknownFields(t *testing.T) {
	d := descriptor(t)
	unknown := cat(
		varintField(99, math.MaxUint64),
		protowire.AppendFixed64(tag(nil, 100, protowire.Fixed64Type), 1),
		protowire.AppendFixed32(tag(nil, 101, protowire.Fixed32Type), 1),
		bytesField(102, []byte("x")),
		tag(cat(tag(nil, 103, protowire.StartGroupType), varintField(1, 1)), 103, protowire.EndGroupType),
	)
	sample := cat(varintField(sRX, 77), unknown, varintField(sCI, protowire.EncodeZigZag(-1)), varintField(sT, 1), varintField(sT, 2))
	event := cat(varintField(evExit, protowire.EncodeZigZag(-1)), unknown, varintField(evType, 1), varintField(evType, 2), varintField(evT, 5))
	meta := cat(varintField(metaMemTotal, 1<<30), unknown, varintField(metaNCPU, 4))
	body := cat(unknown,
		bytesField(reqLogs, cat(bytesField(logEvents, []byte("a")), unknown, varintField(logSeq, 3), varintField(logSeq, 9), bytesField(logEvents, []byte("b")))),
		bytesField(reqMetrics, cat(bytesField(metEvents, event), unknown, bytesField(metSamples, sample), bytesField(metMeta, meta))),
		bytesField(reqAgent, []byte("x")), bytesField(reqAgent, []byte("v1")), unknown)
	got, err := DecodeIngest("", body)
	require.NoError(t, err)
	want := &Ingest{Agent: "v1",
		Metrics: &MetricsSection{Meta: &Meta{NCPU: 4, MemTotal: 1 << 30}, Samples: []Sample{{T: 2, CI: -1, RX: 77}},
			Events: []Event{{Type: "cmd_finished", T: 5, CI: i64p(0), Exit: i64p(-1), DurMs: i64p(0)}}},
		Logs: &LogsSection{Seq: 9, Events: [][]byte{[]byte("a"), []byte("b")}}}
	requireSame(t, want, got, "decoded")
	lib := dynamicpb.NewMessage(d)
	require.NoError(t, proto.UnmarshalOptions{DiscardUnknown: true}.Unmarshal(body, lib))
	assert.True(t, proto.Equal(toDynamic(d, want), lib))
}

// Every prefix of the golden request: DecodeIngest fails exactly when the
// library fails, and agrees on the values when both accept.
func Test__TruncatedAtEveryOffset(t *testing.T) {
	d := descriptor(t)
	bin, err := os.ReadFile("testdata/golden.bin")
	require.NoError(t, err)
	for n := 0; n < len(bin); n++ {
		lib := dynamicpb.NewMessage(d)
		libErr := proto.Unmarshal(bin[:n], lib)
		got, err := DecodeIngest("", bin[:n])
		if libErr != nil {
			assert.Error(t, err, "offset %d: the library refuses", n)
			continue
		}
		require.NoError(t, err, "offset %d", n)
		assert.True(t, proto.Equal(lib, toDynamic(d, got)), "offset %d", n)
	}
}

func Test__LengthAndVarintLies(t *testing.T) {
	d := descriptor(t)
	for name, body := range map[string][]byte{
		"11-byte varint":            append(tag(nil, 99, protowire.VarintType), append(bytes.Repeat([]byte{0x80}, 10), 0x01)...),
		"10-byte varint, last > 1":  append(tag(nil, 99, protowire.VarintType), append(bytes.Repeat([]byte{0xff}, 9), 0x02)...),
		"length past the end":       append(tag(nil, reqLogs, protowire.BytesType), 0x05, 0x08),
		"huge length":               append(tag(nil, reqLogs, protowire.BytesType), protowire.AppendVarint(nil, math.MaxUint64)...),
		"nested length past parent": bytesField(reqMetrics, append(tag(nil, metSamples, protowire.BytesType), 0x09, 0x08, 0x01)),
		"field number 0":            {0x00, 0x01},
		"field number 2^29":         append(protowire.AppendVarint(nil, uint64(protowire.MaxValidNumber+1)<<3), 0x01),
		"field number from fuzz":    []byte("\xb8\xc1\xb2\xd200"),
		"stray end group":           tag(nil, 99, protowire.EndGroupType),
		"unterminated group":        tag(nil, 99, protowire.StartGroupType),
		"wire type 6":               {0x0e},
	} {
		require.Error(t, proto.Unmarshal(body, dynamicpb.NewMessage(d)), "%s: library refuses", name)
		_, err := DecodeIngest("", body)
		assert.Error(t, err, name)
	}
}

// The collector's batch limits, at the limit, read back by the library.
func Test__FullBatchesCrossChecked(t *testing.T) {
	d := descriptor(t)
	ms := &MetricsSection{Samples: []Sample{}, Events: []Event{}}
	for i := 0; i < MaxSamplesPerBatch; i++ {
		ms.Samples = append(ms.Samples, Sample{T: 1800000000000 + int64(i)*2000, CI: int64(i), CPU: 99.99, Mem: math.MaxInt64, DR: math.MaxUint64})
	}
	for i := 0; i < MaxEventsPerBatch; i++ {
		ms.Events = append(ms.Events, Event{Type: "cmd_started", T: 1, CI: i64p(MaxCommandIndex), Text: strp(string(bytes.Repeat([]byte("é"), MaxTextRunes)))})
	}
	logs := &LogsSection{Seq: math.MaxInt64, Events: [][]byte{}}
	for i := 0; i < MaxLogEventsPerPush; i++ {
		logs.Events = append(logs.Events, []byte(`{"event":"cmd_output","timestamp":1,"output":"x"}`))
	}
	in := &Ingest{Agent: "v2.7.0", Metrics: ms, Logs: logs}
	lib := dynamicpb.NewMessage(d)
	require.NoError(t, proto.Unmarshal(encode(in), lib))
	assert.True(t, proto.Equal(toDynamic(d, in), lib))
}

// FuzzDecodeIngest: never panics; anything it accepts re-encodes to a fixed
// point; and the library accepts it too.
func FuzzDecodeIngest(f *testing.F) {
	bin, err := os.ReadFile("testdata/golden.bin")
	require.NoError(f, err)
	f.Add(bin)
	f.Add([]byte{})
	f.Add(bytesField(reqMetrics, bytesField(metSamples, nil)))
	f.Add(bytesField(reqLogs, varintField(logSeq, 1)))
	f.Add(tag(tag(nil, 103, protowire.StartGroupType), 103, protowire.EndGroupType))
	d := descriptor(f)
	f.Fuzz(func(t *testing.T, b []byte) {
		in, err := DecodeIngest("", b)
		if err != nil {
			return
		}
		e1 := encode(in)
		in2, err := DecodeIngest("", e1)
		if err != nil {
			t.Fatalf("re-encoded request does not decode: %v", err)
		}
		if e2 := encode(in2); !bytes.Equal(e1, e2) {
			t.Fatalf("encoding is not a fixed point")
		}
		if err := proto.Unmarshal(e1, dynamicpb.NewMessage(d)); err != nil {
			t.Fatalf("our encoding refused by the library: %v", err)
		}
		if err := proto.Unmarshal(b, dynamicpb.NewMessage(d)); err != nil {
			t.Fatalf("accepted here, refused by the library: %v", err)
		}
	})
}
