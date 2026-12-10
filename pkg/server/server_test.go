package server

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v4"
	api "github.com/semaphoreci/agent/pkg/api"
	eventlogger "github.com/semaphoreci/agent/pkg/eventlogger"
	jobs "github.com/semaphoreci/agent/pkg/jobs"
	"github.com/stretchr/testify/assert"
)

func Test__JobLogs(t *testing.T) {
	dummyKey := "dummykey"
	testServer := NewServer(ServerConfig{
		HTTPClient: http.DefaultClient,
		JWTSecret:  []byte(dummyKey),
	})

	token, err := generateToken(dummyKey)
	if !assert.NoError(t, err) {
		return
	}

	callbackServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	defer callbackServer.Close()

	t.Run("no active job -> 404", func(t *testing.T) {
		code, _ := getLogs(t, testServer, "job-0", token)
		assert.Equal(t, http.StatusNotFound, code)
	})

	t.Run("job running and job on request do not match -> 403", func(t *testing.T) {
		// Start a job with ID 'job-0'
		code, _ := postJob(t, testServer, nil, token, 0, callbackServer.URL)
		assert.Equal(t, http.StatusOK, code)

		code, _ = getLogs(t, testServer, "id-not-matching", token)
		assert.Equal(t, http.StatusForbidden, code)
	})

	t.Run("job running and job on request match -> 200", func(t *testing.T) {
		code, _ := getLogs(t, testServer, "job-0", token)
		assert.Equal(t, http.StatusOK, code)
	})
}

func Test__ServerStatus(t *testing.T) {
	dummyKey := "dummykey"
	testServer := NewServer(ServerConfig{
		HTTPClient: http.DefaultClient,
		JWTSecret:  []byte(dummyKey),
	})

	token, err := generateToken(dummyKey)
	if !assert.NoError(t, err) {
		return
	}

	callbackServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	defer callbackServer.Close()

	// no job yet
	assert.Equal(t, ServerStateWaitingForJob, getAgentStatus(t, testServer, token))

	// run job and assert state changes
	code, _ := postJob(t, testServer, nil, token, 0, callbackServer.URL)
	assert.Equal(t, http.StatusOK, code)
	assert.Equal(t, ServerStateJobReceived, getAgentStatus(t, testServer, token))
}

func Test__RunJobDoesNotAcceptMultipleJobs(t *testing.T) {
	dummyKey := "dummykey"
	testServer := NewServer(ServerConfig{
		HTTPClient: http.DefaultClient,
		JWTSecret:  []byte(dummyKey),

		// We intentionally make our server slower
		// to make these tests more reliable.
		BeforeRunJobFn: func() { time.Sleep(100 * time.Millisecond) },
	})

	token, err := generateToken(dummyKey)
	if !assert.NoError(t, err) {
		return
	}

	callbackServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	defer callbackServer.Close()

	// Run a bunch of requests concurrently,
	// with a different job ID for each request,
	// keeping track of their responses.
	var totalReq = 20
	var wg sync.WaitGroup
	codes := make([]int, totalReq)
	for i := 0; i < totalReq; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			code, _ := postJob(t, testServer, nil, token, i, callbackServer.URL)
			codes[i] = code
		}(i)
	}

	wg.Wait()

	// Assert that only 1 request gets a 200, and all the other ones get a 422.
	assert.Equal(t, 1, countCodes(codes, http.StatusOK))
	assert.Equal(t, totalReq-1, countCodes(codes, http.StatusUnprocessableEntity))
}

func Test__RunJobAcceptsSameJobAgain(t *testing.T) {
	callbackServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	defer callbackServer.Close()

	dummyKey := "dummykey"
	testServer := NewServer(ServerConfig{
		HTTPClient: http.DefaultClient,
		JWTSecret:  []byte(dummyKey),

		// We intentionally make our server slower
		// to make these tests more reliable.
		BeforeRunJobFn: func() { time.Sleep(100 * time.Millisecond) },
	})

	request := &api.JobRequest{
		JobID: "same-job-id",
		Callbacks: api.Callbacks{
			Finished:         callbackServer.URL,
			TeardownFinished: callbackServer.URL,
		},
	}

	token, err := generateToken(dummyKey)
	if !assert.NoError(t, err) {
		return
	}

	// Run a bunch of requests concurrently,
	// with the same job ID, keeping track of their responses.
	var totalReq = 20
	var wg sync.WaitGroup
	codes := make([]int, totalReq)
	bodies := make([]string, totalReq)
	for i := 0; i < totalReq; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			code, b := postJob(t, testServer, request, token, i, callbackServer.URL)
			body := map[string]string{}
			err := json.Unmarshal(b.Bytes(), &body)
			if !assert.NoError(t, err) {
				return
			}

			codes[i] = code
			bodies[i] = body["message"]
		}(i)
	}

	wg.Wait()

	// Assert that all requests get a 200,
	// but only one of them, receive a "ok" message.
	// The other ones receives a "job is already running" message.
	assert.Equal(t, totalReq, countCodes(codes, http.StatusOK))
	assert.Equal(t, 1, countBodies(bodies, "ok"))
	assert.Equal(t, totalReq-1, countBodies(bodies, "job is already running"))
}

