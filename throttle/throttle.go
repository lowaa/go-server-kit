// Package throttle bounds how often one subject -- a user, say -- may take
// an action, with the count kept in Postgres so every replica of a service
// shares one allowance per subject and a restart forgets nothing.
//
// The events live in the service's own schema, in a global table it
// creates (global: an allowance belongs to the subject, wherever it acts,
// and is checked before any tenant is known):
//
//	CREATE TABLE global_action_throttle_events (
//	    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
//	    action text NOT NULL,
//	    subject text NOT NULL,
//	    at timestamptz NOT NULL
//	);
//	CREATE INDEX global_action_throttle_events_subject_idx
//	    ON global_action_throttle_events (action, subject, at);
//	CREATE INDEX global_action_throttle_events_sweep_idx
//	    ON global_action_throttle_events (action, at);
package throttle

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/lowaa/go-server-kit/db/engine"
)

// DefaultSweepEvery is how often, at most, one process prunes events that
// have aged out of every window.
const DefaultSweepEvery = 10 * time.Minute

// sweepTimeout bounds the prune a reservation triggers, which outlives the
// request that triggered it.
const sweepTimeout = 30 * time.Second

// Window allows up to Limit attempts in any sliding Period.
type Window struct {
	Limit  int
	Period time.Duration
}

// Action is one thing a subject may do, and the windows that bound it.
// An attempt has to fit every window to be allowed -- 100 an hour and 300
// a day, say.
type Action struct {
	Name    string
	Windows []Window
}

// Observer is what a Throttle reports to, by action name.
type Observer interface {
	ThrottleRefused(action string)
}

type nopObserver struct{}

func (nopObserver) ThrottleRefused(string) {}

// Config configures a Throttle.
type Config struct {
	Actions []Action
	// Logger gets a line per refusal and a warning when a prune fails;
	// nil discards them.
	Logger slog.Handler
	// Observer is told of every refusal, for metrics; nil tells nobody.
	Observer Observer
	// SweepEvery is how often, at most, this process prunes aged-out
	// events; 0 means DefaultSweepEvery.
	SweepEvery time.Duration
	// Now is for tests; nil means the database's clock.
	Now func() time.Time
}

// Request is one reservation: Units attempts at Action by Subject, all
// allowed and recorded together or none of them.
type Request struct {
	Action  string
	Subject string
	// Units is how many attempts the reservation counts as -- one per page
	// of a document a paid model will read, say. It must be at least 1.
	Units int
	// Windows, when set, bound this reservation in place of the action's
	// configured windows: a subject's own allowance, say. No Period may be
	// longer than the action's longest configured window, which is as long
	// as the sweep keeps events -- a longer one would count events already
	// pruned, and admit more than it allows.
	Windows []Window
}

// RefusedError is a reservation refused because it would exceed one of
// the action's windows.
type RefusedError struct {
	Action string
	// Window is the window that refused it -- of several full ones, the
	// one that frees up last.
	Window Window
	// RetryAfter is how long until the reservation would fit every window.
	// Zero when TooLarge.
	RetryAfter time.Duration
	// TooLarge is a reservation of more units than Window's whole limit:
	// no wait will make it fit.
	TooLarge bool
}

func (e *RefusedError) Error() string {
	if e.TooLarge {
		return fmt.Sprintf("throttle: %s refused: more than the limit of %d per %s at once",
			e.Action, e.Window.Limit, e.Window.Period)
	}
	return fmt.Sprintf("throttle: %s refused: limit %d per %s reached, retry after %s",
		e.Action, e.Window.Limit, e.Window.Period, e.RetryAfter)
}

// Throttle reserves attempts at actions, per subject.
type Throttle struct {
	eng     engine.Engine
	actions map[string]*action
	// now is nil outside tests: the time comes from the database, the one
	// clock every replica shares. Each replica's own would let one running
	// fast see another's recent events as aged out, and admit extra.
	now        func() time.Time
	logger     *slog.Logger
	observer   Observer
	sweepEvery time.Duration

	mu        sync.Mutex
	lastSweep time.Time
}

type action struct {
	name string
	// bounds are the configured windows; their longest period is also how
	// long the sweep keeps the action's events.
	bounds *bounds
}

// bounds are the windows one reservation must fit.
type bounds struct {
	windows []Window
	longest time.Duration
	// mostLimit is the largest limit of any window: no window ever needs
	// to look further back than that many events.
	mostLimit int
}

