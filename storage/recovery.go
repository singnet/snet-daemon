package storage

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/singnet/snet-daemon/v6/lifecycle"
	"go.uber.org/zap"
)

const (
	recoveryMinDelay = 100 * time.Millisecond
	recoveryMaxDelay = 5 * time.Second
	// recoveryLimit is how many changes can be unconfirmed before new ones are
	// refused. It includes changes that are being made.
	recoveryLimit = 1024
	// recoveryShutdownTimeout is how long recovery can run after a shutdown began,
	// including the work that requests add while they finish.
	recoveryShutdownTimeout = 5 * time.Second
)

var (
	// ErrRecoveryFull means that too many changes wait for an unavailable storage.
	ErrRecoveryFull = errors.New("too many storage changes are unconfirmed")
	// ErrRecoveryBusy means that the same data is being changed or recovered now.
	ErrRecoveryBusy = errors.New("the data is being changed or recovered by another request")
)

// Recovery repeats actions that the storage hasn't confirmed until they succeed.
// It executes one action at a time, however many are waiting, and pauses after a
// failure, because a failure usually means that the storage is unavailable.
type Recovery struct {
	background *lifecycle.Group
	// executing is a semaphore that every execution of an action holds.
	executing chan struct{}
	// wake ends the pause of the worker, because the storage is available again.
	wake chan struct{}

	mu       sync.Mutex
	pending  []*recoveryTask
	changing map[fmt.Stringer]struct{}
	running  bool

	// shutdownTime is what is left of recoveryShutdownTimeout. Overlapping calls of
	// finish share finishDeadline, so the time they spend together counts once.
	shutdownTime   time.Duration
	finishing      int
	finishDeadline time.Time
}

type recoveryTask struct {
	subject fmt.Stringer
	action  func() error
}

// NewRecovery returns a recovery that runs in the given group, so the daemon can
// wait for it before it closes the storage.
func NewRecovery(background *lifecycle.Group) *Recovery {
	return &Recovery{
		background:   background,
		executing:    make(chan struct{}, 1),
		wake:         make(chan struct{}, 1),
		changing:     make(map[fmt.Stringer]struct{}),
		shutdownTime: recoveryShutdownTimeout,
	}
}

// Begin must be called before a change that might need recovery, and done after
// the change is confirmed or passed to Retry. The subject is a comparable value
// that identifies the changed data.
//
// Begin first completes the recovery of the subject, so repeated requests during
// an outage don't add more work. It returns an error if that fails, if the subject
// is being changed already, or if too many changes are unconfirmed.
func (r *Recovery) Begin(subject fmt.Stringer) (done func(), err error) {
	r.mu.Lock()
	if _, ok := r.changing[subject]; ok {
		r.mu.Unlock()
		return nil, ErrRecoveryBusy
	}
	var tasks []*recoveryTask
	for _, task := range r.pending {
		if task.subject == subject {
			tasks = append(tasks, task)
		}
	}
	if len(tasks) == 0 && len(r.pending)+len(r.changing) >= recoveryLimit {
		r.mu.Unlock()
		return nil, ErrRecoveryFull
	}
	r.changing[subject] = struct{}{}
	r.mu.Unlock()
	done = func() {
		r.mu.Lock()
		delete(r.changing, subject)
		r.mu.Unlock()
	}

	if len(tasks) > 0 {
		if err := r.recoverNow(tasks); err != nil {
			done()
			return nil, err
		}
	}
	return done, nil
}

// recoverNow executes the tasks for a request that needs them. It doesn't wait long
// for other executions, because they can take the whole timeout of the storage.
func (r *Recovery) recoverNow(tasks []*recoveryTask) error {
	select {
	case r.executing <- struct{}{}:
	case <-time.After(recoveryMinDelay):
		return ErrRecoveryBusy
	}
	defer func() { <-r.executing }()
	for _, task := range tasks {
		if err := r.execute(task); err != nil {
			return fmt.Errorf("previous change is not recovered yet: %w", err)
		}
	}
	select {
	case r.wake <- struct{}{}:
	default:
	}
	return nil
}

