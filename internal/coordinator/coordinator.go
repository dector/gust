package coordinator

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dector/gust/internal/config"
	"github.com/dector/gust/internal/logger"
	"github.com/dector/gust/internal/process"
	"github.com/dector/gust/internal/watcher"
)

// TriggerSource identifies why a restart was requested.
type TriggerSource string

const (
	TriggerInitial TriggerSource = "initial"
	TriggerManual  TriggerSource = "manual"
	TriggerAgent   TriggerSource = "agent"
	TriggerFS      TriggerSource = "filesystem"
	TriggerWake    TriggerSource = "wake"
)

// ErrAutoReloadDisabled indicates that the filesystem watcher was disabled at launch.
var ErrAutoReloadDisabled = errors.New("filesystem watching is disabled (--no-watch)")

type internalState string

const (
	stateStopped      internalState = "stopped"
	stateStarting     internalState = "starting"
	stateWaitingReady internalState = "waiting_ready"
	stateRunning      internalState = "running"
	stateStopping     internalState = "stopping"
	stateGoingToSleep internalState = "going_to_sleep"
	stateSleeping     internalState = "sleeping"
	stateShuttingDown internalState = "shutting_down"
)

// ExternalState is the state exposed to status callers.
type ExternalState string

const (
	ExternalRunning      ExternalState = "running"
	ExternalRestarting   ExternalState = "restarting"
	ExternalStopped      ExternalState = "stopped"
	ExternalSleeping     ExternalState = "sleeping"
	ExternalShuttingDown ExternalState = "shutting_down"
)

// Status is a snapshot of coordinator-owned runtime state.
type Status struct {
	State         ExternalState
	PID           int
	AppPort       int
	ProxyPort     int
	Version       int
	BrowserReady  bool
	BrowserError  string
	BrowserNotice string

	// AutoReloadPaused reports whether filesystem auto-reload is paused.
	AutoReloadPaused bool
	// AutoReloadDisabled reports whether filesystem watching was disabled at launch.
	AutoReloadDisabled bool

	// LastTrigger identifies what caused the most recent restart.
	LastTrigger TriggerSource

	// LastReadyIn is how long the most recent successful startup took to
	// become ready after the process started.
	LastReadyIn time.Duration

	// Process is the status exposed by the proxy's /__gust/status endpoint.
	Process ProcessStatus
}

// ProcessStatus is a snapshot of the proxied application process.
type ProcessStatus struct {
	Running   bool       `json:"running"`
	StartedAt *time.Time `json:"startedAt"`
	UptimeMS  *int64     `json:"uptimeMs"`
	LastExit  *LastExit  `json:"lastExit"`
}

// LastExit describes the most recent application process exit.
type LastExit struct {
	Code     int          `json:"code"`
	At       time.Time    `json:"at"`
	PassedMS int64        `json:"passedMs"`
	Error    bool         `json:"error"`
	Phase    string       `json:"phase,omitempty"`
	Command  string       `json:"command,omitempty"`
	Logs     *ProcessLogs `json:"logs"`
}

// ProcessLogs contains output produced by a failed application process.
type ProcessLogs struct {
	Stdout string `json:"stdout"`
	Stderr string `json:"stderr"`
}

// Logs is captured output from the last failed application exit or task.
type Logs struct {
	Code    int
	At      time.Time
	Phase   string
	Command string
	Stdout  string
	Stderr  string
}

// ErrNoLogs is returned when no failure output has been captured.
var ErrNoLogs = errors.New("no failure logs")

// BrowserState is the latest app readiness state intended for browser clients.
type BrowserState struct {
	Ready   bool
	Version int
	Error   string

	// Notice is a lower-severity message shown in the floating panel only,
	// without the full-width error banner.
	Notice string
}

// BrowserNotifier receives browser websocket state updates.
type BrowserNotifier interface {
	BrowserReady(version int)
	BrowserError(message string)
	BrowserNotice(message string)
}

type childProcess interface {
	PID() int
	Done() <-chan struct{}
	ExitEvent() (process.ExitEvent, bool)
	Stop(context.Context) (process.ExitEvent, error)
}

type processRunner interface {
	Start(process.Options) (childProcess, error)
}

type defaultRunner struct{}

func (defaultRunner) Start(opts process.Options) (childProcess, error) {
	return process.Start(opts)
}

type triggerEvent struct {
	source TriggerSource
	reason string
}

type processExitedEvent struct {
	runID int
	event process.ExitEvent
}

type restartCompleteEvent struct {
	stopOnly    bool
	replacement bool
	runID       int
	port        int
	startedAt   time.Time
	proc        childProcess
	output      *processOutput
	failure     *taskFailure
	err         error
}

type debouncedFSTriggerEvent struct {
	seq int
}

type autoReloadToggleEvent struct{}

type infoToggleEvent struct{}

type readinessCompleteEvent struct {
	runID int
	ready bool
	err   error
}

type statusRequest struct {
	reply chan Status
}

type setAutoReloadRequest struct {
	paused bool
	reply  chan bool
}

type logsResult struct {
	logs    Logs
	present bool
}

type logsRequest struct {
	reply chan logsResult
}

type processOutput struct {
	stdout *limitedBuffer
	stderr *limitedBuffer
}

