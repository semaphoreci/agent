package eventlogger

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"

	testsupport "github.com/semaphoreci/agent/test/support"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// positionalLogServer stores events by position, like the log API: a batch
// replaces everything from its start_from on. readsGzip(n) says whether
// request n is answered by a server that reads gzip bodies; one that does not
// stores the body as it is, like a server from before compression.
type positionalLogServer struct {
	mu        sync.Mutex
	events    []string
	encodings []string
	readsGzip func(request int) bool
	answer    func(request int, compressed bool) int
	server    *httptest.Server
}

func newPositionalLogServer(t *testing.T, readsGzip func(int) bool) *positionalLogServer {
	s := &positionalLogServer{readsGzip: readsGzip}
	s.server = httptest.NewServer(http.HandlerFunc(s.handle))
	t.Cleanup(s.server.Close)
	return s
}

func (s *positionalLogServer) handle(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()

	request := len(s.encodings)
	encoding := r.Header.Get("Content-Encoding")
	s.encodings = append(s.encodings, encoding)

	body, err := io.ReadAll(r.Body)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	if s.readsGzip(request) {
		w.Header().Set("Accept-Encoding", "gzip")
		if encoding == "gzip" {
			reader, err := gzip.NewReader(bytes.NewReader(body))
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}

			body, err = io.ReadAll(reader)
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
		}
	}

	if s.answer != nil {
		if code := s.answer(request, encoding == "gzip"); code != http.StatusOK {
			w.WriteHeader(code)
			return
		}
	}

	startFrom, err := strconv.Atoi(r.URL.Query().Get("start_from"))
	if err != nil || startFrom > len(s.events) {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	s.events = append(s.events[:startFrom], testsupport.FilterEmpty(strings.Split(string(body), "\n"))...)
	w.WriteHeader(http.StatusOK)
}

func (s *positionalLogServer) snapshot() ([]string, []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string{}, s.events...), append([]string{}, s.encodings...)
}

// pushThroughBackend pushes a job's log in batches of at most two events and
// returns what the server ended up storing, simplified, and the request
// encodings. The number of requests varies: a batch can go out partial.
func pushThroughBackend(t *testing.T, s *positionalLogServer) ([]string, []string) {
	httpBackend, err := NewHTTPBackend(HTTPBackendConfig{
		URL:                   s.server.URL,
		Token:                 "token",
		RefreshTokenFn:        func() (string, error) { return "", nil },
		LinesPerRequest:       2,
		FlushTimeoutInSeconds: DefaultFlushTimeoutInSeconds,
		UserAgent:             fmt.Sprintf("SemaphoreAgent/%s", testsupport.AgentVersionExpected),
	})

	require.NoError(t, err)
	require.NoError(t, httpBackend.Open())
	generateLogEventsWithOutputGenerator(t, 6, httpBackend, sequence())
	require.NoError(t, httpBackend.Close())

	events, encodings := s.snapshot()
	objects, err := TransformToObjects(events)
	require.NoError(t, err, "the server stored events that are not JSON")

	simplified, err := SimplifyLogEvents(objects, SimplifyOptions{IncludeOutput: true})
	require.NoError(t, err)
	return simplified, encodings
}

var expectedSequenceLog = []string{
	"job_started",
	"directive: echo hello",
	"1\n", "2\n", "3\n", "4\n", "5\n", "6\n",
	"Exit Code: 0",
	"job_finished: passed",
}

func Test__RequestsAreGzippedOnceTheServerSaysItReadsGzip(t *testing.T) {
	s := newPositionalLogServer(t, func(int) bool { return true })

	events, encodings := pushThroughBackend(t, s)

	assert.Equal(t, expectedSequenceLog, events)
	assertEncodings(t, encodings, "", "gzip")
}

func Test__RequestsStayPlainWhenTheServerDoesNotReadGzip(t *testing.T) {
	s := newPositionalLogServer(t, func(int) bool { return false })

	events, encodings := pushThroughBackend(t, s)

	assert.Equal(t, expectedSequenceLog, events)
	assertEncodings(t, encodings, "", "")
}

// The first answer comes from a server that reads gzip, the rest from one
// that does not: it accepts the compressed batch but stores it undecoded.
func Test__CompressedBatchStoredUndecodedIsReplacedAndCompressionStops(t *testing.T) {
	s := newPositionalLogServer(t, func(request int) bool { return request == 0 })

	events, encodings := pushThroughBackend(t, s)

	assert.Equal(t, expectedSequenceLog, events)
	assertEncodings(t, encodings, "", "gzip", "")
}

func Test__CompressedBatchRejectedByAClientErrorIsSentPlain(t *testing.T) {
	for _, code := range []int{http.StatusBadRequest, http.StatusForbidden, http.StatusRequestEntityTooLarge, http.StatusUnsupportedMediaType} {
		t.Run(strconv.Itoa(code), func(t *testing.T) {
			s := newPositionalLogServer(t, func(int) bool { return true })
			s.answer = func(_ int, compressed bool) int {
				if compressed {
					return code
				}

				return http.StatusOK
			}

			events, encodings := pushThroughBackend(t, s)

			assert.Equal(t, expectedSequenceLog, events)
			assertEncodings(t, encodings, "", "gzip", "")
		})
	}
}

func Test__CompressedBatchIsRetriedCompressedAfterAServerError(t *testing.T) {
	s := newPositionalLogServer(t, func(int) bool { return true })
	s.answer = func(request int, _ bool) int {
		if request == 1 {
			return http.StatusServiceUnavailable
		}

		return http.StatusOK
	}

	events, encodings := pushThroughBackend(t, s)

	assert.Equal(t, expectedSequenceLog, events)
	// Request 1 got the server error; its retry and everything after stays compressed.
	require.Greater(t, len(encodings), 2)
	assertEncodings(t, encodings, "", "gzip")
}

func Test__NoMoreSpaceForACompressedBatchStopsWithoutAPlainResend(t *testing.T) {
	s := newPositionalLogServer(t, func(int) bool { return true })
	s.answer = func(request int, _ bool) int {
		if request >= 1 {
			return http.StatusUnprocessableEntity
		}

		return http.StatusOK
	}

	httpBackend, err := NewHTTPBackend(HTTPBackendConfig{
		URL:                   s.server.URL,
		Token:                 "token",
		RefreshTokenFn:        func() (string, error) { return "", nil },
		LinesPerRequest:       2,
		FlushTimeoutInSeconds: DefaultFlushTimeoutInSeconds,
		UserAgent:             fmt.Sprintf("SemaphoreAgent/%s", testsupport.AgentVersionExpected),
	})

	require.NoError(t, err)
	require.NoError(t, httpBackend.Open())
	generateLogEventsWithOutputGenerator(t, 6, httpBackend, sequence())

	trimmed := false
	require.NoError(t, httpBackend.CloseWithOptions(CloseOptions{OnClose: func(b bool) { trimmed = b }}))

	_, encodings := s.snapshot()
	assert.Equal(t, []string{"", "gzip"}, encodings)
	assert.True(t, trimmed)
}

// assertEncodings checks the leading encodings, then that every later
// request used the last one given.
func assertEncodings(t *testing.T, encodings []string, leading ...string) {
	t.Helper()

	require.Greater(t, len(encodings), len(leading)-1, "too few requests: %v", encodings)
	assert.Equal(t, leading, encodings[:len(leading)], "encodings: %v", encodings)
	for i, encoding := range encodings[len(leading):] {
		assert.Equal(t, leading[len(leading)-1], encoding, "request %d of %v", len(leading)+i, encodings)
	}
}
