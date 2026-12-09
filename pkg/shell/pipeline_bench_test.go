package shell_test

// Benchmarks for the job output path: TTY -> output buffer -> logger -> log server.
// They only use the package's public API, so the same file runs against older
// implementations too.
//
//   go test ./pkg/shell -run '^$' -bench . -benchtime 1x
//
// AGENT_BENCH_MB sets the output size per operation (default 8).

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/semaphoreci/agent/pkg/eventlogger"
	"github.com/semaphoreci/agent/pkg/shell"
	log "github.com/sirupsen/logrus"
)

type benchCase struct {
	name string
	// shell command printing about `bytes` bytes
	command func(bytes int) string
	// deterministic output that can be checked byte for byte
	exact bool
}

var benchCases = []benchCase{
	{
		// 10-byte lines, the worst case for per-line overhead
		name:    "tiny-lines",
		command: func(n int) string { return fmt.Sprintf(`seq -f '%%09.0f' %d`, n/10) },
		exact:   true,
	},
	{
		name: "4k-lines",
		command: func(n int) string {
			return fmt.Sprintf(`seq -f '%%09.0f' %d | sed 's/$/ %s/'`, n/4096, strings.Repeat("x", 4096-11))
		},
		exact: true,
	},
	{
		// random bytes: invalid UTF-8, control characters, no newlines to speak of
		name:    "binary",
		command: func(n int) string { return fmt.Sprintf(`head -c %d /dev/urandom`, n) },
	},
}

func expectedOutput(c benchCase, n int) string {
	var out strings.Builder
	switch c.name {
	case "tiny-lines":
		for i := 1; i <= n/10; i++ {
			fmt.Fprintf(&out, "%09d\n", i)
		}
	case "4k-lines":
		pad := strings.Repeat("x", 4096-11)
		for i := 1; i <= n/4096; i++ {
			fmt.Fprintf(&out, "%09d %s\n", i, pad)
		}
	}

	return out.String()
}

func benchBytes() int {
	mb, err := strconv.Atoi(os.Getenv("AGENT_BENCH_MB"))
	if err != nil || mb <= 0 {
		mb = 8
	}

	return mb * 1024 * 1024
}

// memorySampler records the peak heap in use and the peak RSS (Linux only).
type memorySampler struct {
	stop     chan struct{}
	done     chan struct{}
	peakHeap uint64
	peakRSS  uint64
}

func startMemorySampler() *memorySampler {
	runtime.GC()
	s := &memorySampler{stop: make(chan struct{}), done: make(chan struct{})}
	go func() {
		defer close(s.done)
		var m runtime.MemStats
		for {
			runtime.ReadMemStats(&m)
			if m.HeapInuse > s.peakHeap {
				s.peakHeap = m.HeapInuse
			}

			if rss := readRSS(); rss > s.peakRSS {
				s.peakRSS = rss
			}

			select {
			case <-s.stop:
				return
			case <-time.After(20 * time.Millisecond):
			}
		}
	}()

	return s
}

func (s *memorySampler) finish() {
	close(s.stop)
	<-s.done
}

func readRSS() uint64 {
	data, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return 0
	}

	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "VmRSS:") {
			fields := strings.Fields(line)
			kb, _ := strconv.ParseUint(fields[1], 10, 64)
			return kb * 1024
		}
	}

	return 0
}

// fakeLoghub accepts log pushes like loghub2 does (start_from + newline separated
// JSON events), checks start_from continuity and rebuilds the command output.
type fakeLoghub struct {
	server   *httptest.Server
	delay    time.Duration
	mu       sync.Mutex
	events   int
	requests int
	gaps     int
	maxBody  int

	// Output is compared as it arrives, against the expected stream,
	// so the server holds no copy of it.
	expected   *bufio.Reader
	received   int
	mismatchAt int
	mismatch   string

	// A \r\n split across two events reaches the UI as a stray \r.
	// Counted, then joined back so the rest of the comparison still lines up.
	heldCR    bool
	crlfSplit int
}

