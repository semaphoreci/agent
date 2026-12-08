package shell

import (
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	log "github.com/sirupsen/logrus"
)

//
// Command output flows through two stages:
//
//   1. The reader (Process.scan) reads up to 64 KB at a time from the TTY and
//      hands a copy of the bytes to Append(). Append() sends them on a bounded
//      channel. When the channel is full, Append() blocks, which stops the
//      reader, which makes the job's own write() block on the TTY. That is the
//      back-pressure: memory stays bounded and no output is dropped.
//
//   2. The aggregator goroutine owns its buffer (no locks) and emits an output
//      event to the consumer when either:
//
//      - 64 KB are buffered, or
//      - the oldest buffered byte has waited 100 milliseconds,
//
//      without ever cutting a UTF-8 sequence or a \r\n pair in half. Cutting a
//      UTF-8 sequence in half leads to broken characters in the UI.
//

const OutputBufferMaxTimeSinceLastAppend = 100 * time.Millisecond
const OutputBufferMaxChunkSize = 64 * 1024
const OutputBufferQueueSize = 16

type OutputBuffer struct {
	Consumer     func(string)
	input        chan []byte
	done         chan struct{}
	closed       bool
	flushTimeout time.Duration
	maxDelay     time.Duration
	maxChunkSize int
}

func NewOutputBuffer(consumer func(string)) (*OutputBuffer, error) {
	return NewOutputBufferWithFlushTimeout(consumer, time.Minute)
}

func NewOutputBufferWithFlushTimeout(consumer func(string), flushTimeout time.Duration) (*OutputBuffer, error) {
	return newOutputBuffer(consumer, flushTimeout, OutputBufferMaxTimeSinceLastAppend, OutputBufferMaxChunkSize)
}

func newOutputBuffer(consumer func(string), flushTimeout, maxDelay time.Duration, maxChunkSize int) (*OutputBuffer, error) {
	if consumer == nil {
		return nil, fmt.Errorf("output buffer requires a consumer")
	}

	b := &OutputBuffer{
		Consumer:     consumer,
		input:        make(chan []byte, OutputBufferQueueSize),
		done:         make(chan struct{}),
		flushTimeout: flushTimeout,
		maxDelay:     maxDelay,
		maxChunkSize: maxChunkSize,
	}

	go b.aggregate()

	return b, nil
}

// Append queues a copy of the bytes for the aggregator.
// It blocks while the queue is full. Append and Close
// must be called from the same goroutine (the reader).
func (b *OutputBuffer) Append(bytes []byte) {
	if b.closed {
		log.Errorf("Output buffer already closed - dropping %d bytes", len(bytes))
		return
	}

	if len(bytes) == 0 {
		return
	}

	data := make([]byte, len(bytes))
	copy(data, bytes)
	b.input <- data
}

// Close tells the aggregator no more bytes are coming and waits
// until everything buffered was handed to the consumer.
// If that takes longer than the flush timeout, Close returns an error but the
// aggregator keeps going, so the consumer may still be called after Close
// returned (for example, against a logger that is already closed).
func (b *OutputBuffer) Close() error {
	if !b.closed {
		b.closed = true
		close(b.input)
	}

	log.Debugf("Waiting for buffer to be completely flushed...")

	timer := time.NewTimer(b.flushTimeout)
	defer timer.Stop()

	select {
	case <-b.done:
		return nil
	case <-timer.C:
		return fmt.Errorf("output not fully flushed after %v", b.flushTimeout)
	}
}

// How much of the buffer an emit may hand over.
type emitMode int

const (
	// Size trigger: full chunks only, the rest can still grow.
	emitFullChunks emitMode = iota
	// Max delay reached: everything, but a trailing \r waits one more delay
	// for its \n, which is most likely in the next read.
	emitWaited
	// Max delay reached twice for a lone trailing \r (a progress bar redraw): everything.
	emitAll
	// Closed: everything, including an incomplete UTF-8 sequence.
	emitFinal
)

