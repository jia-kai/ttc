package session

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"

	contextbuild "ttc/internal/context"
	"ttc/internal/llm"
	"ttc/internal/render"
)

const coordinatorMailboxSize = 64
const coordinatorUpdateSize = 256

// ErrCoordinatorFull means a bounded mailbox refused ownership.
var ErrCoordinatorFull = errors.New("session control mailbox is full; input was not accepted")

// RequestKind identifies an asynchronous human mutation or control operation.
type RequestKind string

const (
	RequestInput           RequestKind = "input"
	RequestCommand         RequestKind = "command"
	RequestCancelSteer     RequestKind = "cancel_steer"
	RequestInterrupt       RequestKind = "interrupt"
	RequestEOF             RequestKind = "eof"
	RequestModel           RequestKind = "model"
	RequestEasyModel       RequestKind = "easy_model"
	RequestBTW             RequestKind = "btw"
	RequestAnswer          RequestKind = "answer"
	RequestDismissQuestion RequestKind = "dismiss_question"
	RequestReopenQuestion  RequestKind = "reopen_question"
	RequestBackground      RequestKind = "background"
	RequestReconnect       RequestKind = "reconnect"
	RequestLogin           RequestKind = "login"
)

// Request transfers immutable input/control arguments only when Submit succeeds.
// OperationID is the execution the human observed, not the current execution at
// processing time. Input steers that main turn, or starts a new prompt if idle.
// Neither input nor steering cancellation targets a replacement execution.
type Request struct {
	Kind        RequestKind
	Generation  uint64
	OperationID uint64
	Input       contextbuild.Input
	Command     string
	Selection   *llm.Selection
	ID          string
	Answers     []Answer
	requestID   uint64
}

// ControlEffects freezes application-owned capabilities at coordinator startup.
// Callbacks run on the bounded control worker, never on the frontend loop.
type ControlEffects struct {
	Reconnect func() error
	Login     func(context.Context) ([]llm.ModelSpec, error)
}

// OperationResult is published after all synchronous updates from its operation.
// Restored returns original text and attachment snapshots when input was not used.
// A new prompt's RequestID accompanies its admission acknowledgment (after the
// busy state, before inference) or its foreground failure if admission failed.
type OperationResult struct {
	RequestID   uint64
	OperationID uint64
	Generation  uint64
	Kind        RequestKind
	Foreground  bool
	Completion  *TurnCompletion
	Command     string
	Text        string
	Markdown    bool
	Err         error
	Restored    *contextbuild.Input
	Models      []llm.ModelSpec
}

// CoordinatorState is a read-only presentation snapshot.
type CoordinatorState struct {
	Generation         uint64
	OperationID        uint64
	Busy               bool
	CommandBusy        bool
	NotificationPaused bool
	EOF                bool
}

// Update is one ordered runtime publication or operation result. State updates
// share the same stream, so frontend projection needs no completion drain fence.
type Update struct {
	Event   *Event
	Result  *OperationResult
	State   *CoordinatorState
	Drained bool // EOF and every accepted request/result precede this terminal frontend fence.
}

type coordinatorSettlement struct {
	execution Execution
	result    OperationResult
}