func newFakeLoghub(delay time.Duration, expected io.Reader) *fakeLoghub {
	f := &fakeLoghub{delay: delay, mismatchAt: -1}
	if expected != nil {
		f.expected = bufio.NewReaderSize(expected, 64*1024)
	}

	f.server = httptest.NewServer(http.HandlerFunc(f.handle))
	return f
}

func (f *fakeLoghub) handle(w http.ResponseWriter, r *http.Request) {
	if f.delay > 0 {
		time.Sleep(f.delay)
	}

	startFrom, _ := strconv.Atoi(r.URL.Query().Get("start_from"))
	scanner := bufio.NewScanner(r.Body)
	scanner.Buffer(make([]byte, 1024*1024), 64*1024*1024)

	f.mu.Lock()
	defer f.mu.Unlock()

	f.requests++
	if startFrom != f.events {
		f.gaps++
	}

	size := 0
	for scanner.Scan() {
		line := scanner.Bytes()
		size += len(line) + 1
		if len(line) == 0 {
			continue
		}

		f.events++
		var event struct {
			Event  string `json:"event"`
			Output string `json:"output"`
		}

		if err := json.Unmarshal(line, &event); err == nil && event.Event == "cmd_output" {
			f.verify(event.Output)
		}
	}

	if size > f.maxBody {
		f.maxBody = size
	}

	w.WriteHeader(200)
}

func (f *fakeLoghub) verify(output string) {
	// macOS PTYs turn some \n into \r\r\n under load (same on older agent
	// versions), which leaves a \r\n after normalization. Linux does not.
	if runtime.GOOS == "darwin" {
		output = strings.ReplaceAll(output, "\r\n", "\n")
	}

	if f.heldCR {
		f.heldCR = false
		if strings.HasPrefix(output, "\n") {
			f.crlfSplit++
		} else {
			output = "\r" + output
		}
	}

	if strings.HasSuffix(output, "\r") {
		output = output[:len(output)-1]
		f.heldCR = true
	}

	if f.expected == nil || f.mismatchAt >= 0 {
		f.received += len(output)
		return
	}

	want := make([]byte, len(output))
	n, _ := io.ReadFull(f.expected, want)
	if n != len(output) || string(want) != output {
		i := 0
		for i < n && want[i] == output[i] {
			i++
		}

		f.mismatchAt = f.received + i
		hi := i + 20
		if hi > n {
			hi = n
		}

		f.mismatch = fmt.Sprintf("got %q, want %q", output[i:min(i+20, len(output))], want[i:hi])
	}

	f.received += len(output)
}

// expectedStream generates the output of a benchCase lazily.
type expectedStream struct {
	next, last int
	format     string
	pending    []byte
}

func newExpectedStream(c benchCase, n int) io.Reader {
	switch c.name {
	case "tiny-lines":
		return &expectedStream{next: 1, last: n / 10, format: "%09d\n"}
	case "4k-lines":
		return &expectedStream{next: 1, last: n / 4096, format: "%09d " + strings.Repeat("x", 4096-11) + "\n"}
	}

	return nil
}

func (e *expectedStream) Read(p []byte) (int, error) {
	for len(e.pending) < len(p) && e.next <= e.last {
		e.pending = append(e.pending, fmt.Sprintf(e.format, e.next)...)
		e.next++
	}

	if len(e.pending) == 0 {
		return 0, io.EOF
	}

	n := copy(p, e.pending)
	e.pending = e.pending[n:]
	return n, nil
}

func expectedLength(c benchCase, n int) int {
	switch c.name {
	case "tiny-lines":
		return (n / 10) * 10
	case "4k-lines":
		return (n / 4096) * 4096
	}

	return 0
}

func startShell(b testing.TB) *shell.Shell {
	dir := b.TempDir()
	sh, err := shell.NewShell(dir)
	if err != nil {
		b.Fatal(err)
	}

	if err := sh.Start(); err != nil {
		b.Fatal(err)
	}

	b.Cleanup(func() { _ = sh.Close() })
	return sh
}

