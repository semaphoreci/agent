package jobs

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	api "github.com/semaphoreci/agent/pkg/api"
	"github.com/semaphoreci/agent/pkg/compression"
	"github.com/semaphoreci/agent/pkg/config"
	eventlogger "github.com/semaphoreci/agent/pkg/eventlogger"
	executors "github.com/semaphoreci/agent/pkg/executors"
	httputils "github.com/semaphoreci/agent/pkg/httputils"
	"github.com/semaphoreci/agent/pkg/jobmetrics"
	"github.com/semaphoreci/agent/pkg/kubernetes"
	"github.com/semaphoreci/agent/pkg/listener/selfhostedapi"
	"github.com/semaphoreci/agent/pkg/retry"
	log "github.com/sirupsen/logrus"
)

const JobPassed = "passed"
const JobFailed = "failed"
const JobStopped = "stopped"

// By default, we will only compress the job logs before uploading them as an artifact
// if their size goes above 100MB. However, the SEMAPHORE_AGENT_LOGS_COMPRESSION_SIZE environment
// variable can be used to configure that value, with anything between 1MB and 1GB being possible.
const MinSizeForCompression = 1024 * 1024
const DefaultSizeForCompression = 1024 * 1024 * 100
const MaxSizeForCompression = 1024 * 1024 * 1024

// Must comfortably exceed loghub archivator's worst-case in-process retry budget
// after a failed fetch. Loghub retries up to 10 times with attempt*1s backoff and
// a 10s curl --max-time per attempt: backoff (1+2+...+9 = 45s) plus up to 9*10s of
// curl time ≈ 135s. The window must cover that so a slow retry can finish streaming
// before the agent tears down the job. Override via
// SEMAPHORE_AGENT_LOG_ARCHIVAL_FAILED_WAIT_TIMEOUT if loghub's retry budget changes.
const DefaultLogArchivalFailedWaitTimeout = 150 * time.Second
const MaxLogArchivalWaitTimeout = 3600 * time.Second

type JobLogArchivalStatus string

const (
	JobLogArchivalStatusPending   JobLogArchivalStatus = "pending"
	JobLogArchivalStatusCompleted JobLogArchivalStatus = "completed"
	JobLogArchivalStatusFailed    JobLogArchivalStatus = "failed"
)

type Job struct {
	Client  *http.Client
	Request *api.JobRequest
	Logger  *eventlogger.Logger

	Executor executors.Executor

	logArchivalStatus     JobLogArchivalStatus
	logArchivalStatusLock sync.RWMutex
	Stopped               bool
	Finished              bool
	UploadJobLogs         string
	UserAgent             string

	// The executor is stopped exactly once per job, either by Stop(),
	// or at the end of the job, whichever comes first.
	executorStopOnce sync.Once

	// Finished, but safe to read from other goroutines.
	finished atomic.Bool

	// Resource usage of the job, pushed to a metrics endpoint. Nil when disabled.
	metrics *jobmetrics.Collector
}

type JobOptions struct {
	Request                          *api.JobRequest
	Client                           *http.Client
	Logger                           *eventlogger.Logger
	ExposeKvmDevice                  bool
	FileInjections                   []config.FileInjection
	FailOnMissingFiles               bool
	SelfHosted                       bool
	UseKubernetesExecutor            bool
	PodSpecDecoratorConfigMap        string
	KubernetesPodStartTimeoutSeconds int
	KubernetesLabels                 map[string]string
	KubernetesImageValidator         *kubernetes.ImageValidator
	KubernetesDefaultImage           string
	KubernetesPodDeadlineSeconds     int64
	UploadJobLogs                    string
	RefreshTokenFn                   func() (string, error)
	UserAgent                        string

	// Base URL of the job metrics endpoint. Empty disables job metrics.
	JobMetricsURL string
	AgentVersion  string

	// Where job metrics read /proc and /sys from. Tests only.
	jobMetricsFS jobmetrics.ProcFS
}

// How long teardown waits for the last job metrics to be pushed. The
// endpoint keeps accepting a finished job's metrics for a short while.
const jobMetricsFlushTimeout = 10 * time.Second