// taskFailure describes a failed one-shot command.
type taskFailure struct {
	phase   string
	command string
	code    int
	err     error
	output  *processOutput
}

// beforeCompleteEvent reports the outcome of the before task list.
type beforeCompleteEvent struct {
	reason   string
	failure  *taskFailure
	canceled bool
}

// afterCompleteEvent reports the outcome of the after task list.
type afterCompleteEvent struct {
	runID    int
	failure  *taskFailure
	canceled bool
}

// commandRunner runs a one-shot task command to completion.
type commandRunner interface {
	Run(context.Context, process.Options) (process.ExitEvent, error)
}

type defaultCommandRunner struct{}

func (defaultCommandRunner) Run(ctx context.Context, opts process.Options) (process.ExitEvent, error) {
	return process.Run(ctx, opts)
}

const maxCapturedOutput = 64 * 1024

type shutdownRequested struct{}

var (
	readinessHealthTimeoutNS   atomic.Int64
	readinessHealthIntervalNS  atomic.Int64
	readinessStabilityWindowNS atomic.Int64
	fsDebounceDelayNS          atomic.Int64
)

func init() {
	readinessHealthTimeoutNS.Store(int64(config.HealthTimeout))
	readinessHealthIntervalNS.Store(int64(config.HealthInterval))
	readinessStabilityWindowNS.Store(int64(config.StabilityWindow))
	fsDebounceDelayNS.Store(int64(config.FSDebounce))
}

func readinessHealthTimeout() time.Duration {
	return time.Duration(readinessHealthTimeoutNS.Load())
}

func readinessHealthInterval() time.Duration {
	return time.Duration(readinessHealthIntervalNS.Load())
}

func readinessStabilityWindow() time.Duration {
	return time.Duration(readinessStabilityWindowNS.Load())
}

func fsDebounceDelay() time.Duration {
	return time.Duration(fsDebounceDelayNS.Load())
}

// ShutdownHooks are cleanup steps for resources owned outside the coordinator.
type ShutdownHooks struct {
	StopSocketAccepts func() error
	CloseProxy        func() error
	RestoreTerminal   func() error
	RemoveSocket      func() error
}

// Coordinator owns the Gust runtime.
type Coordinator struct {
	cfg config.Config
	log *logger.Logger

	runner          processRunner
	commands        commandRunner
	browserNotifier BrowserNotifier
	readyHook       func()
	switchApp       func(port, version int) (<-chan struct{}, func())
	shutdownHooks   ShutdownHooks
	events          chan any
	done            chan struct{}
	doneOnce        sync.Once

	mu           sync.Mutex
	shuttingDown bool
}

// New constructs a Coordinator.
func New(cfg config.Config, log *logger.Logger) *Coordinator {
	return newWithRunner(cfg, log, defaultRunner{})
}

func newWithRunner(cfg config.Config, log *logger.Logger, runner processRunner) *Coordinator {
	return &Coordinator{
		cfg:      cfg,
		log:      log,
		runner:   runner,
		commands: defaultCommandRunner{},
		events:   make(chan any, 32),
		done:     make(chan struct{}),
	}
}

// SetBrowserNotifier configures browser websocket state updates.
func (c *Coordinator) SetBrowserNotifier(notifier BrowserNotifier) {
	c.browserNotifier = notifier
}

// SetShutdownHooks configures cleanup steps owned by outer packages.
func (c *Coordinator) SetShutdownHooks(hooks ShutdownHooks) {
	c.shutdownHooks = hooks
}

// SetReadyHook registers a nonblocking callback invoked after each successful readiness check.
// Configure it before Run.
func (c *Coordinator) SetReadyHook(hook func()) {
	c.readyHook = hook
}

// Trigger queues a restart request from a producer such as keyboard or socket.
func (c *Coordinator) Trigger(source TriggerSource, reason string) bool {
	if c.isShuttingDown() {
		return false
	}
	return c.send(triggerEvent{source: source, reason: reason})
}

// ToggleAutoReload pauses or resumes restarts caused by filesystem watcher events.
func (c *Coordinator) ToggleAutoReload() bool {
	if c.cfg.NoWatch || c.isShuttingDown() {
		return false
	}
	return c.send(autoReloadToggleEvent{})
}

// ToggleInfo enables or disables informational logs about filesystem reloads.
func (c *Coordinator) ToggleInfo() bool {
	if c.isShuttingDown() {
		return false
	}
	return c.send(infoToggleEvent{})
}

// Status returns the current externally-visible coordinator state.
func (c *Coordinator) Status(ctx context.Context) (Status, error) {
	if c.isShuttingDown() {
		return Status{}, errors.New("coordinator stopped")
	}
	reply := make(chan Status, 1)
	if !c.send(statusRequest{reply: reply}) {
		return Status{}, errors.New("coordinator stopped")
	}
	select {
	case status := <-reply:
		return status, nil
	case <-ctx.Done():
		return Status{}, ctx.Err()
	}
}

// SetAutoReload pauses or resumes filesystem-triggered restarts. It returns the
// resulting paused state once the change has been applied.
func (c *Coordinator) SetAutoReload(ctx context.Context, paused bool) (bool, error) {
	if c.isShuttingDown() {
		return false, errors.New("coordinator stopped")
	}
	if c.cfg.NoWatch {
		return false, ErrAutoReloadDisabled
	}
	reply := make(chan bool, 1)
	if !c.send(setAutoReloadRequest{paused: paused, reply: reply}) {
		return false, errors.New("coordinator stopped")
	}
	select {
	case state := <-reply:
		return state, nil
	case <-ctx.Done():
		return false, ctx.Err()
	}
}

