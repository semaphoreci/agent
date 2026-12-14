package jobs

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	api "github.com/semaphoreci/agent/pkg/api"
	eventlogger "github.com/semaphoreci/agent/pkg/eventlogger"
	"github.com/semaphoreci/agent/pkg/jobmetrics"
	testsupport "github.com/semaphoreci/agent/test/support"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// metricsTestServer is the metrics endpoint and the callback receiver in one,
// recording every call in order.
type metricsTestServer struct {
	hang     chan struct{} // when set, metrics calls block until it closes
	finished time.Time     // when the finished callback arrived

	mu      sync.Mutex
	calls   []string
	events  []string
	ingest  int // status for metrics pushes
	server  *httptest.Server
	results []string
	logs    []string // streamed log lines
}

func newMetricsTestServer(t *testing.T, ingest int) *metricsTestServer {
	m := &metricsTestServer{ingest: ingest}
	m.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if m.hang != nil && strings.HasPrefix(r.URL.Path, "/api/v1/") {
			select {
			case <-m.hang:
			case <-r.Context().Done():
			}
			return
		}
		m.mu.Lock()
		defer m.mu.Unlock()
		switch {
		case r.URL.Path == "/api/v1/token/job-1":
			m.calls = append(m.calls, "exchange")
			_, _ = io.WriteString(w, `{"token":"ingest","expires_at":0}`)
		case r.URL.Path == "/api/v1/ingest/job-1":
			// Like the server: protobuf, gzip or not.
			body, _ := io.ReadAll(r.Body)
			env, err := jobmetrics.DecodeIngest(r.Header.Get("Content-Encoding"), body)
			if r.Header.Get("Content-Type") != jobmetrics.ContentType || err != nil {
				w.WriteHeader(http.StatusUnsupportedMediaType)
				return
			}
			if m.ingest != http.StatusNoContent && env.Metrics != nil {
				m.calls = append(m.calls, fmt.Sprintf("metrics %d", m.ingest))
				switch m.ingest {
				case http.StatusConflict, http.StatusUnprocessableEntity, http.StatusRequestEntityTooLarge:
					_, _ = fmt.Fprintf(w, `{"metrics":{"status":%d}}`, m.ingest)
				default:
					w.WriteHeader(m.ingest)
				}
				return
			}
			resp := map[string]interface{}{}
			if env.Metrics != nil {
				call := "metrics"
				for _, e := range env.Metrics.Events {
					text := ""
					if e.Text != nil {
						text = *e.Text
					}
					m.events = append(m.events, strings.TrimSpace(e.Type+" "+text))
					if e.Type == "job_finished" {
						call = "metrics job_finished"
					}
				}
				m.calls = append(m.calls, call)
				resp["metrics"] = map[string]int{"status": http.StatusNoContent}
			}
			if env.Logs != nil {
				for i, e := range env.Logs.Events {
					if env.Logs.Seq+int64(i) >= int64(len(m.logs)) {
						m.logs = append(m.logs, string(e))
					}
				}
				resp["logs"] = map[string]int64{"status": http.StatusOK, "next_seq": int64(len(m.logs))}
			}
			_ = json.NewEncoder(w).Encode(resp)
		case r.URL.Path == "/finished":
			body, _ := io.ReadAll(r.Body)
			m.results = append(m.results, string(body))
			m.calls = append(m.calls, "finished")
			m.finished = time.Now()
		case r.URL.Path == "/teardown_finished":
			m.calls = append(m.calls, "teardown_finished")
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(m.server.Close)
	return m
}

func (m *metricsTestServer) snapshot() ([]string, []string, []string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string{}, m.calls...), append([]string{}, m.events...), append([]string{}, m.results...)
}

func fakeProcFS(t *testing.T) jobmetrics.ProcFS {
	root := t.TempDir()
	write := func(path, content string) {
		p := filepath.Join(root, path)
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
		require.NoError(t, os.WriteFile(p, []byte(content), 0o644))
	}
	write("proc/stat", "cpu  100 0 100 700 100 0 0 0 0 0\n")
	write("proc/meminfo", "MemTotal: 4194304 kB\nMemAvailable: 3145728 kB\n")
	return jobmetrics.ProcFS{Proc: filepath.Join(root, "proc"), Sys: filepath.Join(root, "sys")}
}