// SessionCoordinator owns human admission, notification scheduling and foreground
// lifecycle. Its mailbox and publication stream are bounded. Producers reserve
// publication capacity outside shared locks; critical commits use reserved slots.
// Shutdown disables delivery before joining producers, even if the UI has stopped.
type SessionCoordinator struct {
	runtime         *Runtime
	requests        chan Request
	updates         chan Update
	publications    chan Update
	capacity        chan struct{}
	reserveMu       sync.Mutex
	dispatcherDone  chan struct{}
	wakeup          chan struct{}
	settlements     chan coordinatorSettlement
	effects         chan Request
	effectResults   chan OperationResult
	effectsDone     chan struct{}
	interrupts      chan Request
	interruptsDone  chan struct{}
	effectCount     int
	controlEffects  ControlEffects
	effectCtx       context.Context
	cancelEffects   context.CancelFunc
	stop            chan struct{}
	done            chan struct{}
	modeMu          sync.Mutex // Orders Start, standalone admission and closure of stop.
	standalone      int
	standaloneDone  chan struct{} // Closed when the last admitted standalone call returns.
	finalizeOnce    sync.Once
	shutdownOnce    sync.Once
	started         atomic.Bool
	nextRequest     atomic.Uint64
	requestsPending atomic.Int64
	publishMu       sync.Mutex
	state           atomic.Pointer[CoordinatorState]
	executions      executionRegistry
	childMu         sync.Mutex              // Owns child context admission and assignment lifecycle transitions.
	children        map[string]*codingChild // Named agents on the current history branch.
	activeChildren  int
	idleCache       []*codingChild     // Least recently finished first; guarded by childMu.
	mainAdmission   mainAdmissionState // orderMu; terminal decision and human steering share this admission gate.
	drained         bool               // modeMu; closes Submit atomically with the last pending-request check.
	// The fields below have one owner: loop.
	generation      uint64
	active          *Execution
	starting        *Request // Single foreground handoff waiting for effects or a sealed worker's settlement.
	command         bool
	changingSession bool
	paused          bool
	eof             bool
	workerDone      chan struct{}
}

func newSessionCoordinator(r *Runtime) *SessionCoordinator {
	c := &SessionCoordinator{runtime: r, requests: make(chan Request, coordinatorMailboxSize), updates: make(chan Update), publications: make(chan Update, coordinatorUpdateSize), capacity: make(chan struct{}, coordinatorUpdateSize), dispatcherDone: make(chan struct{}), wakeup: make(chan struct{}, 1), settlements: make(chan coordinatorSettlement, 1), stop: make(chan struct{}), done: make(chan struct{}), effects: make(chan Request, coordinatorMailboxSize), effectResults: make(chan OperationResult, coordinatorMailboxSize), effectsDone: make(chan struct{}), interrupts: make(chan Request, coordinatorMailboxSize), interruptsDone: make(chan struct{})}
	c.generation = r.Generation()
	c.effectCtx, c.cancelEffects = context.WithCancel(r.ctx)
	c.state.Store(&CoordinatorState{Generation: c.generation})
	return c
}

// Coordinator returns the session's single admission/lifecycle owner.
func (r *Runtime) Coordinator() *SessionCoordinator { return r.coordinator }

// Start enables ordered frontend publication and takes ownership of live
// lifecycle operations. It rejects a closed coordinator or active standalone
// calls. Once started, subsequent calls leave the original effects in place.
func (c *SessionCoordinator) Start(effects ControlEffects) error {
	c.modeMu.Lock()
	defer c.modeMu.Unlock()
	if err := c.checkOpen(); err != nil {
		return err
	}
	if c.started.Load() {
		return nil
	}
	if c.standalone != 0 {
		return errors.New("cannot start the session coordinator during standalone work")
	}
	c.controlEffects = effects
	c.generation = c.runtime.Generation()
	c.state.Store(&CoordinatorState{Generation: c.generation})
	c.started.Store(true)
	go c.dispatch()
	go c.controlLoop()
	go c.interruptLoop()
	go c.loop()
	return nil
}

func (c *SessionCoordinator) beginStandalone() (func(), error) {
	c.modeMu.Lock()
	defer c.modeMu.Unlock()
	if err := c.checkOpen(); err != nil {
		return nil, err
	}
	if c.started.Load() {
		return nil, errors.New("session coordinator is running; use Submit instead")
	}
	if c.standalone == 0 {
		c.standaloneDone = make(chan struct{})
	}
	c.standalone++
	return c.finishStandalone, nil
}

func (c *SessionCoordinator) checkOpen() error {
	select {
	case <-c.stop:
		return errors.New("session coordinator is closed")
	default:
		return c.runtime.ctx.Err()
	}
}

