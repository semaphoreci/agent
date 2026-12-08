package eventlogger

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	testsupport "github.com/semaphoreci/agent/test/support"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func Test__ArgumentsMustBeValid(t *testing.T) {
	t.Run("linesPerRequest cannot be unspecified or 0", func(t *testing.T) {
		backend, err := NewHTTPBackend(HTTPBackendConfig{
			URL:            "whatever",
			Token:          "token",
			RefreshTokenFn: func() (string, error) { return "", nil },
		})

		assert.Nil(t, backend)
		assert.ErrorContains(t, err, "must be between 1 and 2000")
	})

	t.Run("linesPerRequest cannot be negative", func(t *testing.T) {
		backend, err := NewHTTPBackend(HTTPBackendConfig{
			URL:             "whatever",
			Token:           "token",
			RefreshTokenFn:  func() (string, error) { return "", nil },
			LinesPerRequest: -1,
		})

		assert.Nil(t, backend)
		assert.ErrorContains(t, err, "must be between 1 and 2000")
	})

	t.Run("linesPerRequest cannot be above the maximum allowed", func(t *testing.T) {
		backend, err := NewHTTPBackend(HTTPBackendConfig{
			URL:             "whatever",
			Token:           "token",
			RefreshTokenFn:  func() (string, error) { return "", nil },
			LinesPerRequest: 10000,
		})

		assert.Nil(t, backend)
		assert.ErrorContains(t, err, "must be between 1 and 2000")
	})

	t.Run("FlushTimeoutInSeconds cannot be unspecified or 0", func(t *testing.T) {
		backend, err := NewHTTPBackend(HTTPBackendConfig{
			URL:             "whatever",
			Token:           "token",
			LinesPerRequest: MaxLinesPerRequest,
			RefreshTokenFn:  func() (string, error) { return "", nil },
		})

		assert.Nil(t, backend)
		assert.ErrorContains(t, err, "must be between 1 and 900")
	})

	t.Run("FlushTimeoutInSeconds cannot be negative", func(t *testing.T) {
		backend, err := NewHTTPBackend(HTTPBackendConfig{
			URL:                   "whatever",
			Token:                 "token",
			LinesPerRequest:       MaxLinesPerRequest,
			FlushTimeoutInSeconds: -1,
			RefreshTokenFn:        func() (string, error) { return "", nil },
		})

		assert.Nil(t, backend)
		assert.ErrorContains(t, err, "must be between 1 and 900")
	})

	t.Run("FlushTimeoutInSeconds cannot be above the maximum allowed", func(t *testing.T) {
		backend, err := NewHTTPBackend(HTTPBackendConfig{
			URL:                   "whatever",
			Token:                 "token",
			RefreshTokenFn:        func() (string, error) { return "", nil },
			LinesPerRequest:       MaxLinesPerRequest,
			FlushTimeoutInSeconds: 1000000,
		})

		assert.Nil(t, backend)
		assert.ErrorContains(t, err, "must be between 1 and 900")
	})
}

func Test__LogsArePushedToHTTPEndpoint(t *testing.T) {
	mockServer := testsupport.NewLoghubMockServer()
	mockServer.Init()

	httpBackend, err := NewHTTPBackend(HTTPBackendConfig{
		URL:                   mockServer.URL(),
		Token:                 "token",
		RefreshTokenFn:        func() (string, error) { return "", nil },
		LinesPerRequest:       20,
		FlushTimeoutInSeconds: DefaultFlushTimeoutInSeconds,
		UserAgent:             fmt.Sprintf("SemaphoreAgent/%s", testsupport.AgentVersionExpected),
	})

	assert.Nil(t, err)
	assert.Nil(t, httpBackend.Open())

	generateLogEvents(t, 1, httpBackend)

	err = httpBackend.Close()
	assert.Nil(t, err)

	eventObjects, err := TransformToObjects(mockServer.GetLogs())
	assert.Nil(t, err)

	simplifiedEvents, err := SimplifyLogEvents(eventObjects, SimplifyOptions{IncludeOutput: true})
	assert.Nil(t, err)

	assert.Equal(t, []string{
		"job_started",

		"directive: echo hello",
		"hello\n",
		"Exit Code: 0",

		"job_finished: passed",
	}, simplifiedEvents)

	mockServer.Close()
}