func NewJob(request *api.JobRequest, client *http.Client) (*Job, error) {
	return NewJobWithOptions(&JobOptions{
		Request:            request,
		Client:             client,
		ExposeKvmDevice:    true,
		FileInjections:     []config.FileInjection{},
		FailOnMissingFiles: false,
		SelfHosted:         false,
		RefreshTokenFn:     nil,
	})
}

func NewJobWithOptions(options *JobOptions) (*Job, error) {
	if options.Request.Executor == "" {
		log.Infof("No executor specified - using %s executor", executors.ExecutorTypeShell)
		options.Request.Executor = executors.ExecutorTypeShell
	}

	if options.Request.Logger.Method == "" {
		log.Infof("No logger method specified - using %s logger method", eventlogger.LoggerMethodPull)
		options.Request.Logger.Method = eventlogger.LoggerMethodPull
	}

	job := &Job{
		Client:            options.Client,
		Request:           options.Request,
		logArchivalStatus: JobLogArchivalStatusPending,
		Stopped:           false,
		UploadJobLogs:     options.UploadJobLogs,
		UserAgent:         options.UserAgent,
	}

	if options.Logger != nil {
		job.Logger = options.Logger
	} else {
		l, err := eventlogger.CreateLogger(eventlogger.LoggerOptions{
			Request:        options.Request,
			RefreshTokenFn: options.RefreshTokenFn,
			UserAgent:      options.UserAgent,
		})

		if err != nil {
			return nil, err
		}

		job.Logger = l
	}

	executor, err := CreateExecutor(options.Request, job.Logger, *options)
	if err != nil {
		_ = job.Logger.Close()
		return nil, err
	}

	job.Executor = executor
	job.metrics = jobmetrics.New(jobmetrics.Options{
		URL:           options.JobMetricsURL,
		JobID:         options.Request.JobID,
		CallbackToken: options.Request.Callbacks.Token,
		AgentVersion:  options.AgentVersion,
		UserAgent:     options.UserAgent,
		FS:            options.jobMetricsFS,
	})
	if job.metrics != nil {
		job.Logger.Observer = job.metrics
		job.Logger.Tee = job.metrics.Logs()
	}

	return job, nil
}

// Where Kubernetes exposes the namespace of the pod's service account,
// which is the pod's own namespace. A variable so tests can change it.
var serviceAccountNamespaceFile = "/var/run/secrets/kubernetes.io/serviceaccount/namespace"

// The name of the pod the agent is running in, used to make it the owner of
// the job's Kubernetes resources. KUBERNETES_POD_NAME can be exposed through
// the downwards API. Otherwise, if the agent runs in a pod in the namespace
// the job's resources are created in, we use the hostname, which Kubernetes
// sets to the pod name unless the pod spec overrides it. An agent running
// anywhere else has no pod there, and its hostname could match an unrelated
// pod, whose deletion would then delete the job's resources, so no owner
// is used for it.
func agentPodName(jobsNamespace string) string {
	if name := os.Getenv("KUBERNETES_POD_NAME"); name != "" {
		return name
	}

	// #nosec
	ownNamespace, err := os.ReadFile(serviceAccountNamespaceFile)
	if err != nil {
		log.Info("Agent is not running in a Kubernetes pod - job resources will not have an owner")
		return ""
	}

	if strings.TrimSpace(string(ownNamespace)) != jobsNamespace {
		log.Infof(
			"Agent pod is not in the '%s' namespace - job resources will not have an owner",
			jobsNamespace,
		)

		return ""
	}

	hostname, err := os.Hostname()
	if err != nil {
		log.Errorf("Could not determine hostname - job resources will not have an owner: %v", err)
		return ""
	}

	return hostname
}