// Logs returns captured output from the last failed application exit.
func (c *Coordinator) Logs(ctx context.Context) (Logs, error) {
	if c.isShuttingDown() {
		return Logs{}, errors.New("coordinator stopped")
	}
	reply := make(chan logsResult, 1)
	if !c.send(logsRequest{reply: reply}) {
		return Logs{}, errors.New("coordinator stopped")
	}
	select {
	case result := <-reply:
		if !result.present {
			return Logs{}, ErrNoLogs
		}
		return result.logs, nil
	case <-ctx.Done():
		return Logs{}, ctx.Err()
	}
}

// Shutdown requests graceful coordinator shutdown.
func (c *Coordinator) Shutdown() bool {
	c.markShuttingDown()
	return c.send(shutdownRequested{})
}

// Run starts the coordinator loop.
func (c *Coordinator) Run(ctx context.Context) error {
	defer c.doneOnce.Do(func() { close(c.done) })
	if c.cfg.GreenBlue && c.switchApp == nil {
		return errors.New("green-blue requires a proxy app switcher")
	}
	state := stateStopped
	appPort := c.cfg.AppPort
	var proc childProcess
	var drainDone chan struct{}
	var drainCancel context.CancelFunc
	var procStartedAt time.Time
	var procOutput *processOutput
	var lastExit *LastExit
	var runID int
	var version int
	var pendingRerun bool
	var restartWorker bool
	var restartCancel context.CancelFunc
	var restartDone chan restartCompleteEvent
	var readinessCancel context.CancelFunc
	var beforeWorker bool
	var beforeCancel context.CancelFunc
	var beforeDone chan struct{}
	var afterWorker bool
	var afterCancel context.CancelFunc
	var afterDone chan struct{}
	var fsSuppressRun bool
	var pendingTaskError string
	var fsDebounceTimer *time.Timer
	var fsDebouncePending bool
	var fsDebounceSeq int
	var fsTriggerReason string
	var pendingTrigger TriggerSource
	var lastTrigger TriggerSource
	var lastReadyIn time.Duration
	var autoReloadPaused bool
	var autoReloadMissedFS bool
	var idleTimer *time.Timer
	defer func() {
		if idleTimer != nil {
			idleTimer.Stop()
		}
	}()
	var activeRequests int
	var wakeWaiters map[chan error]struct{}
	var wakeOnStop TriggerSource
	var waking bool
	infoEnabled := c.cfg.Info
	browser := BrowserState{}

	var watchCancel context.CancelFunc
	var fsWatcher *watcher.Watcher
	if !c.cfg.NoWatch && c.cfg.Root != "" {
		watchCtx, cancel := context.WithCancel(ctx)
		watchCancel = cancel
		w, err := watcher.Start(watchCtx, c.cfg.Root, c.cfg.Excludes, c.cfg.ExcludeGlobs, c.log)
		if err != nil {
			cancel()
			return err
		}
		fsWatcher = w
		go c.forwardWatcherEvents(w)
	}

	stopWatcher := func() {
		if watchCancel != nil {
			watchCancel()
		}
		if fsWatcher != nil {
			_ = fsWatcher.Close()
		}
	}

	cancelFSDebounce := func() {
		fsDebouncePending = false
		fsDebounceSeq++
		if fsDebounceTimer != nil {
			if !fsDebounceTimer.Stop() {
				select {
				case <-fsDebounceTimer.C:
				default:
				}
			}
		}
	}

	cancelAfter := func() {
		afterWorker = false
		if afterCancel != nil {
			afterCancel()
			afterCancel = nil
		}
	}

	startAfterTasks := func(taskRunID int) {
		if len(c.cfg.After) == 0 {
			return
		}
		afterWorker = true
		workerCtx, cancel := context.WithCancel(ctx)
		afterCancel = cancel
		done := make(chan struct{})
		afterDone = done
		port := appPort
		go func() {
			defer close(done)
			failure, canceled := c.runCommands(workerCtx, "after", c.cfg.After, port)
			c.send(afterCompleteEvent{runID: taskRunID, failure: failure, canceled: canceled})
		}()
	}

	startProcessWorker := func(stopOnly bool) {
		oldProc, port := proc, appPort
		replacement := c.cfg.GreenBlue && oldProc != nil && !stopOnly
		workerRunID := runID + 1
		if !replacement {
			runID = workerRunID
		}
		restartWorker = true
		workerCtx, cancel := context.WithCancel(ctx)
		restartCancel = cancel
		done := make(chan restartCompleteEvent, 1)
		restartDone = done
		go func() {
			defer cancel()
			var ev restartCompleteEvent
			if stopOnly {
				_, err := oldProc.Stop(workerCtx)
				ev = restartCompleteEvent{runID: workerRunID, err: err, stopOnly: true}
			} else if replacement {
				ev = c.stageReplacement(workerCtx, workerRunID, port)
			} else {
				ev = c.restart(workerCtx, workerRunID, oldProc, port)
			}
			done <- ev
			c.send(ev)
		}()
	}

	startRestart := func(reason string) {
		if state == stateShuttingDown {
			return
		}
		if restartWorker {
			pendingRerun = true
			return
		}
		lastTrigger = pendingTrigger
		cancelAfter()
		pendingTaskError = ""
		if c.log != nil {
			c.log.Verbosef("restart requested: %s", reason)
		}
		if proc == nil {
			state = stateStarting
		} else {
			state = stateStopping
		}
		startProcessWorker(false)
	}

	startSleep := func() {
		cancelFSDebounce()
		autoReloadMissedFS = false
		pendingRerun = false
		state = stateGoingToSleep
		browser.Ready = false
		startProcessWorker(true)
	}

	beginRerun := func(reason string) {
		if state == stateShuttingDown {
			return
		}
		if len(c.cfg.Before) > 0 {
			fsSuppressRun = true
			beforeWorker = true
			state = stateStopping
			workerCtx, cancel := context.WithCancel(ctx)
			beforeCancel = cancel
			done := make(chan struct{})
			beforeDone = done
			port := appPort
			go func() {
				defer close(done)
				failure, canceled := c.runCommands(workerCtx, "before", c.cfg.Before, port)
				c.send(beforeCompleteEvent{reason: reason, failure: failure, canceled: canceled})
			}()
			return
		}
		startRestart(reason)
	}

	requestRestart := func(reason string) {
		if state == stateShuttingDown {
			return
		}
		if drainDone != nil || restartWorker || beforeWorker || state == stateStarting || state == stateStopping {
			pendingRerun = true
			return
		}
		if state == stateWaitingReady && readinessCancel != nil {
			readinessCancel()
			readinessCancel = nil
		}
		beginRerun(reason)
	}

	startWake := func(source TriggerSource) {
		waking = true
		pendingTrigger = source
		beginRerun("wake sleeping app")
	}

	replyWakeWaiters := func(err error) {
		for reply := range wakeWaiters {
			reply <- err
		}
		clear(wakeWaiters)
	}

	finishWake := func(err error) {
		waking = false
		if err != nil && proc == nil {
			state = stateSleeping
		}
		replyWakeWaiters(err)
	}

	notifyReady := func() {
		c.notifyBrowserReady(version)
		if pendingTaskError != "" {
			c.notifyBrowserError(pendingTaskError)
		}
	}

	markReady := func(oldProc childProcess) {
		version++
		lastReadyIn = time.Since(procStartedAt)
		browser = BrowserState{Ready: true, Version: version}
		state = stateRunning
		if c.cfg.GreenBlue {
			drained, cancelRequests := c.switchApp(appPort, version)
			if drained != nil {
				if oldProc == nil {
					cancelRequests()
				} else {
					drainCtx, cancel := context.WithCancel(ctx)
					drainCancel = cancel
					drainDone = make(chan struct{})
					go func(done chan struct{}) {
						defer close(done)
						c.drainApp(drainCtx, oldProc, drained, cancelRequests)
					}(drainDone)
				}
			}
		}
		if drainDone == nil {
			notifyReady()
		}
		if c.readyHook != nil {
			c.readyHook()
		}
		if c.cfg.HealthPath != "" {
			c.log.Printf("health check passed: http://127.0.0.1:%d%s", appPort, c.cfg.HealthPath)
			startAfterTasks(runID)
		}
		if waking {
			finishWake(nil)
		}
	}

	shutdown := func() {
		state = stateShuttingDown
		if drainCancel != nil {
			drainCancel()
		}
		c.runShutdown(cancelFSDebounce, stopWatcher, restartCancel, restartDone, readinessCancel, proc, beforeCancel, afterCancel, beforeDone, afterDone)
		if drainDone != nil {
			<-drainDone
		}
	}

	applyAutoReload := func(paused bool) {
		if paused == autoReloadPaused {
			return
		}
		autoReloadPaused = paused
		if autoReloadPaused {
			if fsDebouncePending {
				autoReloadMissedFS = true
			}
			cancelFSDebounce()
			if c.log != nil {
				c.log.Printf("\x1b[3mAuto-reload paused\x1b[23m")
			}
			return
		}
		if c.log != nil {
			c.log.Printf("\x1b[3mAuto-reload resumed\x1b[23m")
		}
		if autoReloadMissedFS {
			autoReloadMissedFS = false
			if infoEnabled && c.log != nil {
				c.log.Printf("reload triggered by: %s", fsTriggerReason)
			}
			pendingTrigger = TriggerFS
			requestRestart("filesystem change")
		}
	}

	pendingTrigger = TriggerInitial
	beginRerun("initial")

	for {
		var fsDebounceC <-chan time.Time
		if fsDebounceTimer != nil && fsDebouncePending {
			fsDebounceC = fsDebounceTimer.C
		}
		var idle <-chan time.Time
		if c.cfg.SleepAfter > 0 && state == stateRunning && proc != nil && drainDone == nil && !afterWorker && activeRequests == 0 {
			if idleTimer == nil {
				idleTimer = time.NewTimer(c.cfg.SleepAfter)
			}
			idle = idleTimer.C
		} else if idleTimer != nil {
			idleTimer.Stop()
			idleTimer = nil
		}
		select {
		case <-ctx.Done():
			shutdown()
			return nil
		case <-drainDone:
			drainCancel()
			drainCancel = nil
			drainDone = nil
			if proc != nil {
				notifyReady()
			}
			if pendingRerun {
				pendingRerun = false
				requestRestart("pending")
			}
		case <-fsDebounceC:
			fsDebouncePending = false
			c.send(debouncedFSTriggerEvent{seq: fsDebounceSeq})
		case <-idle:
			startSleep()
		case raw := <-c.events:
			switch ev := raw.(type) {
			case beginAppRequest:
				activeRequests++
				if waking || state == stateGoingToSleep || state == stateSleeping {
					if wakeWaiters == nil {
						wakeWaiters = make(map[chan error]struct{})
					}
					wakeWaiters[ev.reply] = struct{}{}
					if state == stateSleeping {
						startWake(TriggerWake)
					}
				} else {
					ev.reply <- nil
				}
			case endAppRequest:
				activeRequests--
				delete(wakeWaiters, ev.reply)
			case triggerEvent:
				if waking || state == stateGoingToSleep || state == stateSleeping {
					if ev.source != TriggerFS {
						switch state {
						case stateGoingToSleep:
							wakeOnStop = ev.source
						case stateSleeping:
							startWake(ev.source)
						}
					}
					continue
				}
				if ev.source == TriggerFS {
					if c.cfg.NoWatch || fsSuppressRun || beforeWorker || afterWorker {
						continue
					}
					fsTriggerReason = ev.reason
					if autoReloadPaused {
						autoReloadMissedFS = true
						continue
					}
					fsDebouncePending = true
					fsDebounceSeq++
					if fsDebounceTimer == nil {
						fsDebounceTimer = time.NewTimer(fsDebounceDelay())
					} else {
						if !fsDebounceTimer.Stop() {
							select {
							case <-fsDebounceTimer.C:
							default:
							}
						}
						fsDebounceTimer.Reset(fsDebounceDelay())
					}
					continue
				}
				if ev.source == TriggerManual || ev.source == TriggerAgent {
					cancelFSDebounce()
					autoReloadMissedFS = false
				}
				pendingTrigger = ev.source
				requestRestart(ev.reason)
			case debouncedFSTriggerEvent:
				if fsSuppressRun || beforeWorker || afterWorker {
					continue
				}
				if !autoReloadPaused && ev.seq == fsDebounceSeq {
					if infoEnabled && c.log != nil {
						c.log.Printf("reload triggered by: %s", fsTriggerReason)
					}
					pendingTrigger = TriggerFS
					requestRestart("filesystem change")
				}
			case beforeCompleteEvent:
				beforeWorker = false
				beforeCancel = nil
				if state == stateShuttingDown || ev.canceled {
					continue
				}
				if ev.failure != nil {
					fsSuppressRun = false
					pendingRerun = false
					lastExit = makeTaskLastExit(ev.failure)
					browser.Ready = false
					browser.Error = ""
					browser.Notice = taskBrowserError(ev.failure)
					c.notifyBrowserNotice(browser.Notice)
					if c.log != nil {
						c.log.Warnf("%s task failed: %s (exit %d)", ev.failure.phase, ev.failure.command, ev.failure.code)
					}
					if proc == nil {
						state = stateStopped
					} else {
						state = stateRunning
					}
					if waking {
						finishWake(errors.New(browser.Notice))
					}
					continue
				}
				startRestart(ev.reason)
			case afterCompleteEvent:
				afterWorker = false
				afterCancel = nil
				if ev.runID != runID || state == stateShuttingDown || ev.canceled {
					continue
				}
				if ev.failure != nil {
					lastExit = makeTaskLastExit(ev.failure)
					pendingTaskError = taskBrowserError(ev.failure)
					browser.Ready = false
					browser.Notice = ""
					browser.Error = pendingTaskError
					c.notifyBrowserError(pendingTaskError)
					if c.log != nil {
						c.log.Warnf("%s task failed: %s (exit %d)", ev.failure.phase, ev.failure.command, ev.failure.code)
					}
				}
			case autoReloadToggleEvent:
				applyAutoReload(!autoReloadPaused)
			case infoToggleEvent:
				infoEnabled = !infoEnabled
				if c.log != nil {
					if infoEnabled {
						c.log.Printf("info logs enabled")
					} else {
						c.log.Printf("info logs disabled")
					}
				}
			case processExitedEvent:
				if ev.runID != runID || state == stateShuttingDown {
					continue
				}
				c.logProcessExit(ev.event)
				lastExit = makeLastExit(ev.event, procOutput)
				if readinessCancel != nil {
					readinessCancel()
					readinessCancel = nil
				}
				if proc != nil && ev.event.PID == proc.PID() {
					proc = nil
				}
				browser.Ready = false
				browser.Notice = ""
				browser.Error = processExitBrowserError(ev.event)
				c.notifyBrowserError(browser.Error)
				if !restartWorker {
					state = stateStopped
				}
				if waking {
					finishWake(errors.New(browser.Error))
				}
			case restartCompleteEvent:
				if ev.failure != nil && (ev.replacement || ev.runID == runID) {
					lastExit = makeTaskLastExit(ev.failure)
				}
				if ev.replacement {
					restartWorker = false
					restartCancel = nil
					restartDone = nil
					fsSuppressRun = false
					if ev.err == nil {
						select {
						case <-ev.proc.Done():
							ev.err = errors.New("replacement exited before cutover")
						default:
						}
					}
					if ev.err != nil {
						browser.Error = fmt.Sprintf("green-blue replacement failed: %v", ev.err)
						c.log.Errorf("%s", browser.Error)
						c.notifyBrowserError(browser.Error)
						if proc == nil {
							state = stateStopped
						} else {
							state = stateRunning
						}
					} else {
						oldProc := proc
						runID, appPort = ev.runID, ev.port
						proc, procOutput, procStartedAt = ev.proc, ev.output, ev.startedAt
						c.watchProcess(runID, proc)
						markReady(oldProc)
					}
					if drainDone == nil && pendingRerun {
						pendingRerun = false
						requestRestart("pending")
					}
					continue
				}
				if ev.runID != runID || state == stateShuttingDown {
					if ev.proc != nil {
						_, _ = ev.proc.Stop(context.Background())
					}
					continue
				}
				restartWorker = false
				restartCancel = nil
				restartDone = nil
				if ev.stopOnly {
					if ev.err != nil && c.log != nil {
						c.log.Warnf("idle shutdown: %v", ev.err)
					}
					select {
					case <-proc.Done():
						proc = nil
						state = stateSleeping
						if c.log != nil {
							c.log.Printf("app sleeping; waiting for a request or manual rerun")
						}
						if wakeOnStop != "" {
							startWake(wakeOnStop)
						} else if len(wakeWaiters) > 0 {
							startWake(TriggerWake)
						}
					default:
						state = stateRunning
						browser.Ready = browser.Error == "" && browser.Notice == ""
						c.watchProcess(runID, proc)
						replyWakeWaiters(ev.err)
						if wakeOnStop != "" {
							pendingTrigger = wakeOnStop
							requestRestart("manual rerun")
						}
					}
					wakeOnStop = ""
					continue
				}
				if ev.err != nil {
					proc = nil
					state = stateStopped
					fsSuppressRun = false
					browser.Ready = false
					browser.Notice = ""
					browser.Error = ev.err.Error()
					c.notifyBrowserError(browser.Error)
					if c.log != nil {
						c.log.Errorf("restart failed: %v", ev.err)
					}
					if waking {
						finishWake(ev.err)
					}
				} else {
					proc = ev.proc
					procStartedAt = time.Now()
					procOutput = ev.output
					if c.log != nil {
						c.log.Printf("started process pid=%d", proc.PID())
					}
					state = stateWaitingReady
					browser.Ready = false
					browser.Error = ""
					c.watchProcess(runID, proc)
					readyCtx, cancel := context.WithCancel(ctx)
					readinessCancel = cancel
					go c.checkReadiness(readyCtx, runID, proc, appPort)
					if c.cfg.HealthPath == "" {
						startAfterTasks(runID)
					}
				}
				if pendingRerun && state != stateShuttingDown && state != stateWaitingReady {
					pendingRerun = false
					startRestart("pending")
				}
			case readinessCompleteEvent:
				if ev.runID != runID || state == stateShuttingDown || state != stateWaitingReady {
					continue
				}
				readinessCancel = nil
				fsSuppressRun = false
				if ev.ready {
					markReady(nil)
				} else {
					browser.Ready = false
					browser.Error = ev.err.Error()
					browser.Notice = ""
					c.notifyBrowserError(browser.Error)
					if c.log != nil {
						c.log.Errorf("readiness failed: %v", ev.err)
					}
					select {
					case <-proc.Done():
						state = stateStopped
					default:
						state = stateRunning
					}
					if waking {
						finishWake(ev.err)
						// A failed cold start should be retryable on the next visit.
						startSleep()
					}
				}
				if pendingRerun && state != stateShuttingDown {
					pendingRerun = false
					startRestart("pending")
				}
			case setAutoReloadRequest:
				applyAutoReload(ev.paused)
				ev.reply <- autoReloadPaused
			case logsRequest:
				if lastExit != nil && lastExit.Logs != nil {
					ev.reply <- logsResult{present: true, logs: Logs{
						Code:    lastExit.Code,
						At:      lastExit.At,
						Phase:   lastExit.Phase,
						Command: lastExit.Command,
						Stdout:  lastExit.Logs.Stdout,
						Stderr:  lastExit.Logs.Stderr,
					}}
				} else {
					ev.reply <- logsResult{}
				}
			case statusRequest:
				status := makeStatus(state, proc, procStartedAt, lastExit, c.cfg, version, browser, autoReloadPaused, lastTrigger, lastReadyIn)
				status.AppPort = appPort
				ev.reply <- status
			case shutdownRequested:
				shutdown()
				return nil
			}
		}
	}
}