func Test__RequestsAreCappedAtLinesPerRequest(t *testing.T) {
	mockServer := testsupport.NewLoghubMockServer()
	mockServer.Init()

	httpBackend, err := NewHTTPBackend(HTTPBackendConfig{
		URL:                   mockServer.URL(),
		Token:                 "token",
		RefreshTokenFn:        func() (string, error) { return "", nil },
		LinesPerRequest:       2,
		FlushTimeoutInSeconds: DefaultFlushTimeoutInSeconds,
		UserAgent:             fmt.Sprintf("SemaphoreAgent/%s", testsupport.AgentVersionExpected),
	})

	assert.Nil(t, err)
	assert.Nil(t, httpBackend.Open())

	generateLogEvents(t, 10, httpBackend)
	_ = httpBackend.Close()

	// assert no more than 2 events were sent per batch
	for _, batchSize := range mockServer.GetBatchSizesUsed() {
		assert.LessOrEqual(t, batchSize, 2)
	}

	eventObjects, err := TransformToObjects(mockServer.GetLogs())
	assert.Nil(t, err)

	simplifiedEvents, err := SimplifyLogEvents(eventObjects, SimplifyOptions{IncludeOutput: true})
	assert.Nil(t, err)

	assert.Equal(t, []string{
		"job_started",

		"directive: echo hello",
		"hello\n",
		"hello\n",
		"hello\n",
		"hello\n",
		"hello\n",
		"hello\n",
		"hello\n",
		"hello\n",
		"hello\n",
		"hello\n",
		"Exit Code: 0",

		"job_finished: passed",
	}, simplifiedEvents)

	mockServer.Close()
}

func Test__FlushingGivesUpWhenTheServerMakesNoProgress(t *testing.T) {
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// a server that never answers
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer server.Close()
	defer close(release)

	httpBackend, err := NewHTTPBackend(HTTPBackendConfig{
		URL:                   server.URL,
		Token:                 "token",
		RefreshTokenFn:        func() (string, error) { return "", nil },
		LinesPerRequest:       2,
		FlushTimeoutInSeconds: 1,
	})

	require.NoError(t, err)
	require.NoError(t, httpBackend.Open())
	generateLogEvents(t, 10, httpBackend)

	start := time.Now()
	require.NoError(t, httpBackend.Close())

	// gives up after ~1s without progress, instead of the 30s HTTP timeout or forever
	assert.Less(t, time.Since(start), 5*time.Second)
	assert.Equal(t, int64(0), httpBackend.pushed.Load())
}

func Test__FlushingKeepsGoingWhileTheServerMakesProgress(t *testing.T) {
	mockServer := testsupport.NewLoghubMockServer()
	mockServer.Init()
	defer mockServer.Close()

	// Each request takes 200ms, and with 2 events per request the drain
	// takes ~2s, longer than the 1s flush timeout. It still finishes,
	// because the timeout only counts time without progress.
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(200 * time.Millisecond)
		mockServer.Server.Config.Handler.ServeHTTP(w, r)
	}))
	defer slow.Close()

	httpBackend, err := NewHTTPBackend(HTTPBackendConfig{
		URL:                   slow.URL,
		Token:                 "token",
		RefreshTokenFn:        func() (string, error) { return "", nil },
		LinesPerRequest:       2,
		FlushTimeoutInSeconds: 1,
		UserAgent:             fmt.Sprintf("SemaphoreAgent/%s", testsupport.AgentVersionExpected),
	})

	require.NoError(t, err)
	require.NoError(t, httpBackend.Open())
	generateLogEvents(t, 16, httpBackend)
	require.NoError(t, httpBackend.Close())

	eventObjects, err := TransformToObjects(mockServer.GetLogs())
	require.NoError(t, err)
	simplifiedEvents, err := SimplifyLogEvents(eventObjects, SimplifyOptions{IncludeOutput: true})
	require.NoError(t, err)
	assert.Len(t, simplifiedEvents, 20)
	assert.Contains(t, simplifiedEvents, "job_finished: passed")
}