func CreateExecutor(request *api.JobRequest, logger *eventlogger.Logger, jobOptions JobOptions) (executors.Executor, error) {
	if jobOptions.UseKubernetesExecutor {
		// The downwards API allows the namespace to be exposed
		// to the agent container through an environment variable.
		// See: https://kubernetes.io/docs/tasks/inject-data-application/environment-variable-expose-pod-information.
		namespace := os.Getenv("KUBERNETES_NAMESPACE")
		if namespace == "" {
			namespace = "default"
		}

		return executors.NewKubernetesExecutor(request, logger, kubernetes.Config{
			Namespace:                 namespace,
			OwnerPodName:              agentPodName(namespace),
			PodActiveDeadlineSeconds:  jobOptions.KubernetesPodDeadlineSeconds,
			ImageValidator:            jobOptions.KubernetesImageValidator,
			PodSpecDecoratorConfigMap: jobOptions.PodSpecDecoratorConfigMap,
			PodPollingAttempts:        jobOptions.KubernetesPodStartTimeoutSeconds,
			Labels:                    jobOptions.KubernetesLabels,
			PodPollingInterval:        time.Second,
			DefaultImage:              jobOptions.KubernetesDefaultImage,
		})
	}

	switch request.Executor {
	case executors.ExecutorTypeShell:
		return executors.NewShellExecutor(request, logger, jobOptions.SelfHosted), nil
	case executors.ExecutorTypeDockerCompose:
		executorOptions := executors.DockerComposeExecutorOptions{
			ExposeKvmDevice:    jobOptions.ExposeKvmDevice,
			FileInjections:     jobOptions.FileInjections,
			FailOnMissingFiles: jobOptions.FailOnMissingFiles,
		}

		return executors.NewDockerComposeExecutor(request, logger, executorOptions), nil
	default:
		return nil, fmt.Errorf("unknown executor type")
	}
}

type RunOptions struct {
	EnvVars               []config.HostEnvVar
	PreJobHookPath        string
	PostJobHookPath       string
	FailOnPreJobHookError bool
	SourcePreJobHook      bool
	OnJobFinished         func(selfhostedapi.JobResult)
	CallbackRetryAttempts int
}

func (job *Job) SetLogArchivalStatus(status JobLogArchivalStatus) {
	job.logArchivalStatusLock.Lock()
	defer job.logArchivalStatusLock.Unlock()

	job.logArchivalStatus = status
}

func (job *Job) GetLogArchivalStatus() JobLogArchivalStatus {
	job.logArchivalStatusLock.RLock()
	defer job.logArchivalStatusLock.RUnlock()

	if job.logArchivalStatus == "" {
		return JobLogArchivalStatusPending
	}

	return job.logArchivalStatus
}

// waitForLogArchival blocks until the loghub archivator reaches a terminal state.
//
// While the archivator has never attempted a fetch (Pending), we wait
// indefinitely. For hosted jobs the job_finished event stays queued, so the
// archivator will eventually fetch once its backend recovers - bounding this
// would risk discarding the job's logs during a prolonged archivator outage.
//
// Once the archivator has engaged but a fetch failed (Failed), we know it is
// alive and retrying, so we wait only failedTimeout for a retry to succeed
// before giving up and continuing teardown.
func (job *Job) waitForLogArchival(failedTimeout, pollInterval time.Duration) JobLogArchivalStatus {
	failedDeadline := time.Time{}

	for {
		status := job.GetLogArchivalStatus()
		if status == JobLogArchivalStatusCompleted {
			return status
		}

		if status == JobLogArchivalStatusFailed {
			if failedDeadline.IsZero() {
				failedDeadline = time.Now().Add(failedTimeout)
			}

			if time.Now().After(failedDeadline) {
				return JobLogArchivalStatusFailed
			}
		}

		time.Sleep(pollInterval)
	}
}

func (job *Job) logArchivalFailedWaitTimeout() time.Duration {
	fromEnv := os.Getenv("SEMAPHORE_AGENT_LOG_ARCHIVAL_FAILED_WAIT_TIMEOUT")
	if fromEnv == "" {
		return DefaultLogArchivalFailedWaitTimeout
	}

	n, err := strconv.ParseInt(fromEnv, 10, 64)
	if err != nil {
		log.Errorf(
			"Error parsing SEMAPHORE_AGENT_LOG_ARCHIVAL_FAILED_WAIT_TIMEOUT: %v - using default of %s",
			err,
			DefaultLogArchivalFailedWaitTimeout,
		)
		return DefaultLogArchivalFailedWaitTimeout
	}

	timeout := time.Duration(n) * time.Second
	if timeout <= 0 || timeout > MaxLogArchivalWaitTimeout {
		log.Errorf(
			"Invalid SEMAPHORE_AGENT_LOG_ARCHIVAL_FAILED_WAIT_TIMEOUT %s, must be in range 1s-%s, using default %s",
			timeout,
			MaxLogArchivalWaitTimeout,
			DefaultLogArchivalFailedWaitTimeout,
		)
		return DefaultLogArchivalFailedWaitTimeout
	}

	return timeout
}