func (b *OutputBuffer) aggregate() {
	defer close(b.done)

	var buffer []byte
	var timer *time.Timer
	var timerC <-chan time.Time
	heldCR := false

	startTimer := func() {
		timer = time.NewTimer(b.maxDelay)
		timerC = timer.C
	}

	for {
		select {
		case data, ok := <-b.input:
			if !ok {
				if timer != nil {
					timer.Stop()
				}

				b.emit(&buffer, emitFinal)
				log.Debugf("The output buffer was closed - stopping")
				return
			}

			buffer = append(buffer, data...)
			heldCR = false

			// Emit full chunks right away. The rest waits for the timer.
			if len(buffer) >= b.maxChunkSize {
				b.emit(&buffer, emitFullChunks)
			}

			// Start the clock for the oldest byte still waiting.
			if len(buffer) > 0 && timerC == nil {
				startTimer()
			}

			if len(buffer) == 0 && timerC != nil {
				timer.Stop()
				timerC = nil
			}

		case <-timerC:
			timerC = nil
			if heldCR {
				heldCR = false
				b.emit(&buffer, emitAll)
				continue
			}

			b.emit(&buffer, emitWaited)

			// A trailing \r was held back: give its \n one more delay to arrive.
			if len(buffer) > 0 && buffer[len(buffer)-1] == '\r' {
				heldCR = true
				startTimer()
			}

			// Anything else left is an incomplete UTF-8 sequence. It is not timed again:
			// it goes out with the next bytes that arrive, or on close.
		}
	}
}

// emit hands what the mode allows to the consumer, in chunks of at most
// maxChunkSize bytes. Except on close, an incomplete UTF-8 sequence at the
// end of the buffer is kept for later.
func (b *OutputBuffer) emit(buffer *[]byte, mode emitMode) {
	for len(*buffer) > 0 {
		if mode == emitFullChunks && len(*buffer) < b.maxChunkSize {
			break
		}

		cut := b.cutLength(*buffer, mode)
		if cut <= 0 {
			break
		}

		// Make sure we normalize newline sequences, and flush the output to the consumer.
		output := strings.ReplaceAll(string((*buffer)[:cut]), "\r\n", "\n")
		*buffer = (*buffer)[cut:]
		b.Consumer(output)
	}

	// Release the backing array once it is drained, so a past burst does not pin memory.
	if len(*buffer) == 0 {
		*buffer = nil
	}
}

func (b *OutputBuffer) cutLength(buffer []byte, mode emitMode) int {
	final := mode == emitFinal
	cut := len(buffer)
	if cut > b.maxChunkSize {
		cut = b.maxChunkSize
	}

	// The last chunk on close takes everything, even an incomplete UTF-8 sequence:
	// no more bytes are coming to complete it.
	if final && cut == len(buffer) {
		return cut
	}

	maxCut := cut
	cut -= incompleteUTF8Suffix(buffer[:cut])

	// Avoid splitting \r\n newlines across chunks by keeping the carriage return
	// for the next chunk when the following byte is a line feed.
	// A trailing carriage return waits too, unless it already waited:
	// its line feed is most likely in the next read.
	if cut > 0 && buffer[cut-1] == '\r' && ((cut < len(buffer) && buffer[cut] == '\n') || (cut == len(buffer) && mode != emitAll)) {
		cut--
	}

	// On close, never stall: if the rules leave nothing to cut, cut anyway.
	if final && cut <= 0 {
		return maxCut
	}

	return cut
}

// incompleteUTF8Suffix returns how many bytes at the end of data are the
// start of a UTF-8 sequence that is not complete yet. Invalid bytes are not
// held back: only a valid prefix of a multi-byte sequence is.
func incompleteUTF8Suffix(data []byte) int {
	for i := 1; i < utf8.UTFMax && i <= len(data); i++ {
		start := len(data) - i
		if !utf8.RuneStart(data[start]) {
			continue
		}

		if utf8.FullRune(data[start:]) {
			return 0
		}

		return i
	}

	return 0
}
