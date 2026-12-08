package shell

import (
	"bytes"
	"math/rand"
	"strings"
	"sync"
	"testing"
	"time"

	assert "github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// collector is a thread-safe consumer: the aggregator calls it from its own goroutine.
type collector struct {
	mu     sync.Mutex
	chunks []string
}

func (c *collector) consume(s string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.chunks = append(c.chunks, s)
}

func (c *collector) output() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string{}, c.chunks...)
}

func (c *collector) joined() string {
	return strings.Join(c.output(), "")
}

func Test__OutputBuffer__RequiresConsumer(t *testing.T) {
	buffer, err := NewOutputBuffer(nil)
	assert.Error(t, err)
	assert.Nil(t, buffer)
}

func Test__OutputBuffer__SimpleAscii(t *testing.T) {
	c := &collector{}
	buffer, _ := NewOutputBuffer(c.consume)

	input := []byte(strings.Repeat("a", 100))
	buffer.Append(input)
	require.NoError(t, buffer.Close())
	assert.Equal(t, string(input), c.joined())
}

func Test__OutputBuffer__ShortOutputIsFlushedAfterMaxDelay(t *testing.T) {
	c := &collector{}
	buffer, _ := NewOutputBuffer(c.consume)

	start := time.Now()
	buffer.Append([]byte("aaa"))

	// Too short for a full chunk, so it waits for the max delay.
	assert.Empty(t, c.output())
	assert.Eventually(t, func() bool { return c.joined() == "aaa" }, time.Second, 5*time.Millisecond)

	// Slow output keeps streaming: it is not held until close.
	elapsed := time.Since(start)
	assert.GreaterOrEqual(t, elapsed, OutputBufferMaxTimeSinceLastAppend)
	assert.Less(t, elapsed, 5*OutputBufferMaxTimeSinceLastAppend)

	require.NoError(t, buffer.Close())
	assert.Equal(t, []string{"aaa"}, c.output())
}

func Test__OutputBuffer__TrickleIsGroupedPerMaxDelay(t *testing.T) {
	c := &collector{}
	buffer, _ := NewOutputBuffer(c.consume)

	// 10 bytes every 10 ms for ~500 ms: grouped in ~5 events, never held until close.
	for i := 0; i < 50; i++ {
		buffer.Append([]byte("0123456789"))
		time.Sleep(10 * time.Millisecond)
	}

	assert.NotEmpty(t, c.output())
	require.NoError(t, buffer.Close())
	assert.Equal(t, strings.Repeat("0123456789", 50), c.joined())
	assert.GreaterOrEqual(t, len(c.output()), 3)
	assert.LessOrEqual(t, len(c.output()), 15)
}

func Test__OutputBuffer__LargeOutputIsCutInMaxChunks(t *testing.T) {
	c := &collector{}
	buffer, _ := NewOutputBuffer(c.consume)

	input := []byte(strings.Repeat("a", OutputBufferMaxChunkSize+50))
	buffer.Append(input)

	// A full chunk goes out right away, without waiting for the max delay.
	assert.Eventually(t, func() bool { return len(c.output()) == 1 }, 50*time.Millisecond, time.Millisecond)

	require.NoError(t, buffer.Close())
	if assert.Len(t, c.output(), 2) {
		assert.Equal(t, string(input[:OutputBufferMaxChunkSize]), c.output()[0])
		assert.Equal(t, string(input[OutputBufferMaxChunkSize:]), c.output()[1])
	}
}

func Test__OutputBuffer__DoesNotSplitCRLFNewlinesAcrossChunks(t *testing.T) {
	c := &collector{}
	buffer, _ := NewOutputBuffer(c.consume)

	input := strings.Repeat("a", OutputBufferMaxChunkSize-1) + "\r\nb"

	buffer.Append([]byte(input))
	require.NoError(t, buffer.Close())

	if assert.Len(t, c.output(), 2) {
		assert.Equal(t, strings.Repeat("a", OutputBufferMaxChunkSize-1), c.output()[0])
		assert.Equal(t, "\nb", c.output()[1])
	}

	assert.Equal(t, strings.ReplaceAll(input, "\r\n", "\n"), c.joined())
}

func Test__OutputBuffer__CRLFIsNormalized(t *testing.T) {
	c := &collector{}
	buffer, _ := NewOutputBuffer(c.consume)

	buffer.Append([]byte("one\r\ntwo\r\nprogress 1%\rprogress 2%\r"))
	require.NoError(t, buffer.Close())

	// Lone carriage returns (progress bars) are kept as is.
	assert.Equal(t, "one\ntwo\nprogress 1%\rprogress 2%\r", c.joined())
}

func Test__OutputBuffer__UTF8_Sequence__Simple(t *testing.T) {
	c := &collector{}
	buffer, _ := NewOutputBuffer(c.consume)

	input := []byte{}
	for len(input) <= OutputBufferMaxChunkSize {
		input = append(input, []byte("特")...)
	}

	buffer.Append(input)
	require.NoError(t, buffer.Close())
	assert.Equal(t, string(input), c.joined())

	// Every chunk is valid UTF-8: the 64 KB cut does not split a character.
	for _, chunk := range c.output() {
		assert.True(t, utf8ValidString(chunk))
	}
}