func (o *RunOptions) GetPreJobHookWarning() string {
	if o.PreJobHookPath == "" {
		return ""
	}

	if o.FailOnPreJobHookError {
		return `The agent is configured to fail the job if the pre-job hook fails.`
	}

	return `The agent is configured to proceed with the job even if the pre-job hook fails.`
}

func (o *RunOptions) GetPreJobHookCommand() string {

	/*
	 * If we are dealing with PowerShell, we make sure to just call the script directly,
	 * without creating a new powershell process. If we did, people would need to set
	 * $ErrorActionPreference to "STOP" in order for errors to propagate properly.
	 */
	if runtime.GOOS == "windows" {
		return o.PreJobHookPath
	}

	/*
	 * This executes the pre-job hook without opening a new shell.
	 * That means that changes to the environment performed in the hook
	 * (current directory, environment variables, export commands)
	 * will be visible by the next job commands.
	 */
	if o.SourcePreJobHook {
		return fmt.Sprintf("source %s", o.PreJobHookPath)
	}

	return fmt.Sprintf("bash %s", o.PreJobHookPath)
}

func (o *RunOptions) GetPostJobHookCommand() string {

	/*
	 * If we are dealing with PowerShell, we make sure to just call the script directly,
	 * without creating a new powershell process. If we did, people would need to set
	 * $ErrorActionPreference to "STOP" in order for errors to propagate properly.
	 */
	if runtime.GOOS == "windows" {
		return o.PostJobHookPath
	}

	return fmt.Sprintf("bash %s", o.PostJobHookPath)
}

func (job *Job) Run() {
	job.RunWithOptions(RunOptions{
		EnvVars:               []config.HostEnvVar{},
		PreJobHookPath:        "",
		PostJobHookPath:       "",
		OnJobFinished:         nil,
		CallbackRetryAttempts: 60,
	})
}

func (job *Job) RunWithOptions(options RunOptions) {
	log.Infof("Running job %s", job.Request.JobID)
	job.metrics.Start()
	job.metrics.Logs().Start()
	executorRunning := false
	epiloguesExecuted := false
	result := JobFailed

	job.Logger.LogJobStarted()

	exitCode := job.PrepareEnvironment()
	if exitCode == 0 {
		executorRunning = true
	} else if job.Stopped {
		// The executor gives up booting when the job is stopped,
		// and that is a stopped job, not a failed one.
		log.Info("Job was stopped while the executor was booting up")
		result = JobStopped
	} else {
		log.Error("Executor failed to boot up")
	}

	if executorRunning {
		result = job.RunRegularCommands(options)
		log.Debug("Exporting job result")

		if !job.Stopped {
			log.Debug("Handling epilogues")
			job.handleEpilogues(result)
			epiloguesExecuted = true
		}
	}

	// The post-job hook executes after the job's commands finished,
	// so they do not influence the job's result, just like the epilogues.
	// It needs a running executor: one that never booted has no shell.
	if executorRunning {
		job.runPostJobHook(options)
	} else if options.PostJobHookPath != "" {
		log.Info("Executor did not boot up - skipping post-job hook")
	}

	result, err := job.Teardown(result, epiloguesExecuted, options.CallbackRetryAttempts)
	if err != nil {
		log.Errorf("Error tearing down job: %v", err)
	}

	// Stop the executor, unless Stop() already did it. This can't be keyed
	// on job.Stopped: a job whose commands exit with 130 is also marked as
	// stopped, but nothing stopped its executor, which would leave behind
	// the resources it created, like a Kubernetes pod.
	job.stopExecutor()

	job.Finished = true
	job.finished.Store(true)
	if options.OnJobFinished != nil {
		options.OnJobFinished(selfhostedapi.JobResult(result))
	}
}

func (job *Job) PrepareEnvironment() int {
	exitCode := job.Executor.Prepare()
	if exitCode != 0 {
		log.Error("Failed to prepare executor")
		return exitCode
	}

	exitCode = job.Executor.Start()
	if exitCode != 0 {
		log.Error("Failed to start executor")
		return exitCode
	}

	return 0
}