func (c *Coordinator) runShutdown(cancelFSDebounce, stopWatcher func(), restartCancel context.CancelFunc, restartDone chan restartCompleteEvent, readinessCancel context.CancelFunc, proc childProcess, beforeCancel, afterCancel context.CancelFunc, beforeDone, afterDone chan struct{}) {
	c.markShuttingDown()
	if c.shutdownHooks.StopSocketAccepts != nil {
		_ = c.shutdownHooks.StopSocketAccepts()
	}
	stopWatcher()
	cancelFSDebounce()
	if restartCancel != nil {
		restartCancel()
	}
	if readinessCancel != nil {
		readinessCancel()
	}
	if beforeCancel != nil {
		beforeCancel()
	}
	if afterCancel != nil {
		afterCancel()
	}
	if beforeDone != nil {
		<-beforeDone
	}
	if afterDone != nil {
		<-afterDone
	}
	if proc != nil {
		_, _ = proc.Stop(context.Background())
	}
	if restartDone != nil {
		ev := <-restartDone
		if ev.proc != nil && (proc == nil || ev.proc.PID() != proc.PID()) {
			_, _ = ev.proc.Stop(context.Background())
		}
	}
	if c.shutdownHooks.CloseProxy != nil {
		_ = c.shutdownHooks.CloseProxy()
	}
	if c.shutdownHooks.RestoreTerminal != nil {
		_ = c.shutdownHooks.RestoreTerminal()
	}
	if c.shutdownHooks.RemoveSocket != nil {
		_ = c.shutdownHooks.RemoveSocket()
	}
}