func Test__OutputBuffer__UTF8_Sequence__Short(t *testing.T) {
	c := &collector{}
	buffer, _ := NewOutputBuffer(c.consume)

	input := []byte("特特特")
	buffer.Append(input)
	require.NoError(t, buffer.Close())
	assert.Equal(t, string(input), c.joined())
}

func Test__OutputBuffer__InvalidUTF8_Sequence(t *testing.T) {
	c := &collector{}
	buffer, _ := NewOutputBuffer(c.consume)

	input := []byte{}
	for len(input) <= 100 {
		input = append(input, []byte("\xF4\xBF\xBF\xBF")...)
	}

	buffer.Append(input)

	// Invalid bytes are not held back as if they were an incomplete sequence.
	assert.Eventually(t, func() bool { return c.joined() == string(input) }, time.Second, 5*time.Millisecond)
	require.NoError(t, buffer.Close())
	assert.Equal(t, string(input), c.joined())
}

func Test__OutputBuffer__IncompleteUTF8TailWaitsForTheRestOfTheSequence(t *testing.T) {
	c := &collector{}
	buffer, _ := NewOutputBuffer(c.consume)

	kanji := []byte("特")
	buffer.Append([]byte("abc"))
	buffer.Append(kanji[:1])

	// After the max delay, only the complete part is emitted.
	assert.Eventually(t, func() bool { return c.joined() == "abc" }, time.Second, 5*time.Millisecond)
	time.Sleep(2 * OutputBufferMaxTimeSinceLastAppend)
	assert.Equal(t, "abc", c.joined())

	// The rest of the sequence arrives: the character is emitted whole.
	buffer.Append(kanji[1:])
	assert.Eventually(t, func() bool { return c.joined() == "abc特" }, time.Second, 5*time.Millisecond)

	require.NoError(t, buffer.Close())
	assert.Equal(t, []string{"abc", "特"}, c.output())
}

func Test__OutputBuffer__IncompleteUTF8TailIsFlushedOnClose(t *testing.T) {
	c := &collector{}
	buffer, _ := NewOutputBuffer(c.consume)

	input := append([]byte(strings.Repeat("特", 33)), []byte("特")[0])
	buffer.Append(input)
	require.NoError(t, buffer.Close())
	assert.Equal(t, string(input), c.joined())
}

func Test__OutputBuffer__CloseWithPendingDataFlushesEverything(t *testing.T) {
	c := &collector{}
	buffer, _ := NewOutputBuffer(c.consume)

	input := strings.Repeat("x", 3*OutputBufferMaxChunkSize+17)
	buffer.Append([]byte(input))

	// Close right away, before the max delay: nothing may be lost.
	require.NoError(t, buffer.Close())
	assert.Equal(t, input, c.joined())
}

func Test__OutputBuffer__CloseIsIdempotentAndAppendAfterCloseIsDropped(t *testing.T) {
	c := &collector{}
	buffer, _ := NewOutputBuffer(c.consume)

	buffer.Append([]byte("a"))
	require.NoError(t, buffer.Close())
	require.NoError(t, buffer.Close())
	buffer.Append([]byte("b"))
	assert.Equal(t, "a", c.joined())
}

// Byte-for-byte equality for random input cut at random places,
// with multi-byte characters, \r\n pairs and lone \r.
func Test__OutputBuffer__RandomSplitsKeepOutputIdentical(t *testing.T) {
	pieces := []string{"a", "bc", "特", "é", "😀", "\r\n", "\r", "\n", "\t", "\x1b[0m"}
	rng := rand.New(rand.NewSource(42))

	for round := 0; round < 20; round++ {
		var input bytes.Buffer
		for input.Len() < 300*1024 {
			input.WriteString(pieces[rng.Intn(len(pieces))])
		}

		c := &collector{}
		// Size cuts only (the max delay never fires), so every cut is
		// decided by the UTF-8 and \r\n rules under test.
		buffer, _ := newOutputBuffer(c.consume, time.Minute, time.Hour, 4+rng.Intn(4096))

		data := input.Bytes()
		for len(data) > 0 {
			n := 1 + rng.Intn(8192)
			if n > len(data) {
				n = len(data)
			}

			buffer.Append(data[:n])
			data = data[n:]
		}

		require.NoError(t, buffer.Close())

		got := c.joined()
		want := strings.ReplaceAll(input.String(), "\r\n", "\n")
		if got != want {
			i := firstDifference(got, want)
			t.Fatalf("round %d: output differs at byte %d of %d: got %q, want %q",
				round, i, len(want), excerpt(got, i), excerpt(want, i))
		}

		for _, chunk := range c.output() {
			assert.LessOrEqual(t, len(chunk), 4100)
			assert.True(t, utf8ValidString(chunk), "round %d: chunk splits a UTF-8 sequence", round)
		}
	}
}