func (job *Job) envVar(name string) string {
	if runtime.GOOS == "windows" {
		return "$env:" + name
	}

	return "$" + name
}

func (job *Job) RunRegularCommands(options RunOptions) string {
	exitCode := job.Executor.ExportEnvVars(job.Request.EnvVars, options.EnvVars)
	if exitCode != 0 {
		log.Error("Failed to export env vars")
		return JobFailed
	}

	exitCode = job.Executor.InjectFiles(job.Request.Files)
	if exitCode != 0 {
		log.Error("Failed to inject files")
		return JobFailed
	}

	shouldProceed := job.runPreJobHook(options)
	if !shouldProceed {
		return JobFailed
	}

	if len(job.Request.Commands) == 0 {
		exitCode = 0
	} else {
		exitCode = job.RunCommandsUntilFirstFailure(job.Request.Commands)
	}

	// Job was stopped from UI or API
	if job.Stopped {
		log.Info("Regular commands were stopped")
		return JobStopped
	}

	// Job was stopped from the job itself.
	// Here, we need to know which job status to report.
	// We use the SEMAPHORE_JOB_RESULT environment variable for that.
	if exitCode == 130 {
		job.Stopped = true
		return job.handleStopExitCode()
	}

	if exitCode == 0 {
		log.Info("Regular commands finished successfully")
		return JobPassed
	}

	log.Info("Regular commands finished with failure")
	return JobFailed
}

func (job *Job) handleStopExitCode() string {
	directive := "Checking job result"
	job.Logger.LogCommandStarted(directive)
	defer func() {
		now := int(time.Now().Unix())
		job.Logger.LogCommandFinished(directive, 0, now, now)
	}()

	output, _ := job.Executor.GetOutputFromCommand("echo " + job.envVar("SEMAPHORE_JOB_RESULT"))
	status := strings.Trim(output, "\n")
	switch status {
	case "passed":
		job.Logger.LogCommandOutput("SEMAPHORE_JOB_RESULT=passed - stopping job and marking it as passed")
		return JobPassed
	case "failed":
		job.Logger.LogCommandOutput("SEMAPHORE_JOB_RESULT=failed - stopping job and marking it as failed")
		return JobFailed
	default:
		job.Logger.LogCommandOutput(fmt.Sprintf(
			"SEMAPHORE_JOB_RESULT is set to '%s' - stopping job and marking it as stopped", status),
		)
		return JobStopped
	}
}

func (job *Job) runPreJobHook(options RunOptions) bool {
	if options.PreJobHookPath == "" {
		log.Info("No pre-job hook configured.")
		return true
	}

	log.Infof("Executing pre-job hook at %s", options.PreJobHookPath)
	exitCode := job.Executor.RunCommandWithOptions(executors.CommandOptions{
		Command: options.GetPreJobHookCommand(),
		Silent:  false,
		Alias:   "Running the pre-job hook configured in the agent",
		Warning: options.GetPreJobHookWarning(),
	})

	if exitCode == 0 {
		log.Info("Pre-job hook executed successfully.")
		return true
	}

	if options.FailOnPreJobHookError {
		log.Error("Error executing pre-job hook - failing job")
		return false
	}

	log.Error("Error executing pre-job hook - proceeding")
	return true
}

func (job *Job) runPostJobHook(options RunOptions) {
	if options.PostJobHookPath == "" {
		log.Info("No post-job hook configured.")
		return
	}

	log.Infof("Executing post-job hook at %s", options.PostJobHookPath)
	exitCode := job.Executor.RunCommandWithOptions(executors.CommandOptions{
		Command: options.GetPostJobHookCommand(),
		Silent:  false,
		Alias:   "Running the post-job hook configured in the agent",
	})

	if exitCode == 0 {
		log.Info("Post-job hook executed successfully.")
		return
	}

	log.Errorf("Error executing post-job hook - hook return exit code %d", exitCode)
}