// New refuses an action with no name, no windows, or a limit or period
// that is not positive -- each would quietly switch the throttle off.
func New(eng engine.Engine, cfg *Config) (*Throttle, error) {
	actions := make(map[string]*action, len(cfg.Actions))
	for _, a := range cfg.Actions {
		compiled, err := compile(a)
		if err != nil {
			return nil, err
		}
		if _, dup := actions[a.Name]; dup {
			return nil, fmt.Errorf("throttle: action %q configured twice", a.Name)
		}
		actions[a.Name] = compiled
	}
	logHandler := cfg.Logger
	if logHandler == nil {
		logHandler = slog.DiscardHandler
	}
	observer := cfg.Observer
	if observer == nil {
		observer = nopObserver{}
	}
	sweepEvery := cfg.SweepEvery
	if sweepEvery <= 0 {
		sweepEvery = DefaultSweepEvery
	}
	return &Throttle{
		eng:        eng,
		actions:    actions,
		now:        cfg.Now,
		logger:     slog.New(logHandler),
		observer:   observer,
		sweepEvery: sweepEvery,
	}, nil
}

func compile(a Action) (*action, error) {
	if a.Name == "" {
		return nil, errors.New("throttle: action has no name")
	}
	b, err := compileBounds(a.Name, a.Windows)
	if err != nil {
		return nil, err
	}
	return &action{name: a.Name, bounds: b}, nil
}

func compileBounds(name string, windows []Window) (*bounds, error) {
	if len(windows) == 0 {
		return nil, fmt.Errorf("throttle: action %q has no windows", name)
	}
	b := &bounds{windows: append([]Window(nil), windows...)}
	for _, w := range windows {
		if w.Limit <= 0 || w.Period <= 0 {
			return nil, fmt.Errorf("throttle: action %q: limit and period must be positive, got %d per %s", name, w.Limit, w.Period)
		}
		b.longest = max(b.longest, w.Period)
		b.mostLimit = max(b.mostLimit, w.Limit)
	}
	return b, nil
}

// boundsFor is the windows req must fit: its own, when it brings them,
// else its action's.
func (a *action) boundsFor(req *Request) (*bounds, error) {
	if req.Windows == nil {
		return a.bounds, nil
	}
	b, err := compileBounds(a.name, req.Windows)
	if err != nil {
		return nil, err
	}
	if b.longest > a.bounds.longest {
		return nil, fmt.Errorf("throttle: action %q: a window of %s is longer than the %s its events are kept",
			a.name, b.longest, a.bounds.longest)
	}
	return b, nil
}

// Reserve records an attempt at actionName by subject, or returns a
// *RefusedError if the attempt would not fit one of the action's windows.
// Call it before the work it guards, so a slow or failing attempt still
// counts and cannot be retried around the limit. A refused attempt is not
// recorded: a subject who backs off regains attempts as their earlier ones
// age out, however long they kept trying.
//
// Any other error -- the database being unreachable, say -- means the
// attempt was not allowed, and a caller should refuse the work rather than
// do it unthrottled. It may still have been recorded (a commit whose
// acknowledgement was lost), so retrying it can cost the subject an extra
// attempt: counting one too many is the side to err on.
func (t *Throttle) Reserve(ctx context.Context, actionName, subject string) error {
	return t.ReserveRequest(ctx, &Request{Action: actionName, Subject: subject, Units: 1})
}

// ReserveRequest is Reserve for req.Units attempts at once, against
// req.Windows when it brings its own: either every unit fits every window
// and all are recorded, or the reservation is refused and none are.
func (t *Throttle) ReserveRequest(ctx context.Context, req *Request) error {
	a, ok := t.actions[req.Action]
	if !ok {
		return fmt.Errorf("throttle: unknown action %q", req.Action)
	}
	if req.Units < 1 {
		return fmt.Errorf("throttle: action %q: units must be at least 1, got %d", a.name, req.Units)
	}
	b, err := a.boundsFor(req)
	if err != nil {
		return err
	}

	// One too large ever to fit is refused before the database is asked:
	// with no events at all, that is the only refusal check can give.
	refused := b.check(a.name, nil, req.Units, time.Time{})
	var now time.Time
	if refused == nil {
		if now, refused, err = t.reserve(ctx, a.name, b, req.Subject, req.Units); err != nil {
			return err
		}
	}
	if refused != nil {
		t.observer.ThrottleRefused(a.name)
		t.logger.InfoContext(ctx, "action throttled",
			"action", a.name, "subject", req.Subject, "units", req.Units, "limit", refused.Window.Limit,
			"period", refused.Window.Period, "retry_after", refused.RetryAfter, "too_large", refused.TooLarge)
		return refused
	}
	t.maybeSweep(ctx, now)
	return nil
}