func Test__FlushingStopsAtTheHardCapEvenWithProgress(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(100 * time.Millisecond)
		w.WriteHeader(200)
	}))
	defer server.Close()

	httpBackend, err := newHTTPBackend(HTTPBackendConfig{
		URL:                   server.URL,
		Token:                 "token",
		RefreshTokenFn:        func() (string, error) { return "", nil },
		LinesPerRequest:       1,
		FlushTimeoutInSeconds: 60,
	})

	require.NoError(t, err)
	httpBackend.maxFlushDuration = time.Second
	httpBackend.start()
	require.NoError(t, httpBackend.Open())
	generateLogEvents(t, 1000, httpBackend)

	start := time.Now()
	require.NoError(t, httpBackend.Close())
	assert.Less(t, time.Since(start), 5*time.Second)

	pushed := httpBackend.pushed.Load()
	assert.Greater(t, pushed, int64(0))
	assert.Less(t, pushed, int64(1004))
}

func Test__BatchesAreCappedByBytes(t *testing.T) {
	mockServer := testsupport.NewLoghubMockServer()
	mockServer.Init()
	defer mockServer.Close()

	var mu sync.Mutex
	bodySizes := []int{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodySizes = append(bodySizes, len(body))
		mu.Unlock()
		r.Body = io.NopCloser(bytes.NewReader(body))
		mockServer.Server.Config.Handler.ServeHTTP(w, r)
	}))
	defer server.Close()

	httpBackend, err := newHTTPBackend(HTTPBackendConfig{
		URL:                   server.URL,
		Token:                 "token",
		RefreshTokenFn:        func() (string, error) { return "", nil },
		LinesPerRequest:       MaxLinesPerRequest,
		FlushTimeoutInSeconds: DefaultFlushTimeoutInSeconds,
		UserAgent:             fmt.Sprintf("SemaphoreAgent/%s", testsupport.AgentVersionExpected),
	})

	require.NoError(t, err)
	httpBackend.maxBytesPerRequest = 10 * 1024
	httpBackend.start()
	require.NoError(t, httpBackend.Open())

	line := strings.Repeat("x", 1000)
	generateLogEventsWithOutputGenerator(t, 100, httpBackend, func() string { return line })
	require.NoError(t, httpBackend.Close())

	// ~100 KB of events with a 10 KB cap: split in 10+ requests, none above the cap
	mu.Lock()
	defer mu.Unlock()
	assert.GreaterOrEqual(t, len(bodySizes), 10)
	for _, size := range bodySizes {
		assert.LessOrEqual(t, size, 10*1024)
	}

	assert.Len(t, mockServer.GetLogs(), 104)
}

func Test__AnEventLargerThanTheByteCapIsSentAlone(t *testing.T) {
	mockServer := testsupport.NewLoghubMockServer()
	mockServer.Init()
	defer mockServer.Close()

	httpBackend, err := newHTTPBackend(HTTPBackendConfig{
		URL:                   mockServer.URL(),
		Token:                 "token",
		RefreshTokenFn:        func() (string, error) { return "", nil },
		LinesPerRequest:       MaxLinesPerRequest,
		FlushTimeoutInSeconds: DefaultFlushTimeoutInSeconds,
		UserAgent:             fmt.Sprintf("SemaphoreAgent/%s", testsupport.AgentVersionExpected),
	})

	require.NoError(t, err)
	httpBackend.maxBytesPerRequest = 1024
	httpBackend.start()
	require.NoError(t, httpBackend.Open())

	line := strings.Repeat("x", 4096)
	generateLogEventsWithOutputGenerator(t, 3, httpBackend, func() string { return line })
	require.NoError(t, httpBackend.Close())

	assert.Len(t, mockServer.GetLogs(), 7)
	assert.Contains(t, mockServer.GetBatchSizesUsed(), 1)
}