// Regression test for slow job output: before, the output buffer slept while
// holding the lock the TTY reader needed, and output drained at ~0.35 MB/s.
func Test__Pipeline__OutputThroughput(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip()
	}

	const lines = 80000
	pad := strings.Repeat("x", 89)
	sh := startShell(t)

	var out strings.Builder
	p := sh.NewProcessWithOutput(fmt.Sprintf(`seq -f '%%010.0f' %d | sed 's/$/ %s/'`, lines, pad), func(s string) {
		out.WriteString(s)
	})

	start := time.Now()
	p.Run()
	elapsed := time.Since(start)

	var want strings.Builder
	for i := 1; i <= lines; i++ {
		fmt.Fprintf(&want, "%010d %s\n", i, pad)
	}

	if out.String() != want.String() {
		t.Fatalf("output differs: got %d bytes, want %d", out.Len(), want.Len())
	}

	mbps := float64(want.Len()) / 1e6 / elapsed.Seconds()
	t.Logf("%d bytes in %v (%.1f MB/s)", want.Len(), elapsed, mbps)
	if mbps < 2 {
		t.Fatalf("job output drained at %.2f MB/s, expected at least 2 MB/s", mbps)
	}
}

// BenchmarkOutputBuffer feeds the output buffer directly, in 4 KB appends,
// with a consumer that only counts. Stage 2 alone.
func BenchmarkOutputBuffer(b *testing.B) {
	n := benchBytes()
	inputs := map[string][]byte{
		"tiny-lines": []byte(strings.ReplaceAll(expectedOutput(benchCases[0], n), "\n", "\r\n")),
		"4k-lines":   []byte(strings.ReplaceAll(expectedOutput(benchCases[1], n), "\n", "\r\n")),
		"binary":     randomBytes(n),
	}

	for _, c := range benchCases {
		input := inputs[c.name]
		b.Run(c.name, func(b *testing.B) {
			b.SetBytes(int64(len(input)))
			b.ReportAllocs()
			var events, received int64

			for i := 0; i < b.N; i++ {
				buffer, _ := shell.NewOutputBuffer(func(s string) {
					atomic.AddInt64(&events, 1)
					atomic.AddInt64(&received, int64(len(s)))
				})

				for data := input; len(data) > 0; {
					k := 4096
					if k > len(data) {
						k = len(data)
					}

					buffer.Append(data[:k])
					data = data[k:]
				}

				if err := buffer.Close(); err != nil {
					b.Fatal(err)
				}
			}

			b.ReportMetric(float64(events)/float64(b.N)/(float64(len(input))/1e6), "events/MB")
		})
	}
}

// BenchmarkOutputBufferTrickle measures how long a short line waits before
// it is handed to the logger (UI streaming latency for slow output).
func BenchmarkOutputBufferTrickle(b *testing.B) {
	var total time.Duration
	for i := 0; i < b.N; i++ {
		got := make(chan struct{}, 1)
		buffer, _ := shell.NewOutputBuffer(func(string) {
			select {
			case got <- struct{}{}:
			default:
			}
		})

		start := time.Now()
		buffer.Append([]byte("step 1 done\r\n"))
		<-got
		total += time.Since(start)
		_ = buffer.Close()
	}

	b.ReportMetric(float64(total.Milliseconds())/float64(b.N), "ms-to-first-event")
}

// BenchmarkPTY runs a real command in the job shell. The consumer only counts:
// stages 1 and 2, what the job itself sees.
func BenchmarkPTY(b *testing.B) {
	if runtime.GOOS == "windows" {
		b.Skip()
	}

	log.SetOutput(io.Discard)
	defer log.SetOutput(os.Stderr)

	n := benchBytes()
	for _, c := range benchCases {
		c := c
		b.Run(c.name, func(b *testing.B) {
			sh := startShell(b)
			b.SetBytes(int64(n))
			b.ReportAllocs()
			var events int64
			mem := startMemorySampler()

			for i := 0; i < b.N; i++ {
				p := sh.NewProcessWithOutput(c.command(n), func(string) { atomic.AddInt64(&events, 1) })
				p.Run()
				if p.ExitCode != 0 {
					b.Fatalf("exit code %d", p.ExitCode)
				}
			}

			mem.finish()
			b.ReportMetric(float64(events)/float64(b.N)/(float64(n)/1e6), "events/MB")
			b.ReportMetric(float64(mem.peakHeap)/1e6, "peak-heap-MB")
		})
	}
}