// Retry repeats the action in the background until it succeeds. Actions must be
// safe to repeat. If the daemon is shutting down, Retry makes one last attempt
// before it returns, unless the time for recovery during a shutdown is used up.
//
// Retry accepts the action even if the limit of Begin is reached, because running
// calls must be able to recover what they have changed.
func (r *Recovery) Retry(subject fmt.Stringer, action func() error) {
	zap.L().Warn("storage state is unknown because of an error, recovering it in the background",
		zap.Stringer("subject", subject))
	task := &recoveryTask{subject: subject, action: action}
	r.mu.Lock()
	r.pending = append(r.pending, task)
	if !r.running {
		r.running = r.background.Go(r.run)
	}
	stopped := !r.running
	r.mu.Unlock()
	if stopped {
		r.finish(task)
	}
}

// execute removes the task if its action succeeds, and otherwise moves it behind
// the others. The caller must hold the executing semaphore.
func (r *Recovery) execute(task *recoveryTask) error {
	r.mu.Lock()
	waiting := slices.Contains(r.pending, task)
	r.mu.Unlock()
	if !waiting {
		return nil // Somebody else has completed it.
	}
	err := task.action()
	r.mu.Lock()
	defer r.mu.Unlock()
	i := slices.Index(r.pending, task)
	r.pending = slices.Delete(r.pending, i, i+1)
	if err != nil {
		r.pending = append(r.pending, task)
		return err
	}
	zap.L().Info("storage state is recovered", zap.Stringer("subject", task.subject))
	return nil
}

func (r *Recovery) run(ctx context.Context) {
	for delay := recoveryMinDelay; ; {
		select {
		case <-ctx.Done():
		case <-r.wake:
		case <-time.After(delay):
		}
		if err := r.executeUntilFailure(ctx); err != nil && ctx.Err() == nil {
			delay = min(2*delay, recoveryMaxDelay)
			continue
		}
		delay = recoveryMinDelay

		r.mu.Lock()
		stopped := ctx.Err() != nil
		if stopped || len(r.pending) == 0 {
			r.running = false
			tasks := slices.Clone(r.pending)
			r.mu.Unlock()
			if stopped {
				r.finish(tasks...)
			}
			return
		}
		r.mu.Unlock()
	}
}

// executeInBackground runs work while it holds the semaphore. If ctx ends, it
// returns without waiting, because the storage may not respond.
func (r *Recovery) executeInBackground(ctx context.Context, work func(context.Context) error) error {
	select {
	case r.executing <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	result := make(chan error, 1)
	go func() {
		defer func() { <-r.executing }()
		result <- work(ctx)
	}()
	select {
	case err := <-result:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (r *Recovery) executeUntilFailure(ctx context.Context) error {
	for ctx.Err() == nil {
		r.mu.Lock()
		if len(r.pending) == 0 {
			r.mu.Unlock()
			return nil
		}
		task := r.pending[0]
		r.mu.Unlock()
		// Release the semaphore after each action, so waiting requests get a turn.
		err := r.executeInBackground(ctx, func(context.Context) error { return r.execute(task) })
		if err != nil {
			return err
		}
	}
	return ctx.Err()
}

// finish gives the tasks one last attempt. The storage may not respond during an
// outage, so finish returns when the shutdown time is used up in any case.
func (r *Recovery) finish(tasks ...*recoveryTask) {
	r.mu.Lock()
	if r.finishing == 0 {
		r.finishDeadline = time.Now().Add(r.shutdownTime)
	}
	r.finishing++
	ctx, cancel := context.WithDeadline(context.Background(), r.finishDeadline)
	r.mu.Unlock()
	defer cancel()

	_ = r.executeInBackground(ctx, func(ctx context.Context) error {
		for _, task := range tasks {
			if ctx.Err() != nil {
				break
			}
			if err := r.execute(task); err != nil {
				zap.L().Error("last attempt to recover the storage state failed",
					zap.Stringer("subject", task.subject), zap.Error(err))
			}
		}
		return nil
	})

	r.mu.Lock()
	defer r.mu.Unlock()
	r.finishing--
	if r.finishing == 0 {
		r.shutdownTime = max(0, time.Until(r.finishDeadline))
	}
	var left []string
	for _, task := range tasks {
		if slices.Contains(r.pending, task) {
			left = append(left, task.subject.String())
		}
	}
	if len(left) > 0 {
		zap.L().Error("storage state is not recovered before shutdown. Please check it and unlock it manually if needed.",
			zap.Int("count", len(left)), zap.Strings("first subjects", left[:min(len(left), 10)]))
	}
}