func Test__FullBatchesAreSentWithoutWaiting(t *testing.T) {
	mockServer := testsupport.NewLoghubMockServer()
	mockServer.Init()
	defer mockServer.Close()

	httpBackend, err := NewHTTPBackend(HTTPBackendConfig{
		URL:                   mockServer.URL(),
		Token:                 "token",
		RefreshTokenFn:        func() (string, error) { return "", nil },
		LinesPerRequest:       2,
		FlushTimeoutInSeconds: DefaultFlushTimeoutInSeconds,
		UserAgent:             fmt.Sprintf("SemaphoreAgent/%s", testsupport.AgentVersionExpected),
	})

	require.NoError(t, err)
	require.NoError(t, httpBackend.Open())

	// 200 events at 2 per request: before, 100 requests 1.5-3s apart (~4 min).
	generateLogEvents(t, 196, httpBackend)
	assert.Eventually(t, func() bool { return httpBackend.pushed.Load() == 200 }, 5*time.Second, 10*time.Millisecond)
	require.NoError(t, httpBackend.Close())
}

func Test__PartialBatchesWaitForTheUsualInterval(t *testing.T) {
	var requests atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.WriteHeader(200)
	}))
	defer server.Close()

	httpBackend, err := NewHTTPBackend(HTTPBackendConfig{
		URL:                   server.URL,
		Token:                 "token",
		RefreshTokenFn:        func() (string, error) { return "", nil },
		LinesPerRequest:       MaxLinesPerRequest,
		FlushTimeoutInSeconds: DefaultFlushTimeoutInSeconds,
	})

	require.NoError(t, err)
	require.NoError(t, httpBackend.Open())

	// A quiet job writing one event every 50ms for 1.5s must not
	// turn into one request per event: at most 2 requests.
	for i := 0; i < 30; i++ {
		require.NoError(t, httpBackend.Write(&CommandOutputEvent{Event: "cmd_output", Output: "tick\n"}))
		time.Sleep(50 * time.Millisecond)
	}

	assert.LessOrEqual(t, requests.Load(), int64(2))
	require.NoError(t, httpBackend.Close())
	assert.Equal(t, int64(30), httpBackend.pushed.Load())
}

func Test__FailedBatchesAreRetriedInOrder(t *testing.T) {
	var mu sync.Mutex
	var startFroms []string
	var expectedStartFroms []string
	var received []string
	failures := 2

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()

		if failures > 0 {
			failures--
			w.WriteHeader(500)
			return
		}

		body, _ := io.ReadAll(r.Body)
		startFroms = append(startFroms, r.URL.Query().Get("start_from"))
		expectedStartFroms = append(expectedStartFroms, fmt.Sprintf("%d", len(received)))
		received = append(received, testsupport.FilterEmpty(strings.Split(string(body), "\n"))...)
		w.WriteHeader(200)
	}))
	defer server.Close()

	httpBackend, err := NewHTTPBackend(HTTPBackendConfig{
		URL:                   server.URL,
		Token:                 "token",
		RefreshTokenFn:        func() (string, error) { return "", nil },
		LinesPerRequest:       3,
		FlushTimeoutInSeconds: DefaultFlushTimeoutInSeconds,
	})

	require.NoError(t, err)
	require.NoError(t, httpBackend.Open())
	generateLogEventsWithOutputGenerator(t, 8, httpBackend, sequence())
	require.NoError(t, httpBackend.Close())

	mu.Lock()
	defer mu.Unlock()
	// Every accepted batch starts where the previous one ended.
	assert.Equal(t, expectedStartFroms, startFroms)

	eventObjects, err := TransformToObjects(received)
	require.NoError(t, err)
	simplifiedEvents, err := SimplifyLogEvents(eventObjects, SimplifyOptions{IncludeOutput: true})
	require.NoError(t, err)
	assert.Equal(t, []string{
		"job_started", "directive: echo hello",
		"1\n", "2\n", "3\n", "4\n", "5\n", "6\n", "7\n", "8\n",
		"Exit Code: 0", "job_finished: passed",
	}, simplifiedEvents)
}