func Test__HTTPServerTimeouts(t *testing.T) {
	server := newHTTPServer("0.0.0.0:1234", http.NewServeMux())

	assert.Equal(t, defaultReadHeaderTimeout, server.ReadHeaderTimeout)
	assert.Equal(t, defaultWriteTimeout, server.WriteTimeout)
	assert.Equal(t, defaultReadTimeout, server.ReadTimeout)
	assert.Equal(t, defaultIdleTimeout, server.IdleTimeout)
}

func Test__JobLogsArchivatorStatusIsSetOnlyOnSuccessfulStream(t *testing.T) {
	dummyKey := "dummykey"
	testServer := NewServer(ServerConfig{
		HTTPClient: http.DefaultClient,
		JWTSecret:  []byte(dummyKey),
	})

	token, err := generateToken(dummyKey)
	if !assert.NoError(t, err) {
		return
	}

	t.Run("stream succeeds -> archived flag is true", func(t *testing.T) {
		testServer.ActiveJob = &jobs.Job{
			Request: &api.JobRequest{JobID: "job-success"},
			Logger: &eventlogger.Logger{
				Backend: staticReadBackend{line: "{\"event\":\"job_started\"}\n"},
			},
		}

		req, _ := http.NewRequest("GET", "/jobs/job-success/log", nil)
		req.Header.Add("Authorization", "Token "+token)
		req.Header.Add("X-Client-Name", "archivator")

		rr := httptest.NewRecorder()
		testServer.router.ServeHTTP(rr, req)

		assert.Equal(t, http.StatusOK, rr.Code)
		assert.Equal(t, jobs.JobLogArchivalStatusCompleted, testServer.ActiveJob.GetLogArchivalStatus())
	})

	t.Run("stream fails -> archival status is failed", func(t *testing.T) {
		testServer.ActiveJob = &jobs.Job{
			Request: &api.JobRequest{JobID: "job-fail"},
			Logger: &eventlogger.Logger{
				Backend: staticReadBackend{err: errors.New("stream failed")},
			},
		}

		req, _ := http.NewRequest("GET", "/jobs/job-fail/log", nil)
		req.Header.Add("Authorization", "Token "+token)
		req.Header.Add("X-Client-Name", "archivator")

		rr := httptest.NewRecorder()
		testServer.router.ServeHTTP(rr, req)

		assert.Equal(t, http.StatusInternalServerError, rr.Code)
		assert.Equal(t, jobs.JobLogArchivalStatusFailed, testServer.ActiveJob.GetLogArchivalStatus())
	})
}