func runJobWithMetrics(t *testing.T, callbacks *metricsTestServer, metricsURL string, commands []api.Command) *Job {
	testLogger, _ := eventlogger.DefaultTestLogger()
	request := &api.JobRequest{
		JobID:    "job-1",
		Commands: commands,
		Logger:   api.Logger{Method: eventlogger.LoggerMethodPull},
		Callbacks: api.Callbacks{
			Finished:         callbacks.server.URL + "/finished",
			TeardownFinished: callbacks.server.URL + "/teardown_finished",
			Token:            "callback-token",
		},
	}

	job, err := NewJobWithOptions(&JobOptions{
		Request:       request,
		Client:        http.DefaultClient,
		Logger:        testLogger,
		JobMetricsURL: metricsURL,
		AgentVersion:  "v0.0.0-test",
		jobMetricsFS:  fakeProcFS(t),
	})
	require.NoError(t, err)

	// No archivator in tests.
	job.SetLogArchivalStatus(JobLogArchivalStatusCompleted)
	job.Run()
	require.True(t, job.Finished)
	return job
}

func Test__JobMetricsAreFlushedAfterTheFinishedCallbackBeforeTeardownFinished(t *testing.T) {
	srv := newMetricsTestServer(t, http.StatusNoContent)
	runJobWithMetrics(t, srv, srv.server.URL, []api.Command{
		{Directive: testsupport.Output("hello")},
		{Directive: testsupport.Output("world")},
	})

	calls, events, results := srv.snapshot()
	require.NotEmpty(t, calls)
	// The finished callback never waits for metrics; teardown_finished
	// waits for the last push.
	assert.Equal(t, []string{"metrics job_finished", "teardown_finished"}, calls[len(calls)-2:])
	assert.Less(t, indexOf(calls, "finished"), indexOf(calls, "metrics job_finished"))
	assert.Equal(t, 1, strings.Count(strings.Join(calls, ","), "job_finished,"))

	// Every command of the job log is a command of the metrics.
	assert.Contains(t, events, "cmd_started "+testsupport.Output("hello"))
	assert.Contains(t, events, "cmd_started "+testsupport.Output("world"))
	started, finished := 0, 0
	for _, e := range events {
		if strings.HasPrefix(e, "cmd_started") {
			started++
		}
		if e == "cmd_finished" {
			finished++
		}
	}
	assert.Equal(t, started, finished)
	assert.Equal(t, "job_finished", events[len(events)-1])

	require.Len(t, results, 1)
	assert.Contains(t, results[0], `"result": "passed"`)
}

func Test__JobLogIsStreamedWithMetrics(t *testing.T) {
	srv := newMetricsTestServer(t, http.StatusNoContent)
	runJobWithMetrics(t, srv, srv.server.URL, []api.Command{
		{Directive: testsupport.Output("hello")},
	})
	srv.mu.Lock()
	defer srv.mu.Unlock()
	require.NotEmpty(t, srv.logs)
	assert.Contains(t, srv.logs[0], `"event":"job_started"`)
	assert.Contains(t, strings.Join(srv.logs, "\n"), "hello")
	assert.Contains(t, srv.logs[len(srv.logs)-1], `"event":"job_finished"`)
}

func Test__JobMetricsDoNotChangeAFailedJob(t *testing.T) {
	srv := newMetricsTestServer(t, http.StatusNoContent)
	runJobWithMetrics(t, srv, srv.server.URL, []api.Command{
		{Directive: "false"},
	})
	_, _, results := srv.snapshot()
	require.Len(t, results, 1)
	assert.Contains(t, results[0], `"result": "failed"`)
}