func (c *SessionCoordinator) finishStandalone() {
	c.modeMu.Lock()
	defer c.modeMu.Unlock()
	c.standalone--
	if c.standalone == 0 {
		close(c.standaloneDone)
		c.standaloneDone = nil
	}
}

// Updates is consumed by exactly one frontend for the coordinator lifetime.
func (c *SessionCoordinator) Updates() <-chan Update { return c.updates }

// Snapshot returns an immutable state copy; modifying it cannot affect admission.
func (c *SessionCoordinator) Snapshot() CoordinatorState {
	return *c.state.Load()
}

// Submit is nonblocking. On error the caller retains input and its snapshots.
// While running, the result (including rejected stale input) arrives on Updates.
// Shutdown stops delivery and may discard already accepted requests.
func (c *SessionCoordinator) Submit(r Request) (uint64, error) {
	c.modeMu.Lock()
	defer c.modeMu.Unlock()
	if !c.started.Load() {
		return 0, errors.New("session coordinator is not started")
	}
	if err := c.checkOpen(); err != nil {
		return 0, err
	}
	if r.Kind == RequestInput && c.state.Load().EOF {
		return 0, errors.New("session input has ended; input was not accepted")
	}
	if c.drained {
		return 0, errors.New("session has drained; request was not accepted")
	}
	r.requestID = c.nextRequest.Add(1)
	c.requestsPending.Add(1)
	if r.Kind == RequestInterrupt {
		select {
		case c.interrupts <- r:
			return r.requestID, nil
		default:
			c.requestsPending.Add(-1)
			return 0, ErrCoordinatorFull
		}
	}
	select {
	case c.requests <- r:
		return r.requestID, nil
	default:
		c.requestsPending.Add(-1)
		return 0, ErrCoordinatorFull
	}
}

func (c *SessionCoordinator) publish(u Update) {
	p := c.reserve(1)
	defer p.release()
	p.publish(u)
}

// publicationReservation guarantees nonblocking enqueue while a routing lock is
// held. Reservations are acquired before entering that lock and unused slots
// must be released on every error path.
type publicationReservation struct {
	coordinator  *SessionCoordinator
	standalone   bool // A background event can reserve before Start and publish after it.
	remaining    int
	observations []Event
}

func (c *SessionCoordinator) reserve(n int) *publicationReservation {
	if n < 0 || n > coordinatorUpdateSize {
		panic("invalid session publication reservation")
	}
	p := &publicationReservation{coordinator: c, standalone: !c.started.Load()}
	if p.standalone {
		return p
	}
	// Serializing multi-slot acquisition avoids partial-reservation deadlocks.
	// This mutex is never acquired by registry/state getters or reserved commit.
	c.reserveMu.Lock()
	defer c.reserveMu.Unlock()
	for i := 0; i < n; i++ {
		select {
		case c.capacity <- struct{}{}:
			p.remaining++
		case <-c.stop:
			p.release()
			return p
		}
	}
	return p
}
func (p *publicationReservation) release() {
	for p.remaining > 0 {
		<-p.coordinator.capacity
		p.remaining--
	}
	p.flushObserver()
}
func (p *publicationReservation) flushObserver() {
	if p.coordinator.runtime.Emit != nil {
		for _, e := range p.observations {
			p.coordinator.runtime.Emit(e)
		}
	}
	p.observations = nil
}
func (p *publicationReservation) publish(u Update) {
	if p.remaining == 0 {
		return
	}
	c := p.coordinator
	c.publishMu.Lock()
	select {
	case <-c.stop:
		c.publishMu.Unlock()
		return
	default:
	}
	// Every queued/in-flight publication owns a token. Dispatcher releases it
	// only after frontend delivery, so this send cannot wait for channel space.
	c.publications <- u
	p.remaining--
	c.publishMu.Unlock()
}
func (c *SessionCoordinator) dispatch() {
	defer close(c.dispatcherDone)
	for {
		select {
		case <-c.stop:
			return
		case update := <-c.publications:
			if update.Event != nil && c.runtime.Emit != nil {
				c.runtime.Emit(*update.Event)
			}
			select {
			case c.updates <- update:
				<-c.capacity
			case <-c.stop:
				return
			}
		}
	}
}