func sequence() func() string {
	i := 0
	return func() string {
		i++
		return fmt.Sprintf("%d", i)
	}
}

func Test__ExecutesOnCloseCallback(t *testing.T) {
	mockServer := testsupport.NewLoghubMockServer()
	mockServer.Init()
	mockServer.SetMaxSizeForLogs(30)

	httpBackend, err := NewHTTPBackend(HTTPBackendConfig{
		URL:                   mockServer.URL(),
		Token:                 "token",
		RefreshTokenFn:        func() (string, error) { return "", nil },
		LinesPerRequest:       10,
		FlushTimeoutInSeconds: 10,
		UserAgent:             fmt.Sprintf("SemaphoreAgent/%s", testsupport.AgentVersionExpected),
	})

	assert.Nil(t, err)
	assert.Nil(t, httpBackend.Open())

	// 1000+ log events at 10 per request would take 4 requests
	// to go over the max size of 30 events.
	generateLogEvents(t, 1000, httpBackend)

	callbackExecuted := false
	_ = httpBackend.CloseWithOptions(CloseOptions{OnClose: func(trimmed bool) {
		callbackExecuted = true
	}})

	assert.True(t, callbackExecuted)
	mockServer.Close()
}

func Test__TokenIsRefreshed(t *testing.T) {
	mockServer := testsupport.NewLoghubMockServer()
	mockServer.Init()

	tokenWasRefreshed := false

	httpBackend, err := NewHTTPBackend(HTTPBackendConfig{
		URL:                   mockServer.URL(),
		Token:                 testsupport.ExpiredLogToken,
		LinesPerRequest:       20,
		FlushTimeoutInSeconds: DefaultFlushTimeoutInSeconds,
		UserAgent:             fmt.Sprintf("SemaphoreAgent/%s", testsupport.AgentVersionExpected),
		RefreshTokenFn: func() (string, error) {
			tokenWasRefreshed = true
			return "some-new-and-shiny-valid-token", nil
		},
	})

	assert.Nil(t, err)
	assert.Nil(t, httpBackend.Open())

	generateLogEvents(t, 1, httpBackend)
	_ = httpBackend.Close()
	assert.True(t, tokenWasRefreshed)

	eventObjects, err := TransformToObjects(mockServer.GetLogs())
	assert.Nil(t, err)

	simplifiedEvents, err := SimplifyLogEvents(eventObjects, SimplifyOptions{IncludeOutput: true})
	assert.Nil(t, err)

	assert.Equal(t, []string{
		"job_started",

		"directive: echo hello",
		"hello\n",
		"Exit Code: 0",

		"job_finished: passed",
	}, simplifiedEvents)

	mockServer.Close()
}

func Test__RequestIsRetriedImmediatelyAfterTokenRefresh(t *testing.T) {
	mockServer := testsupport.NewLoghubMockServer()
	mockServer.Init()
	defer mockServer.Close()

	refreshCount := 0
	httpBackend := newHTTPBackendWithoutPush(t, mockServer.URL(), func() (string, error) {
		refreshCount++
		return "some-new-and-shiny-valid-token", nil
	})

	generateLogEvents(t, 1, httpBackend)

	// One sendBatch() call must refresh the token and resend the batch,
	// rather than leaving the resend to the next retry.
	assert.Nil(t, sendNextBatch(t, httpBackend))
	assert.Equal(t, 1, refreshCount)
	assert.Equal(t, "some-new-and-shiny-valid-token", httpBackend.config.Token)
	assert.Equal(t, []int{5}, mockServer.GetBatchSizesUsed())
	assert.Equal(t, 5, httpBackend.startFrom)
}

