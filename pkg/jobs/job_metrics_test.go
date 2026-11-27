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
	mu      sync.Mutex
	calls   []string
	events  []string
	ingest  int // status for metrics pushes
	server  *httptest.Server
	results []string
}

func newMetricsTestServer(t *testing.T, ingest int) *metricsTestServer {
	m := &metricsTestServer{ingest: ingest}
	m.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		defer m.mu.Unlock()
		switch {
		case r.URL.Path == "/api/v1/token/job-1":
			m.calls = append(m.calls, "exchange")
			_, _ = io.WriteString(w, `{"token":"ingest","expires_at":0}`)
		case r.URL.Path == "/api/v1/metrics/job-1":
			if m.ingest != http.StatusNoContent {
				m.calls = append(m.calls, fmt.Sprintf("metrics %d", m.ingest))
				w.WriteHeader(m.ingest)
				return
			}
			var b struct {
				Events []struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"events"`
			}
			_ = json.NewDecoder(r.Body).Decode(&b)
			call := "metrics"
			for _, e := range b.Events {
				m.events = append(m.events, strings.TrimSpace(e.Type+" "+e.Text))
				if e.Type == "job_finished" {
					call = "metrics job_finished"
				}
			}
			m.calls = append(m.calls, call)
			w.WriteHeader(http.StatusNoContent)
		case r.URL.Path == "/finished":
			body, _ := io.ReadAll(r.Body)
			m.results = append(m.results, string(body))
			m.calls = append(m.calls, "finished")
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

func Test__JobMetricsAreFlushedBeforeTheFinishedCallback(t *testing.T) {
	srv := newMetricsTestServer(t, http.StatusNoContent)
	runJobWithMetrics(t, srv, srv.server.URL, []api.Command{
		{Directive: testsupport.Output("hello")},
		{Directive: testsupport.Output("world")},
	})

	calls, events, results := srv.snapshot()
	require.NotEmpty(t, calls)
	assert.Equal(t, "exchange", calls[0])
	assert.Equal(t, []string{"metrics job_finished", "finished", "teardown_finished"}, calls[len(calls)-3:])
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
			assert.Equal(t, []string{"finished", "teardown_finished"}, calls[len(calls)-2:])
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