// The aggregator must not hold the reader: Append returns
// right away while the queue has room, whatever the consumer does.
func Test__OutputBuffer__AppendIsNotBlockedByTheMaxDelayWait(t *testing.T) {
	c := &collector{}
	buffer, _ := NewOutputBuffer(c.consume)

	durations := []time.Duration{}
	for i := 0; i < 11; i++ {
		start := time.Now()
		buffer.Append([]byte("x"))
		durations = append(durations, time.Since(start))
		time.Sleep(time.Millisecond)
	}

	require.NoError(t, buffer.Close())

	// median, not max: a loaded runner can deschedule any single call
	sorted := append([]time.Duration{}, durations...)
	for i := range sorted {
		for j := i + 1; j < len(sorted); j++ {
			if sorted[j] < sorted[i] {
				sorted[i], sorted[j] = sorted[j], sorted[i]
			}
		}
	}

	assert.Less(t, sorted[len(sorted)/2], 5*time.Millisecond)
}

// Back-pressure: with a stuck consumer, Append blocks once the queue
// is full instead of buffering without limit.
func Test__OutputBuffer__AppendBlocksWhenTheQueueIsFull(t *testing.T) {
	release := make(chan struct{})
	c := &collector{}
	buffer, _ := newOutputBuffer(func(s string) {
		<-release
		c.consume(s)
	}, time.Minute, time.Millisecond, 1024)

	chunk := []byte(strings.Repeat("y", 1024))
	appended := make(chan int, 1000)
	go func() {
		for i := 0; i < 100; i++ {
			buffer.Append(chunk)
			appended <- i
		}
		close(appended)
	}()

	time.Sleep(100 * time.Millisecond)

	// queue + the chunk the aggregator holds + the one it is emitting
	assert.LessOrEqual(t, len(appended), OutputBufferQueueSize+2)

	close(release)
	for range appended {
	}

	require.NoError(t, buffer.Close())
	assert.Equal(t, strings.Repeat("y", 100*1024), c.joined())
}

func Test__OutputBuffer__DoesNotWaitForeverForOutputToBeFlushed(t *testing.T) {
	flushTimeout := 100 * time.Millisecond

	// A consumer slower than the flush timeout makes Close() give up.
	buffer, _ := NewOutputBufferWithFlushTimeout(func(s string) {
		time.Sleep(3 * flushTimeout)
	}, flushTimeout)

	buffer.Append([]byte(strings.Repeat("a", 1000)))

	start := time.Now()
	err := buffer.Close()
	assert.ErrorContains(t, err, "context deadline exceeded")
	assert.Less(t, time.Since(start), 2*time.Second)
}

func firstDifference(a, b string) int {
	i := 0
	for i < len(a) && i < len(b) && a[i] == b[i] {
		i++
	}

	return i
}

func excerpt(s string, i int) string {
	start, end := i-20, i+20
	if start < 0 {
		start = 0
	}

	if end > len(s) {
		end = len(s)
	}

	return s[start:end]
}

func utf8ValidString(s string) bool {
	return strings.ToValidUTF8(s, "�") == s
}

func Test__OutputBuffer__TinyChunksNeverStallOnClose(t *testing.T) {
	c := &collector{}
	buffer, _ := newOutputBuffer(c.consume, time.Minute, time.Hour, 1)

	buffer.Append([]byte("\r\n特"))
	require.NoError(t, buffer.Close())
	assert.Equal(t, "\r\n特", c.joined())
}

func Test__OutputBuffer__FullChunkEndingInCRWaitsForTheLineFeed(t *testing.T) {
	c := &collector{}
	buffer, _ := newOutputBuffer(c.consume, time.Minute, time.Hour, 8)

	// exactly one full chunk, ending in \r: the \n comes in the next append
	buffer.Append([]byte("abcdefg\r"))
	buffer.Append([]byte("\nhij"))
	require.NoError(t, buffer.Close())

	assert.Equal(t, []string{"abcdefg", "\nhij"}, c.output())
}

func Test__OutputBuffer__TrailingCRIsFlushedByTheTimer(t *testing.T) {
	c := &collector{}
	buffer, _ := NewOutputBuffer(c.consume)

	// a progress bar redraw: nothing follows the \r for a while
	buffer.Append([]byte("progress 50%\r"))
	assert.Eventually(t, func() bool { return c.joined() == "progress 50%\r" }, time.Second, 5*time.Millisecond)
	require.NoError(t, buffer.Close())
}

// The max delay can fire while output streams in. It must not split a \r\n
// that straddles two reads, or the UI gets a stray \r.
func Test__OutputBuffer__TimedFlushDoesNotSplitCRLFAcrossReads(t *testing.T) {
	c := &collector{}
	buffer, _ := newOutputBuffer(c.consume, time.Minute, 20*time.Millisecond, OutputBufferMaxChunkSize)

	// The \n comes 5ms after its \r, the max delay fires every 20ms in between.
	for i := 0; i < 40; i++ {
		buffer.Append([]byte("line\r"))
		time.Sleep(5 * time.Millisecond)
		buffer.Append([]byte("\n"))
	}

	require.NoError(t, buffer.Close())
	assert.Equal(t, strings.Repeat("line\n", 40), c.joined())
	assert.Greater(t, len(c.output()), 2)
}