func (r *Runtime) reservePublications(n int) *publicationReservation { return r.coordinator.reserve(n) }
func (r *Runtime) emitReserved(p *publicationReservation, e Event) {
	r.mu.Lock()
	if e.SessionID == "" {
		e.SessionID = r.current
	}
	e.Generation = r.generation
	r.mu.Unlock()
	e.OperationID = r.coordinator.executions.actorID(e.Actor)
	p.publish(Update{Event: &e})
	r.coordinator.wake()
	if p.standalone && r.Emit != nil {
		p.observations = append(p.observations, e)
	}
}
func (c *SessionCoordinator) wake() {
	if c == nil {
		return
	}
	select {
	case c.wakeup <- struct{}{}:
	default:
	}
}
func (c *SessionCoordinator) project() {
	s := &CoordinatorState{Generation: c.generation, Busy: c.active != nil, CommandBusy: c.command, NotificationPaused: c.paused, EOF: c.eof}
	if c.active != nil {
		s.OperationID = c.active.ID
	}
	c.state.Store(s)
	c.publish(Update{State: s})
}
func (c *SessionCoordinator) result(r OperationResult) { c.publish(Update{Result: &r}) }

func (c *SessionCoordinator) loop() {
	defer close(c.done)
	c.project()
	for {
		c.refreshGeneration()
		c.schedule()
		select {
		case <-c.stop:
			c.join()
			return
		case <-c.runtime.ctx.Done():
			c.requestStop()
			c.join()
			return
		case r := <-c.requests:
			c.handle(r)
			c.requestsPending.Add(-1)
		case settled := <-c.settlements:
			c.settle(settled)
		case result := <-c.effectResults:
			c.settleControl(result)
		case <-c.wakeup:
		}
	}
}
func (c *SessionCoordinator) refreshGeneration() {
	if g := c.runtime.Generation(); g != c.generation {
		c.generation = g
		c.paused = false
		c.project()
	}
}
func (c *SessionCoordinator) schedule() {
	if c.active != nil || c.drained {
		return
	}
	if c.effectCount != 0 {
		return
	}
	if c.starting != nil {
		r := *c.starting
		c.starting = nil
		c.start(r)
		return
	}
	if e, err := c.runtime.ApplyModel(""); err != nil {
		c.paused = true
		c.result(OperationResult{Kind: RequestModel, Generation: c.generation, Err: err})
		c.project()
	} else if e.Kind != "" {
		c.paused = false
		c.runtime.emit(e)
		c.project()
	}
	if c.requestsPending.Load() != 0 {
		return
	}
	if !c.paused && c.runtime.HasNotifications() {
		c.start(Request{})
		return
	}
	if c.eof {
		c.modeMu.Lock()
		c.drained = c.requestsPending.Load() == 0
		c.modeMu.Unlock()
		if c.drained {
			c.publish(Update{Drained: true})
		}
	}
}
func (c *SessionCoordinator) start(r Request) {
	execution := c.executions.begin("main", "main", "", c.generation)
	c.active = &execution
	if r.Kind == RequestInput {
		c.paused = false
	}
	c.command = r.Kind == RequestCommand
	if c.command {
		switch strings.Fields(r.Command)[0] {
		case "/new", "/clear", "/load", "/undo", "/redo", "/branch":
			c.changingSession = true
		}
	} else {
		c.runtime.orderMu.Lock()
		c.mainAdmission = mainPreparing
		c.runtime.orderMu.Unlock()
	}
	c.workerDone = make(chan struct{})
	c.project()
	go func() {
		defer close(c.workerDone)
		result := OperationResult{RequestID: r.requestID, OperationID: execution.ID, Generation: execution.Generation, Kind: RequestInput, Foreground: true}
		if r.Kind == RequestCommand {
			result.Kind = RequestCommand
			result.Command = strings.Fields(r.Command)[0]
			result.Text, result.Err = c.runtime.runCommand(r.Command)
			result.Markdown = result.Command == "/compact" || result.Command == "/force-compact"
			if json.Valid([]byte(result.Text)) {
				result.Text = render.Fence(result.Text, "json")
				result.Markdown = true
			}
		} else if r.Kind == RequestInput {
			message := r.Input.Message()
			message.InputSource = "normal"
			result.Completion, result.Err = c.runtime.run(&message, func() {
				c.result(OperationResult{RequestID: r.requestID, OperationID: execution.ID, Generation: execution.Generation, Kind: RequestInput})
				result.RequestID = 0 // Admission owns the input even if the turn subsequently fails.
			})
			if result.RequestID != 0 {
				result.Restored = &r.Input
			}
		} else {
			result.Completion, result.Err = c.runtime.run(nil, nil)
		}
		c.executions.setPhase(execution.ID, "settling")
		c.settlements <- coordinatorSettlement{execution: execution, result: result}
	}()
}
func (c *SessionCoordinator) settle(s coordinatorSettlement) {
	c.executions.finish(s.execution.ID)
	c.active = nil
	c.command = false
	c.changingSession = false
	c.workerDone = nil
	if s.result.Err != nil && (s.result.Kind == RequestInput || s.result.Command == "/compact" || s.result.Command == "/force-compact") {
		c.paused = true
	}
	if s.result.Err == nil {
		switch s.result.Command {
		case "/compact", "/force-compact", "/load", "/new":
			c.paused = false
		}
	}
	// Publish settlement before scheduling any replacement execution.
	c.refreshGeneration()
	c.project()
	c.result(s.result)
}
func (c *SessionCoordinator) join() {
	c.cancelForShutdown()
	if c.workerDone != nil {
		<-c.workerDone
	}
}