func (job *Job) handleEpilogues(result string) {
	envVars := []api.EnvVar{
		{Name: "SEMAPHORE_JOB_RESULT", Value: base64.RawStdEncoding.EncodeToString([]byte(result))},
	}

	exitCode := job.Executor.ExportEnvVars(envVars, []config.HostEnvVar{})
	if exitCode != 0 {
		log.Errorf("Error setting SEMAPHORE_JOB_RESULT: exit code %d", exitCode)
	}

	job.executeIfNotStopped(func() {
		log.Info("Starting epilogue always commands")
		job.RunCommandsUntilFirstFailure(job.Request.EpilogueAlwaysCommands)
	})

	job.executeIfNotStopped(func() {
		if result == JobPassed {
			log.Info("Starting epilogue on pass commands")
			job.RunCommandsUntilFirstFailure(job.Request.EpilogueOnPassCommands)
		} else {
			log.Info("Starting epilogue on fail commands")
			job.RunCommandsUntilFirstFailure(job.Request.EpilogueOnFailCommands)
		}
	})
}

func (job *Job) executeIfNotStopped(callback func()) {
	if !job.Stopped && callback != nil {
		callback()
	}
}

// returns exit code of last executed command
func (job *Job) RunCommandsUntilFirstFailure(commands []api.Command) int {
	lastExitCode := 1

	for _, c := range commands {
		if job.Stopped {
			return 1
		}

		lastExitCode = job.Executor.RunCommand(c.Directive, false, c.Alias)

		if lastExitCode != 0 {
			break
		}
	}

	return lastExitCode
}

func (job *Job) Teardown(result string, epiloguesExecuted bool, callbackRetryAttempts int) (string, error) {
	// if job was stopped during the epilogues, result should be stopped
	if epiloguesExecuted && job.Stopped {
		result = JobStopped
	}

	if job.Request.Logger.Method == eventlogger.LoggerMethodPull {
		return result, job.teardownWithCallbacks(result, callbackRetryAttempts)
	}

	return result, job.teardownWithNoCallbacks(result)
}

/*
 * For hosted jobs, we use callbacks:
 * 1. Send finished callback and log job_finished event.
 * 2. Wait for archivator to reach a terminal archival state (completed, or failed
 *    after a bounded retry window). A job the archivator never reaches stays
 *    pending and waits indefinitely so its logs are not lost.
 * 3. Send teardown_finished callback and close the logger.
 */
func (job *Job) teardownWithCallbacks(result string, callbackRetryAttempts int) error {
	err := job.SendFinishedCallback(result, callbackRetryAttempts)

	// The last metrics go out after the finished callback, so they never
	// delay it, and alongside the wait for the archivator. Bounded: an
	// unreachable endpoint delays teardown_finished by the timeout at most.
	metricsFlushed := job.flushMetrics()
	defer func() { <-metricsFlushed }()

	if err != nil {
		job.metrics.Logs().Stop(0)
		log.Errorf("Could not send finished callback: %v", err)
		return err
	}

	job.Logger.LogJobFinished(result)
	// The streamed log gets its job_finished and goes out alongside the
	// wait for the archivator, bounded like the metrics flush.
	logsFlushed := job.flushLogs()
	defer func() { <-logsFlushed }()
	log.Debug("Waiting for archivator")

	archivalStatus := job.waitForLogArchival(
		job.logArchivalFailedWaitTimeout(),
		time.Second,
	)
	switch archivalStatus {
	case JobLogArchivalStatusCompleted:
		log.Debug("Archivator finished")
	case JobLogArchivalStatusFailed:
		log.Warn("Archivator log streaming failed - continuing teardown")
	default:
		log.Warnf("Unexpected log archival status '%s' - continuing teardown", archivalStatus)
	}

	// The job already finished, but executor is still open.
	// We use the open executor to upload the job logs as
	// an artifact, in case it is above the acceptable limit.
	err = job.Logger.CloseWithOptions(eventlogger.CloseOptions{
		OnClose: job.uploadLogsAsArtifact,
	})

	if err != nil {
		log.Errorf("Error closing logger: %+v", err)
	}

	<-metricsFlushed
	<-logsFlushed
	err = job.SendTeardownFinishedCallback(callbackRetryAttempts)
	if err != nil {
		log.Errorf("Could not send teardown finished callback: %v", err)
		return err
	}

	log.Info("Job teardown finished")
	return nil
}

// flushMetrics stops the job metrics collector in the background, pushing
// what is left. The channel closes when it is done.
func (job *Job) flushMetrics() <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		job.metrics.Stop(jobMetricsFlushTimeout)
	}()
	return done
}