func (c *Coordinator) restart(ctx context.Context, runID int, oldProc childProcess, port int) restartCompleteEvent {
	if oldProc != nil {
		if _, err := oldProc.Stop(ctx); err != nil {
			return restartCompleteEvent{runID: runID, err: err}
		}
	}
	// Setup runs on the new app's port, before starting its process or readiness checks.
	if failure, _ := c.runCommands(ctx, "exec", c.cfg.ExecSetup, port); failure != nil {
		message := taskBrowserError(failure)
		err := errors.New(message)
		if failure.code == -1 && failure.err != nil {
			err = fmt.Errorf("%s: %w", message, failure.err)
		}
		return restartCompleteEvent{runID: runID, failure: failure, err: err}
	}
	if err := ctx.Err(); err != nil {
		return restartCompleteEvent{runID: runID, err: err}
	}
	output := &processOutput{
		stdout: &limitedBuffer{limit: maxCapturedOutput},
		stderr: &limitedBuffer{limit: maxCapturedOutput},
	}
	proc, err := c.runner.Start(process.Options{
		Command:    c.cfg.Exec,
		Root:       c.cfg.Root,
		AppPort:    port,
		HasAppPort: c.cfg.HasAppPort,
		ProxyPort:  c.cfg.ProxyPort,
		Stdout:     io.MultiWriter(os.Stdout, output.stdout),
		Stderr:     io.MultiWriter(os.Stderr, output.stderr),
	})
	return restartCompleteEvent{runID: runID, port: port, startedAt: time.Now(), proc: proc, output: output, err: err}
}