func Test__JobRunsNormallyWhenTheMetricsEndpointIsDown(t *testing.T) {
	down := httptest.NewServer(http.NotFoundHandler())
	downURL := down.URL
	down.Close()

	for name, tc := range map[string]struct {
		url    string
		ingest int
	}{
		"unreachable":  {downURL, 0},
		"failing":      {"", http.StatusServiceUnavailable},
		"rejects data": {"", http.StatusUnprocessableEntity},
		"job closed":   {"", http.StatusGone},
	} {
		t.Run(name, func(t *testing.T) {
			srv := newMetricsTestServer(t, tc.ingest)
			url := tc.url
			if url == "" {
				url = srv.server.URL
			}
			started := time.Now()
			runJobWithMetrics(t, srv, url, []api.Command{{Directive: testsupport.Output("hello")}})
			assert.Less(t, time.Since(started), jobMetricsFlushTimeout+5*time.Second)

			calls, _, results := srv.snapshot()
			require.Len(t, results, 1)
			assert.Contains(t, results[0], `"result": "passed"`)
			assert.Contains(t, calls, "finished")
			assert.Equal(t, "teardown_finished", calls[len(calls)-1])
		})
	}
}

func Test__JobMetricsAreOffWithoutURLOrCallbackToken(t *testing.T) {
	srv := newMetricsTestServer(t, http.StatusNoContent)
	job := runJobWithMetrics(t, srv, "", []api.Command{{Directive: testsupport.Output("hello")}})
	assert.Nil(t, job.metrics)
	assert.Nil(t, job.Logger.Observer)

	calls, _, _ := srv.snapshot()
	assert.Equal(t, []string{"finished", "teardown_finished"}, calls)

	// A request without a callback token (self-hosted) gets no metrics either.
	testLogger, _ := eventlogger.DefaultTestLogger()
	job, err := NewJobWithOptions(&JobOptions{
		Request: &api.JobRequest{
			JobID:  "job-1",
			Logger: api.Logger{Method: eventlogger.LoggerMethodPush},
		},
		Client:        http.DefaultClient,
		Logger:        testLogger,
		JobMetricsURL: srv.server.URL,
		jobMetricsFS:  fakeProcFS(t),
	})
	require.NoError(t, err)
	assert.Nil(t, job.metrics)
}

func Test__FinishedCallbackDoesNotWaitForASlowMetricsEndpoint(t *testing.T) {
	for name, hang := range map[string]bool{"healthy": false, "hanging": true} {
		t.Run(name, func(t *testing.T) {
			srv := newMetricsTestServer(t, http.StatusNoContent)
			if hang {
				srv.hang = make(chan struct{})
				defer close(srv.hang)
			}
			testLogger, _ := eventlogger.DefaultTestLogger()
			job, err := NewJobWithOptions(&JobOptions{
				Request: &api.JobRequest{
					JobID:    "job-1",
					Commands: []api.Command{{Directive: testsupport.Output("hello")}},
					Logger:   api.Logger{Method: eventlogger.LoggerMethodPull},
					Callbacks: api.Callbacks{
						Finished:         srv.server.URL + "/finished",
						TeardownFinished: srv.server.URL + "/teardown_finished",
						Token:            "callback-token",
					},
				},
				Client:        http.DefaultClient,
				Logger:        testLogger,
				JobMetricsURL: srv.server.URL,
				jobMetricsFS:  fakeProcFS(t),
			})
			require.NoError(t, err)
			job.SetLogArchivalStatus(JobLogArchivalStatusCompleted)

			// The finished callback follows the commands right away,
			// whatever the endpoint does.
			started := time.Now()
			job.Run()
			srv.mu.Lock()
			finished := srv.finished
			calls := append([]string{}, srv.calls...)
			srv.mu.Unlock()
			require.False(t, finished.IsZero())
			require.NotEmpty(t, calls)
			assert.Equal(t, "teardown_finished", calls[len(calls)-1])
			assert.Contains(t, calls, "finished")
			assert.Less(t, finished.Sub(started), 3*time.Second, "finished callback delayed")

			// Time from the finished callback to the end of the job is the
			// metrics flush, bounded by its timeout.
			flush := time.Since(finished)
			assert.Less(t, flush, jobMetricsFlushTimeout+2*time.Second)
		})
	}
}

func indexOf(list []string, item string) int {
	for i, v := range list {
		if v == item {
			return i
		}
	}
	return -1
}