// flushLogs stops the log pusher in the background, pushing what is left.
func (job *Job) flushLogs() <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		job.metrics.Logs().Stop(jobMetricsFlushTimeout)
	}()
	return done
}

/*
 * For self-hosted jobs, we don't use callbacks.
 * The only thing we need to do is log the job_finished event and close the logger.
 */
func (job *Job) teardownWithNoCallbacks(result string) error {
	<-job.flushMetrics()
	job.Logger.LogJobFinished(result)
	<-job.flushLogs()

	// The job already finished, but executor is still open.
	// We use the open executor to upload the job logs as an artifact,
	// in case it has been trimmed during streaming.
	err := job.Logger.CloseWithOptions(eventlogger.CloseOptions{
		OnClose: job.uploadLogsAsArtifact,
	})

	if err != nil {
		log.Errorf("Error closing logger: %+v", err)
	}

	log.Info("Job teardown finished")
	return nil
}

func (job *Job) minSizeForCompression() int64 {
	fromEnv := os.Getenv("SEMAPHORE_AGENT_LOGS_COMPRESSION_SIZE")
	if fromEnv == "" {
		return DefaultSizeForCompression
	}

	n, err := strconv.ParseInt(fromEnv, 10, 64)
	if err != nil {
		log.Errorf(
			"Error parsing SEMAPHORE_AGENT_LOGS_COMPRESSION_SIZE: %v - using default of %d",
			err,
			DefaultSizeForCompression,
		)

		return DefaultSizeForCompression
	}

	if n < MinSizeForCompression || n > MaxSizeForCompression {
		log.Errorf(
			"Invalid SEMAPHORE_AGENT_LOGS_COMPRESSION_SIZE %d, not in range %d-%d, using default %d",
			n,
			MinSizeForCompression,
			MaxSizeForCompression,
			DefaultSizeForCompression,
		)

		return DefaultSizeForCompression
	}

	return n
}

// #nosec
func (job *Job) findFileSize(fileName string) (int64, error) {
	file, err := os.Open(fileName)
	if err != nil {
		return 0, fmt.Errorf("error opening %s: %v", fileName, err)
	}

	defer file.Close()
	fileInfo, err := file.Stat()
	if err != nil {
		return 0, fmt.Errorf("error determining size for file %s: %v", fileName, err)
	}

	return fileInfo.Size(), nil
}

func (job *Job) prepareArtifactForUpload() (string, error) {
	log.Info("Converting job logs to plain-text format...")
	rawFileName, err := job.Logger.GeneratePlainTextFile()
	if err != nil {
		return "", fmt.Errorf("error converting '%s' to plain text: %v", rawFileName, err)
	}

	//
	// If an error happens determing the size of the raw logs file,
	// we should still try to upload the raw logs,
	// so we don't return an error here.
	//
	rawFileSize, err := job.findFileSize(rawFileName)
	if err != nil {
		log.Errorf("Error determining size for %s: %v", rawFileName, err)
		return rawFileName, nil
	}

	// If the size of the file is below our threshold for compression, we upload the raw file.
	minSizeForCompression := job.minSizeForCompression()
	if rawFileSize < minSizeForCompression {
		log.Infof("Logs are below the minimum size for compression - size=%d, minimum=%d", rawFileSize, minSizeForCompression)
		return rawFileName, nil
	}

	log.Info("Compressing job logs")

	//
	// If an error happens compressing the logs,
	// we should still try to upload the raw logs,
	// so we don't return an error here as well.
	//
	compressedFile, err := compression.Compress(rawFileName)
	if err != nil {
		log.Errorf("Error compressing job logs %s: %v - using raw file", rawFileName, err)
		return rawFileName, nil
	}

	// Remove the raw file since we are using the compressed one now.
	if err := os.Remove(rawFileName); err != nil {
		log.Errorf("Error removing file %s: %v", rawFileName, err)
	}

	return compressedFile, nil
}