// runCommands runs a task list sequentially, streaming output. It returns the
// first failure, or canceled=true when the context was canceled.
func (c *Coordinator) runCommands(ctx context.Context, phase string, commands []string, port int) (*taskFailure, bool) {
	for _, command := range commands {
		if ctx.Err() != nil {
			return nil, true
		}
		if c.log != nil {
			c.log.Verbosef("%s: %s", phase, command)
		}
		output := &processOutput{
			stdout: &limitedBuffer{limit: maxCapturedOutput},
			stderr: &limitedBuffer{limit: maxCapturedOutput},
		}
		event, runErr := c.commands.Run(ctx, process.Options{
			Command:    command,
			Root:       c.cfg.Root,
			AppPort:    port,
			HasAppPort: c.cfg.HasAppPort,
			ProxyPort:  c.cfg.ProxyPort,
			Stdout:     io.MultiWriter(os.Stdout, output.stdout),
			Stderr:     io.MultiWriter(os.Stderr, output.stderr),
		})
		if ctx.Err() != nil {
			return nil, true
		}
		if runErr != nil {
			return &taskFailure{phase: phase, command: command, code: -1, err: runErr, output: output}, false
		}
		if event.Code != 0 {
			return &taskFailure{phase: phase, command: command, code: event.Code, err: event.Err, output: output}, false
		}
	}
	return nil, false
}