func (c *SessionCoordinator) requestStop() <-chan struct{} {
	c.modeMu.Lock()
	defer c.modeMu.Unlock()
	select {
	case <-c.stop:
	default:
		close(c.stop)
	}
	return c.standaloneDone
}

// Close stops admission and frontend publication, cancels work and joins its
// owners without requiring a frontend drain. The runtime owner still calls
// Runtime.Close to release resources outside the coordinator. Do not call Close
// from a callback or worker it must join.
func (c *SessionCoordinator) Close() {
	standaloneDone := c.requestStop()
	c.cancelEffects()
	c.cancelForShutdown()
	// Install the explicit interrupt cause first. Then cancel the runtime
	// context so lifecycle I/O that doesn't use activeCancel can also unwind.
	c.runtime.cancel()
	if c.started.Load() {
		<-c.done
		<-c.dispatcherDone
		<-c.effectsDone
		<-c.interruptsDone
	}
	if standaloneDone != nil {
		<-standaloneDone
	}
	c.finalizeOnce.Do(func() {
		// No admission effect can launch work after this sweep. Assignment cleanup
		// joins its owned work before its lifecycle entry is retired.
		if manager := c.runtime.jobs(); manager != nil {
			manager.Close()
		}
		c.runtime.stopNaming()
		c.executions.mu.Lock()
		clear(c.executions.active)
		clear(c.executions.actors)
		clear(c.executions.jobs)
		clear(c.executions.interrupted)
		c.executions.mu.Unlock()
		c.childMu.Lock()
		clear(c.children)
		c.idleCache = nil
		c.childMu.Unlock()
		c.active, c.starting = nil, nil
		c.state.Store(&CoordinatorState{Generation: c.runtime.Generation()})
	})
}