// reserve is Reserve's transaction. The advisory lock serializes every
// reservation for one (action, subject), across every connection to the
// database -- and so every replica -- until the transaction ends: without
// it, two racing for the last slot would each count the same events, each
// see room, and both insert. Unrelated pairs whose hashes collide merely
// wait for each other.
//
// The units are one row each, all stamped with the same time and inserted
// by one statement in the transaction that checked them: they are recorded
// together or, refused or failed, not at all.
func (t *Throttle) reserve(ctx context.Context, name string, b *bounds, subject string, units int) (now time.Time, refused *RefusedError, err error) {
	tx, err := t.eng.BeginTx(ctx)
	if err != nil {
		return now, nil, fmt.Errorf("throttle: begin: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback(context.WithoutCancel(ctx))
		}
	}()

	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtext($1), hashtext($2))`, name, subject); err != nil {
		return now, nil, fmt.Errorf("throttle: lock %s: %w", name, err)
	}
	if now, err = t.clock(ctx, tx); err != nil {
		return now, nil, err
	}
	recent, err := t.recent(ctx, tx, name, b, subject, now)
	if err != nil {
		return now, nil, err
	}
	if refused := b.check(name, recent, units, now); refused != nil {
		return now, refused, nil
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO global_action_throttle_events (action, subject, at)
		SELECT $1, $2, $3 FROM generate_series(1, $4::int)`,
		name, subject, now, units); err != nil {
		return now, nil, fmt.Errorf("throttle: record %s: %w", name, err)
	}
	if err := tx.Commit(ctx); err != nil {
		return now, nil, fmt.Errorf("throttle: commit %s: %w", name, err)
	}
	committed = true
	return now, nil, nil
}

// clock is the time a reservation counts back from and records. Read
// after the lock is taken: clock_timestamp, not now(), which is when the
// transaction began -- possibly before a wait for the lock, and so before
// the event its holder just recorded. Postgres keeps microseconds; a test
// clock is truncated to match, so the time compared is the time stored.
func (t *Throttle) clock(ctx context.Context, q engine.Querier) (time.Time, error) {
	if t.now != nil {
		return t.now().UTC().Truncate(time.Microsecond), nil
	}
	var now time.Time
	if err := q.QueryRowContext(ctx, `SELECT clock_timestamp()`).Scan(&now); err != nil {
		return now, fmt.Errorf("throttle: read clock: %w", err)
	}
	return now.UTC(), nil
}

// recent is the subject's events inside the longest window, newest
// first, and no more of them than the largest limit -- all any window's
// check needs.
func (t *Throttle) recent(ctx context.Context, q engine.Querier, name string, b *bounds, subject string, now time.Time) ([]time.Time, error) {
	rows, err := q.QueryContext(ctx, `
		SELECT at FROM global_action_throttle_events
		WHERE action = $1 AND subject = $2 AND at > $3
		ORDER BY at DESC
		LIMIT $4`, name, subject, now.Add(-b.longest), b.mostLimit)
	if err != nil {
		return nil, fmt.Errorf("throttle: count %s: %w", name, err)
	}
	defer rows.Close()
	var recent []time.Time
	for rows.Next() {
		var at time.Time
		if err := rows.Scan(&at); err != nil {
			return nil, fmt.Errorf("throttle: count %s: %w", name, err)
		}
		recent = append(recent, at)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("throttle: count %s: %w", name, err)
	}
	return recent, nil
}

// check refuses units attempts at now that one of b's windows has no room
// for, given the subject's recent events newest first. A window of Limit L
// has room for n more while its (L-n+1)-th newest event is outside it, and
// has room again once that event ages out -- every event newer than it is
// one of the L-n left. n > L never fits.
func (b *bounds) check(name string, recent []time.Time, units int, now time.Time) *RefusedError {
	var refused *RefusedError
	for _, w := range b.windows {
		keep := w.Limit - units
		if keep < 0 {
			return &RefusedError{Action: name, Window: w, TooLarge: true}
		}
		if len(recent) <= keep {
			continue
		}
		oldestCounted := recent[keep]
		if !oldestCounted.After(now.Add(-w.Period)) {
			continue
		}
		retryAfter := oldestCounted.Add(w.Period).Sub(now)
		if refused == nil || retryAfter > refused.RetryAfter {
			refused = &RefusedError{Action: name, Window: w, RetryAfter: retryAfter}
		}
	}
	return refused
}

// maybeSweep prunes every action's events that have aged out of its
// longest window, at most once per sweepEvery in this process. Reservations
// are what drive it, so the table needs no scheduled job of its own, and
// it can only grow while reservations are happening to prune it. The
// reservation has already committed: a failed prune is logged, not
// returned, and simply waits for the next one.
func (t *Throttle) maybeSweep(ctx context.Context, now time.Time) {
	t.mu.Lock()
	due := t.lastSweep.IsZero() || now.Sub(t.lastSweep) >= t.sweepEvery
	if due {
		t.lastSweep = now
	}
	t.mu.Unlock()
	if !due {
		return
	}

	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), sweepTimeout)
	defer cancel()
	for _, a := range t.actions {
		if _, err := t.eng.ExecContext(ctx,
			`DELETE FROM global_action_throttle_events WHERE action = $1 AND at <= $2`,
			a.name, now.Add(-a.bounds.longest)); err != nil {
			t.logger.WarnContext(ctx, "throttle prune failed", "action", a.name, "err", err)
		}
	}
}