func (c *Coordinator) watchProcess(runID int, proc childProcess) {
	if proc == nil {
		return
	}
	go func() {
		<-proc.Done()
		event, _ := proc.ExitEvent()
		c.send(processExitedEvent{runID: runID, event: event})
	}()
}

func (c *Coordinator) forwardWatcherEvents(w *watcher.Watcher) {
	for event := range w.Events() {
		c.Trigger(TriggerFS, event.Path)
	}
}

func (c *Coordinator) checkReadiness(ctx context.Context, runID int, proc childProcess, port int) {
	var err error
	if c.cfg.HealthPath != "" {
		err = c.waitForHealth(ctx, proc, port, c.cfg.HealthPath)
	} else {
		err = waitForStability(ctx, proc)
	}
	if err != nil {
		c.send(readinessCompleteEvent{runID: runID, err: err})
		return
	}
	c.send(readinessCompleteEvent{runID: runID, ready: true})
}

func waitForStability(ctx context.Context, proc childProcess) error {
	timer := time.NewTimer(readinessStabilityWindow())
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-proc.Done():
		return errors.New("process exited before readiness")
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c *Coordinator) waitForHealth(ctx context.Context, proc childProcess, appPort int, healthPath string) error {
	url := fmt.Sprintf("http://127.0.0.1:%d%s", appPort, healthPath)
	healthInterval := readinessHealthInterval()
	deadline := time.NewTimer(readinessHealthTimeout())
	defer deadline.Stop()
	ticker := time.NewTicker(healthInterval)
	defer ticker.Stop()
	client := &http.Client{Timeout: healthInterval}
	if c.cfg.GreenBlue {
		// A redirect could check a different deployment instead of this process.
		client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	}

	check := func() bool {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return false
		}
		resp, err := client.Do(req)
		if err != nil {
			if c.log != nil {
				c.log.Verbosef("health retry: GET %s failed: %v", url, err)
			}
			return false
		}
		defer resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode > 299 {
			if c.log != nil {
				c.log.Verbosef("health retry: GET %s returned %d", url, resp.StatusCode)
			}
			return false
		}
		return true
	}
	for {
		if check() {
			return nil
		}
		select {
		case <-proc.Done():
			return errors.New("process exited before health check succeeded")
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline.C:
			return errors.New("health check timed out")
		case <-ticker.C:
		}
	}
}