func (job *Job) uploadLogsAsArtifact(trimmed bool) {
	if job.UploadJobLogs == config.UploadJobLogsConditionNever {
		log.Info("upload-job-logs=never - not uploading job logs as job artifact.")
		return
	}

	if job.UploadJobLogs == config.UploadJobLogsConditionWhenTrimmed && !trimmed {
		log.Info("upload-job-logs=when-trimmed - logs were not trimmed, not uploading job logs as job artifact.")
		return
	}

	token, err := job.Request.FindEnvVar("SEMAPHORE_ARTIFACT_TOKEN")
	if err != nil {
		log.Error("Error uploading job logs as artifact - no SEMAPHORE_ARTIFACT_TOKEN available")
		return
	}

	orgURL, err := job.Request.FindEnvVar("SEMAPHORE_ORGANIZATION_URL")
	if err != nil {
		log.Error("Error uploading job logs as artifact - no SEMAPHORE_ORGANIZATION_URL available")
		return
	}

	path, err := exec.LookPath("artifact")
	if err != nil {
		log.Error("Error uploading job logs as artifact - no artifact CLI available")
		return
	}

	file, err := job.prepareArtifactForUpload()
	if err != nil {
		log.Errorf("Error preparing artifact for upload: %v", err)
		return
	}

	artifactPath := "agent/job_logs.txt"
	if strings.HasSuffix(file, ".gz") {
		artifactPath = artifactPath + ".gz"
	}

	args := []string{"push", "job", file, "-d", artifactPath}

	// #nosec
	cmd := exec.Command(path, args...)
	cmd.Env = os.Environ()
	cmd.Env = append(cmd.Env, fmt.Sprintf("%s=%s", "SEMAPHORE_ARTIFACT_TOKEN", token))
	cmd.Env = append(cmd.Env, fmt.Sprintf("%s=%s", "SEMAPHORE_JOB_ID", job.Request.JobID))
	cmd.Env = append(cmd.Env, fmt.Sprintf("%s=%s", "SEMAPHORE_ORGANIZATION_URL", orgURL))

	log.Info("Uploading job logs as artifact...")
	output, err := cmd.CombinedOutput()
	if err != nil {
		log.Errorf("Error uploading job logs as artifact: %v, %s", err, output)
		return
	}

	log.Info("Successfully uploaded job logs as artifact")
}

// IsFinished reports if the job finished running, from any goroutine.
func (job *Job) IsFinished() bool {
	return job.finished.Load()
}

func (job *Job) Stop() {
	log.Info("Stopping job")

	job.Stopped = true

	log.Debug("Invoking process stopping")
	job.stopExecutor()
}

func (job *Job) stopExecutor() {
	job.executorStopOnce.Do(func() {
		PreventPanicPropagation(func() {
			job.Executor.Stop()
		})
	})
}

func (job *Job) SendFinishedCallback(result string, retries int) error {
	payload := fmt.Sprintf(`{"result": "%s"}`, result)
	log.Infof("Sending finished callback: %+v", payload)
	return retry.RetryWithConstantWait(retry.RetryOptions{
		Task:                 "Send finished callback",
		MaxAttempts:          retries,
		DelayBetweenAttempts: time.Second,
		Fn: func() error {
			return job.SendCallback(job.Request.Callbacks.Finished, payload)
		},
	})
}

func (job *Job) SendTeardownFinishedCallback(retries int) error {
	log.Info("Sending teardown finished callback")
	return retry.RetryWithConstantWait(retry.RetryOptions{
		Task:                 "Send teardown finished callback",
		MaxAttempts:          retries,
		DelayBetweenAttempts: time.Second,
		Fn: func() error {
			return job.SendCallback(job.Request.Callbacks.TeardownFinished, "{}")
		},
	})
}

func (job *Job) SendCallback(url string, payload string) error {
	log.Debugf("Sending callback to %s: %+v", url, payload)
	request, err := http.NewRequest("POST", url, bytes.NewBuffer([]byte(payload)))
	if err != nil {
		return err
	}

	if job.Request.Callbacks.Token != "" {
		request.Header.Set("Authorization", fmt.Sprintf("Bearer %s", job.Request.Callbacks.Token))
	}

	request.Header.Set("User-Agent", job.UserAgent)
	response, err := job.Client.Do(request)
	if err != nil {
		return err
	}

	if !httputils.IsSuccessfulCode(response.StatusCode) {
		return fmt.Errorf("callback to %s got HTTP %d", url, response.StatusCode)
	}

	return nil
}