// BenchmarkEndToEnd runs a real command and pushes its log to a fake log
// server through the HTTP backend, until the server has everything (all stages).
// The /slow-server variants answer every request after 200ms.
func BenchmarkEndToEnd(b *testing.B) {
	if runtime.GOOS == "windows" {
		b.Skip()
	}

	n := benchBytes()
	for _, delay := range []time.Duration{0, 200 * time.Millisecond} {
		for _, c := range benchCases {
			c := c
			name := c.name
			if delay > 0 {
				name += "/slow-server"
			}

			b.Run(name, func(b *testing.B) {
				runEndToEnd(b, c, n, delay)
			})
		}
	}
}

func runEndToEnd(b *testing.B, c benchCase, n int, delay time.Duration) {
	sh := startShell(b)
	b.SetBytes(int64(n))
	b.ReportAllocs()

	// Keep the agent's own logging out of the benchmark output.
	log.SetOutput(io.Discard)
	defer log.SetOutput(os.Stderr)

	var requests, events, crlfSplits int
	var jobTime, totalTime time.Duration
	var missing int
	mem := startMemorySampler()

	for i := 0; i < b.N; i++ {
		var expected io.Reader
		if c.exact {
			expected = newExpectedStream(c, n)
		}

		server := newFakeLoghub(delay, expected)
		backend, err := eventlogger.NewHTTPBackend(eventlogger.HTTPBackendConfig{
			URL:                   server.server.URL,
			Token:                 "token",
			UserAgent:             "bench",
			LinesPerRequest:       eventlogger.MaxLinesPerRequest,
			FlushTimeoutInSeconds: eventlogger.DefaultFlushTimeoutInSeconds,
			RefreshTokenFn:        func() (string, error) { return "token", nil },
		})
		if err != nil {
			b.Fatal(err)
		}

		logger, _ := eventlogger.NewLogger(backend)
		if err := logger.Open(); err != nil {
			b.Fatal(err)
		}

		start := time.Now()
		logger.LogCommandStarted("bench")
		p := sh.NewProcessWithOutput(c.command(n), logger.LogCommandOutput)
		p.Run()
		logger.LogCommandFinished("bench", p.ExitCode, p.StartedAt, p.FinishedAt)
		jobTime += time.Since(start)

		if err := logger.Close(); err != nil {
			b.Fatal(err)
		}

		totalTime += time.Since(start)
		server.server.Close()

		server.mu.Lock()
		requests += server.requests
		crlfSplits += server.crlfSplit
		events += server.events
		if server.gaps > 0 {
			b.Fatalf("start_from gaps: %d", server.gaps)
		}

		if c.exact {
			if server.mismatchAt >= 0 {
				b.Fatalf("uploaded output differs from the job output at byte %d: %s", server.mismatchAt, server.mismatch)
			}

			missing += expectedLength(c, n) - server.received
		}
		server.mu.Unlock()
	}

	mem.finish()
	mb := float64(n) / 1e6
	b.ReportMetric(mb/(jobTime.Seconds()/float64(b.N)), "job-MB/s")
	b.ReportMetric(mb/(totalTime.Seconds()/float64(b.N)), "pushed-MB/s")
	b.ReportMetric(float64(requests)/float64(b.N)/mb, "requests/MB")
	b.ReportMetric(float64(events)/float64(b.N)/mb, "events/MB")
	b.ReportMetric(float64(missing)/float64(b.N)/1e6, "lost-MB")
	b.ReportMetric(float64(crlfSplits)/float64(b.N), "split-crlf")
	b.ReportMetric(float64(mem.peakHeap)/1e6, "peak-heap-MB")
	b.ReportMetric(float64(mem.peakRSS)/1e6, "peak-rss-MB")
}

func randomBytes(n int) []byte {
	data := make([]byte, n)
	x := uint32(2463534242)
	for i := range data {
		x ^= x << 13
		x ^= x >> 17
		x ^= x << 5
		data[i] = byte(x)
	}

	return data
}