func Test__JobLogsAreGzippedWhenTheClientAcceptsGzip(t *testing.T) {
	dummyKey := "dummykey"
	testServer := NewServer(ServerConfig{
		HTTPClient: http.DefaultClient,
		JWTSecret:  []byte(dummyKey),
	})

	token, err := generateToken(dummyKey)
	if !assert.NoError(t, err) {
		return
	}

	line := "{\"event\":\"job_started\"}\n"
	testServer.ActiveJob = &jobs.Job{
		Request: &api.JobRequest{JobID: "job-gzip"},
		Logger:  &eventlogger.Logger{Backend: staticReadBackend{line: line}},
	}

	fetch := func(acceptEncoding string) *httptest.ResponseRecorder {
		req, _ := http.NewRequest("GET", "/jobs/job-gzip/log", nil)
		req.Header.Add("Authorization", "Token "+token)
		if acceptEncoding != "" {
			req.Header.Set("Accept-Encoding", acceptEncoding)
		}

		rr := httptest.NewRecorder()
		testServer.router.ServeHTTP(rr, req)
		return rr
	}

	t.Run("client accepts gzip -> gzip body", func(t *testing.T) {
		rr := fetch("deflate, gzip, br, zstd")
		assert.Equal(t, http.StatusOK, rr.Code)
		assert.Equal(t, "gzip", rr.Header().Get("Content-Encoding"))
		assert.Equal(t, "Accept-Encoding", rr.Header().Get("Vary"))

		reader, err := gzip.NewReader(rr.Body)
		if !assert.NoError(t, err) {
			return
		}

		body, err := io.ReadAll(reader)
		assert.NoError(t, err)
		assert.Equal(t, line, string(body))
	})

	t.Run("client does not accept gzip -> plain body", func(t *testing.T) {
		for _, acceptEncoding := range []string{"", "deflate", "gzip;q=0"} {
			rr := fetch(acceptEncoding)
			assert.Equal(t, http.StatusOK, rr.Code)
			assert.Empty(t, rr.Header().Get("Content-Encoding"), acceptEncoding)
			assert.Equal(t, line, rr.Body.String(), acceptEncoding)
		}
	})

	t.Run("job does not match -> 403, body still decodes", func(t *testing.T) {
		req, _ := http.NewRequest("GET", "/jobs/other-job/log", nil)
		req.Header.Add("Authorization", "Token "+token)
		req.Header.Set("Accept-Encoding", "gzip")
		rr := httptest.NewRecorder()
		testServer.router.ServeHTTP(rr, req)

		assert.Equal(t, http.StatusForbidden, rr.Code)
		reader, err := gzip.NewReader(rr.Body)
		if !assert.NoError(t, err) {
			return
		}

		body, err := io.ReadAll(reader)
		assert.NoError(t, err)
		assert.Contains(t, string(body), "job is not running")
	})
}

func getAgentStatus(t *testing.T, testServer *Server, token string) string {
	req, _ := http.NewRequest("GET", "/status", nil)
	req.Header.Add("Authorization", "Token "+token)
	rr := httptest.NewRecorder()
	testServer.router.ServeHTTP(rr, req)

	resp := map[string]string{}
	err := json.Unmarshal(rr.Body.Bytes(), &resp)
	if err != nil {
		return ""
	}

	return resp["state"]
}

func getLogs(t *testing.T, testServer *Server, jobID, token string) (int, *bytes.Buffer) {
	req, _ := http.NewRequest("GET", fmt.Sprintf("/jobs/%s/log", jobID), nil)
	req.Header.Add("Authorization", "Token "+token)
	rr := httptest.NewRecorder()
	testServer.router.ServeHTTP(rr, req)
	return rr.Code, rr.Body
}

func postJob(t *testing.T, testServer *Server, jobReq *api.JobRequest, token string, i int, callbackURL string) (int, *bytes.Buffer) {
	jobRequest := jobReq
	if jobRequest == nil {
		jobRequest = &api.JobRequest{
			JobID: fmt.Sprintf("job-%d", i),
			Callbacks: api.Callbacks{
				Finished:         callbackURL,
				TeardownFinished: callbackURL,
			},
		}
	}

	body, err := json.Marshal(&jobRequest)
	if !assert.NoError(t, err) {
		return -1, nil
	}

	req, _ := http.NewRequest("POST", "/jobs", bytes.NewReader(body))
	req.Header.Add("Authorization", "Token "+token)
	rr := httptest.NewRecorder()
	testServer.router.ServeHTTP(rr, req)
	return rr.Code, rr.Body
}

func countCodes(codes []int, code int) int {
	count := 0
	for _, c := range codes {
		if c == code {
			count++
		}
	}

	return count
}

func countBodies(bodies []string, body string) int {
	count := 0
	for _, b := range bodies {
		if b == body {
			count++
		}
	}

	return count
}

func generateToken(key string) (string, error) {
	now := time.Now()
	token := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"iat": now.Unix(),
		"nbf": now.Unix(),
		"exp": now.Add(time.Hour).Unix(),
	})

	return token.SignedString([]byte(key))
}

type staticReadBackend struct {
	line string
	err  error
}

func (b staticReadBackend) Open() error {
	return nil
}

func (b staticReadBackend) Write(interface{}) error {
	return nil
}

func (b staticReadBackend) Read(startFrom, maxLines int, writer io.Writer) (int, error) {
	if b.err != nil {
		return startFrom, b.err
	}

	_, err := io.WriteString(writer, b.line)
	return startFrom + 1, err
}

func (b staticReadBackend) Iterate(func(event []byte) error) error {
	return nil
}

func (b staticReadBackend) Close() error {
	return nil
}

func (b staticReadBackend) CloseWithOptions(eventlogger.CloseOptions) error {
	return nil
}