func Test__RequestIsRetriedOnlyOnceAfterTokenRefresh(t *testing.T) {
	mockServer := testsupport.NewLoghubMockServer()
	mockServer.Init()
	defer mockServer.Close()

	refreshCount := 0
	httpBackend := newHTTPBackendWithoutPush(t, mockServer.URL(), func() (string, error) {
		refreshCount++
		return testsupport.ExpiredLogToken, nil
	})

	generateLogEvents(t, 1, httpBackend)

	assert.ErrorContains(t, sendNextBatch(t, httpBackend), "failed after token refresh")

	assert.Equal(t, 1, refreshCount)
	assert.Empty(t, mockServer.GetLogs())
	assert.Equal(t, 0, httpBackend.startFrom)
}

func Test__RequestIsNotRetriedIfTokenRefreshFails(t *testing.T) {
	mockServer := testsupport.NewLoghubMockServer()
	mockServer.Init()
	defer mockServer.Close()

	refreshCount := 0
	httpBackend := newHTTPBackendWithoutPush(t, mockServer.URL(), func() (string, error) {
		refreshCount++
		return "", errors.New("refresh endpoint unavailable")
	})

	generateLogEvents(t, 1, httpBackend)

	assert.ErrorContains(t, sendNextBatch(t, httpBackend), "token refresh failed: refresh endpoint unavailable")

	assert.Equal(t, 1, refreshCount)
	assert.Equal(t, testsupport.ExpiredLogToken, httpBackend.config.Token)
	assert.Empty(t, mockServer.GetLogs())
	assert.Equal(t, 0, httpBackend.startFrom)
}

// sendNextBatch reads the batch after what was already pushed and sends it once.
func sendNextBatch(t *testing.T, httpBackend *HTTPBackend) error {
	t.Helper()

	batch, err := httpBackend.readBatch(0, httpBackend.startFrom)
	require.NoError(t, err)
	return httpBackend.sendBatch(batch)
}

// newHTTPBackendWithoutPush builds an HTTPBackend that does not start the
// background push goroutines, so tests can drive sendBatch() deterministically.
func newHTTPBackendWithoutPush(t *testing.T, url string, refreshTokenFn func() (string, error)) *HTTPBackend {
	t.Helper()

	httpBackend, err := newHTTPBackend(HTTPBackendConfig{
		URL:                   url,
		Token:                 testsupport.ExpiredLogToken,
		LinesPerRequest:       20,
		FlushTimeoutInSeconds: DefaultFlushTimeoutInSeconds,
		UserAgent:             fmt.Sprintf("SemaphoreAgent/%s", testsupport.AgentVersionExpected),
		RefreshTokenFn:        refreshTokenFn,
	})
	require.NoError(t, err)

	require.NoError(t, httpBackend.Open())
	t.Cleanup(func() { assert.NoError(t, httpBackend.fileBackend.Close()) })
	return httpBackend
}

func generateLogEventsWithOutputGenerator(t testing.TB, outputEventsCount int, backend Backend, outputGenerator func() string) {
	timestamp := int(time.Now().Unix())

	assert.Nil(t, backend.Write(&JobStartedEvent{Timestamp: timestamp, Event: "job_started"}))
	assert.Nil(t, backend.Write(&CommandStartedEvent{Timestamp: timestamp, Event: "cmd_started", Directive: "echo hello"}))

	count := outputEventsCount
	for count > 0 {
		assert.Nil(t, backend.Write(&CommandOutputEvent{Timestamp: timestamp, Event: "cmd_output", Output: outputGenerator() + "\n"}))
		count--
	}

	assert.Nil(t, backend.Write(&CommandFinishedEvent{
		Timestamp:  timestamp,
		Event:      "cmd_finished",
		Directive:  "echo hello",
		ExitCode:   0,
		StartedAt:  timestamp,
		FinishedAt: timestamp,
	}))

	assert.Nil(t, backend.Write(&JobFinishedEvent{Timestamp: timestamp, Event: "job_finished", Result: "passed"}))
}

func generateLogEvents(t testing.TB, outputEventsCount int, backend Backend) {
	generateLogEventsWithOutputGenerator(t, outputEventsCount, backend, func() string {
		return "hello"
	})
}