func (c *SessionCoordinator) cancelForShutdown() {
	c.shutdownOnce.Do(func() {
		if c.started.Load() {
			<-c.interruptsDone
		}
		// An accepted /quit interruption must win over cleanup cancellation,
		// even when teardown starts before the cancellation worker is scheduled.
		for {
			select {
			case request := <-c.interrupts:
				c.interruptObserved(request)
			default:
				c.runtime.CancelForeground()
				return
			}
		}
	})
}

func (c *SessionCoordinator) handle(r Request) {
	result := OperationResult{RequestID: r.requestID, Kind: r.Kind, OperationID: r.OperationID, Generation: r.Generation}
	if r.Generation != c.generation {
		result.Err = errors.New("session changed before input/control admission; restored input was not submitted")
		if r.Kind == RequestInput {
			input := r.Input
			result.Restored = &input
		}
		c.result(result)
		return
	}
	switch r.Kind {
	case RequestInput:
		if c.acceptInput(r, &result) {
			return // The worker acknowledges initial admission.
		}
		if result.Err == nil {
			c.paused = false
		}
	case RequestCommand:
		if c.active != nil || c.starting != nil || r.OperationID != 0 {
			result.Err = errors.New("command requires the observed idle turn; interrupt work first")
		} else if strings.TrimSpace(r.Command) == "" {
			result.Err = errors.New("empty command")
		} else {
			c.starting = &r
			return
		}
	case RequestEOF:
		c.eof = true
	case RequestAnswer, RequestDismissQuestion, RequestReopenQuestion:
		if c.starting != nil || c.changingSession {
			result.Err = errors.New("wait for the current operation")
			break
		}
		// These bounded, in-memory mutations must commit in mailbox order with
		// input admission. A slow effect must not let a following prompt overtake
		// its question dismissal and leave the suspended tool waiting forever.
		switch r.Kind {
		case RequestAnswer:
			result.Err = c.runtime.AnswerQuestion(r.ID, r.Answers)
		case RequestDismissQuestion:
			result.Err = c.runtime.DismissQuestion(r.ID)
		case RequestReopenQuestion:
			result.Err = c.runtime.ReopenQuestion(r.ID)
		}
	case RequestCancelSteer:
		// Check identity and cancel in mailbox order. Dispatching this to the
		// control worker could remove a newer steer, even on the same turn.
		if c.starting != nil || c.command || c.active != nil && c.active.ID != r.OperationID || c.active == nil && r.OperationID != 0 {
			result.Err = errors.New("turn changed; steering was not cancelled")
			break
		}
		input, err := c.runtime.CancelSteer()
		result.Err = err
		if err == nil {
			result.Restored = &input
		}
	default:
		c.dispatchControl(r)
		return
	}
	c.result(result)
	c.project()
}

// acceptInput reports whether a new foreground turn owns the acknowledgment.
func (c *SessionCoordinator) acceptInput(r Request, result *OperationResult) bool {
	restore := func(err error) bool {
		result.Restored = &r.Input
		result.Err = err
		return false
	}
	if c.eof {
		return restore(errors.New("session input ended before admission; input was restored"))
	}
	if c.command || c.starting != nil {
		return restore(errors.New("another operation is in progress; input was restored"))
	}
	if c.active != nil && r.OperationID != c.active.ID {
		return restore(errors.New("another turn is running; input was restored, not steered"))
	}
	if err := c.runtime.checkContext(false); err != nil {
		return restore(err)
	}
	if c.active != nil {
		if err := c.runtime.Steer(r.Input); err == nil {
			return false
		} else if !errors.Is(err, errMainCompleted) {
			return restore(err)
		}
	} else if err := validateHumanInput(r.Input); err != nil {
		return restore(err)
	}
	// Idle, or the observed worker sealed admission before private settlement.
	// Reserve the foreground identity before any notice can start another turn.
	c.starting = &r
	return true
}