func (c *Coordinator) logProcessExit(event process.ExitEvent) {
	if c.log == nil {
		return
	}
	if event.Err != nil {
		c.log.Errorf("process exited pid=%d: %v", event.PID, event.Err)
		return
	}
	if event.Code != 0 {
		c.log.Errorf("process exited pid=%d code=%d", event.PID, event.Code)
		return
	}
	c.log.Printf("process exited pid=%d code=%d", event.PID, event.Code)
}

func processExitBrowserError(event process.ExitEvent) string {
	if event.Err != nil {
		return fmt.Sprintf("process exited: %v", event.Err)
	}
	if event.Code != 0 {
		return fmt.Sprintf("process exited with code %d", event.Code)
	}
	return "process exited"
}

func makeStatus(state internalState, proc childProcess, startedAt time.Time, lastExit *LastExit, cfg config.Config, version int, browser BrowserState, autoReloadPaused bool, lastTrigger TriggerSource, lastReadyIn time.Duration) Status {
	pid := 0
	process := ProcessStatus{LastExit: lastExit}
	if proc != nil {
		pid = proc.PID()
		process.Running = true
		started := startedAt.UTC()
		uptime := time.Since(startedAt).Milliseconds()
		process.StartedAt = &started
		process.UptimeMS = &uptime
	}
	if process.LastExit != nil {
		exit := *process.LastExit
		exit.PassedMS = time.Since(exit.At).Milliseconds()
		process.LastExit = &exit
	}
	return Status{
		State:              externalState(state),
		PID:                pid,
		AppPort:            cfg.AppPort,
		ProxyPort:          cfg.ProxyPort,
		Version:            version,
		BrowserReady:       browser.Ready,
		BrowserError:       browser.Error,
		BrowserNotice:      browser.Notice,
		AutoReloadPaused:   autoReloadPaused,
		AutoReloadDisabled: cfg.NoWatch,
		LastTrigger:        lastTrigger,
		LastReadyIn:        lastReadyIn,
		Process:            process,
	}
}

func makeLastExit(event process.ExitEvent, output *processOutput) *LastExit {
	exit := &LastExit{Code: event.Code, At: time.Now().UTC(), Error: event.Err != nil || event.Code != 0}
	if exit.Error && output != nil {
		exit.Logs = &ProcessLogs{Stdout: output.stdout.String(), Stderr: output.stderr.String()}
	}
	return exit
}

func makeTaskLastExit(failure *taskFailure) *LastExit {
	exit := &LastExit{
		Code:    failure.code,
		At:      time.Now().UTC(),
		Error:   true,
		Phase:   failure.phase,
		Command: failure.command,
	}
	if failure.output != nil {
		exit.Logs = &ProcessLogs{Stdout: failure.output.stdout.String(), Stderr: failure.output.stderr.String()}
	}
	return exit
}

func taskBrowserError(failure *taskFailure) string {
	return fmt.Sprintf("%s failed: %s (exit %d)", failure.phase, failure.command, failure.code)
}

func externalState(state internalState) ExternalState {
	switch state {
	case stateRunning:
		return ExternalRunning
	case stateShuttingDown:
		return ExternalShuttingDown
	case stateStopped:
		return ExternalStopped
	case stateSleeping:
		return ExternalSleeping
	default:
		return ExternalRestarting
	}
}

func (c *Coordinator) notifyBrowserReady(version int) {
	if c.browserNotifier != nil {
		c.browserNotifier.BrowserReady(version)
	}
}

func (c *Coordinator) notifyBrowserError(message string) {
	if c.browserNotifier != nil {
		c.browserNotifier.BrowserError(message)
	}
}

func (c *Coordinator) notifyBrowserNotice(message string) {
	if c.browserNotifier != nil {
		c.browserNotifier.BrowserNotice(message)
	}
}

func (c *Coordinator) send(event any) bool {
	select {
	case <-c.done:
		return false
	default:
	}
	select {
	case c.events <- event:
		return true
	case <-c.done:
		return false
	default:
		go func() {
			select {
			case c.events <- event:
			case <-c.done:
			}
		}()
		return true
	}
}

func (c *Coordinator) isShuttingDown() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.shuttingDown
}

func (c *Coordinator) markShuttingDown() {
	c.mu.Lock()
	c.shuttingDown = true
	c.mu.Unlock()
}
