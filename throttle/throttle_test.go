package throttle_test

import (
	"context"
	"embed"
	"errors"
	"io/fs"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lowaa/go-server-kit/db/dbtest"
	"github.com/lowaa/go-server-kit/db/engine"
	"github.com/lowaa/go-server-kit/db/migrations"
	"github.com/lowaa/go-server-kit/throttle"
)

var errInjected = errors.New("injected failure")

//go:embed testdata/migrations
var migrationsFS embed.FS

func testMigrations() fs.FS {
	sub, err := fs.Sub(migrationsFS, "testdata/migrations")
	if err != nil {
		panic(err)
	}
	return sub
}

func TestMain(m *testing.M) {
	dbtest.Main(m, testMigrations())
}

// clock is a time that only moves when a test moves it.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func newClock() *clock {
	return &clock{t: time.Date(2026, 3, 1, 9, 0, 0, 0, time.UTC)}
}

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

type recordingObserver struct {
	mu      sync.Mutex
	refused []string
}

func (o *recordingObserver) ThrottleRefused(action string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.refused = append(o.refused, action)
}

func newThrottle(t *testing.T, eng engine.Engine, c *clock, actions ...throttle.Action) *throttle.Throttle {
	t.Helper()
	th, err := throttle.New(eng, &throttle.Config{Actions: actions, Now: c.now})
	require.NoError(t, err)
	return th
}

func hourly(name string, limit int) throttle.Action {
	return throttle.Action{Name: name, Windows: []throttle.Window{{Limit: limit, Period: time.Hour}}}
}

// refusal is err as a *RefusedError, failing the test if it is not one.
func refusal(t *testing.T, err error) *throttle.RefusedError {
	t.Helper()
	var refused *throttle.RefusedError
	require.ErrorAs(t, err, &refused)
	return refused
}

// requireRefused is refusal for a test that checks only that err is one.
// It returns nothing because a *RefusedError is itself an error: errcheck
// reports one left unused.
func requireRefused(t *testing.T, err error) {
	t.Helper()
	var refused *throttle.RefusedError
	require.ErrorAs(t, err, &refused)
}

func countEvents(t *testing.T, q engine.Querier, action string) int {
	t.Helper()
	var n int
	require.NoError(t, q.QueryRowContext(context.Background(),
		`SELECT count(*) FROM global_action_throttle_events WHERE action = $1`, action).Scan(&n))
	return n
}

// txHooks instruments the transactions a Throttle opens, so a test can act
// at the points the throttle's guarantees depend on without sleeping.
type txHooks struct {
	// afterBegin runs once a transaction has begun, before it issues a
	// statement.
	afterBegin func(ctx context.Context)
	// beforeExec runs before each statement in a transaction; a non-nil
	// error fails the statement without reaching the database.
	beforeExec func(query string) error
}

type hookedEngine struct {
	engine.Engine
	hooks *txHooks
}

func (e *hookedEngine) BeginTx(ctx context.Context) (engine.Tx, error) {
	tx, err := e.Engine.BeginTx(ctx)
	if err != nil {
		return nil, err
	}
	if e.hooks.afterBegin != nil {
		e.hooks.afterBegin(ctx)
	}
	return &hookedTx{Tx: tx, hooks: e.hooks}, nil
}

type hookedTx struct {
	engine.Tx
	hooks *txHooks
}

func (x *hookedTx) ExecContext(ctx context.Context, query string, args ...any) (engine.Result, error) {
	if x.hooks.beforeExec != nil {
		if err := x.hooks.beforeExec(query); err != nil {
			return engine.Result{}, err
		}
	}
	return x.Tx.ExecContext(ctx, query, args...)
}

// overlapBarrier holds each transaction, once begun, until all n have: so
// every racer is inside its transaction before any takes a lock or reads a
// row, and the advisory lock is all that keeps them from over-admitting.
// Each racer holds a pooled connection while it waits, so n must not exceed
// what the pools hold between them (at least 4 each): more would deadlock.
func overlapBarrier(n int) func(context.Context) {
	var arrived sync.WaitGroup
	arrived.Add(n)
	return func(context.Context) {
		arrived.Done()
		arrived.Wait()
	}
}

// raceReservations runs racers reservations at once through the given pools,
// each wrapped so that its transactions overlap, and returns how many were
// admitted. Every other outcome must be a refusal.
func raceReservations(t *testing.T, pools []engine.Engine, c *clock, action throttle.Action, racers int, reserve func(*throttle.Throttle) error) int {
	t.Helper()
	hooks := &txHooks{afterBegin: overlapBarrier(racers)}
	replicas := make([]*throttle.Throttle, len(pools))
	for i, pool := range pools {
		replicas[i] = newThrottle(t, &hookedEngine{Engine: pool, hooks: hooks}, c, action)
	}

	results := make(chan error, racers)
	var wg sync.WaitGroup
	for i := range racers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results <- reserve(replicas[i%len(replicas)])
		}()
	}
	wg.Wait()
	close(results)

	allowed := 0
	for err := range results {
		if err == nil {
			allowed++
			continue
		}
		requireRefused(t, err)
	}
	return allowed
}

func TestLintGlobalTenantInvariants(t *testing.T) {
	assert.Empty(t, migrations.LintGlobalTenantInvariants(testMigrations()))
}

// The window slides: an attempt counts until exactly one period after it,
// and the refusal says how long until the oldest counted one ages out.
func TestReserve_SlidingWindow(t *testing.T) {
	c := newClock()
	th := newThrottle(t, dbtest.WithCommittedDB(t), c, hourly("upload", 3))
	ctx := context.Background()

	for range 3 {
		require.NoError(t, th.Reserve(ctx, "upload", "alice"))
		c.advance(10 * time.Minute)
	}

	refused := refusal(t, th.Reserve(ctx, "upload", "alice"))
	assert.Equal(t, "upload", refused.Action)
	assert.Equal(t, throttle.Window{Limit: 3, Period: time.Hour}, refused.Window)
	assert.Equal(t, 30*time.Minute, refused.RetryAfter, "the first attempt, 30 minutes ago, ages out in 30 more")

	c.advance(30*time.Minute - time.Microsecond)
	requireRefused(t, th.Reserve(ctx, "upload", "alice"))
	c.advance(time.Microsecond)
	require.NoError(t, th.Reserve(ctx, "upload", "alice"), "the first attempt is now exactly an hour old")
}

// An attempt must fit every window; the refusal names the window that
// frees up last.
func TestReserve_EveryWindowMustHaveRoom(t *testing.T) {
	c := newClock()
	th := newThrottle(t, dbtest.WithCommittedDB(t), c, throttle.Action{Name: "llm", Windows: []throttle.Window{
		{Limit: 2, Period: time.Hour},
		{Limit: 4, Period: 24 * time.Hour},
	}})
	ctx := context.Background()

	require.NoError(t, th.Reserve(ctx, "llm", "alice")) // t+0
	c.advance(time.Minute)
	require.NoError(t, th.Reserve(ctx, "llm", "alice")) // t+1m

	refused := refusal(t, th.Reserve(ctx, "llm", "alice"))
	assert.Equal(t, time.Hour, refused.Window.Period, "only the hourly window is full")
	assert.Equal(t, 59*time.Minute, refused.RetryAfter)

	c.advance(time.Hour)
	require.NoError(t, th.Reserve(ctx, "llm", "alice")) // t+61m
	c.advance(time.Minute)
	require.NoError(t, th.Reserve(ctx, "llm", "alice")) // t+62m

	refused = refusal(t, th.Reserve(ctx, "llm", "alice"))
	assert.Equal(t, 24*time.Hour, refused.Window.Period, "both are full; the daily one frees up last")
	assert.Equal(t, 24*time.Hour-62*time.Minute, refused.RetryAfter)

	c.advance(time.Hour) // t+122m
	refused = refusal(t, th.Reserve(ctx, "llm", "alice"))
	assert.Equal(t, 24*time.Hour, refused.Window.Period, "the hourly window has room, the daily one is full")
	assert.Equal(t, 24*time.Hour-122*time.Minute, refused.RetryAfter)
}

// A refused attempt is not counted, so one who keeps trying regains
// attempts as their earlier ones age out.
func TestReserve_RefusalsAreNotCounted(t *testing.T) {
	c := newClock()
	eng := dbtest.WithCommittedDB(t)
	th := newThrottle(t, eng, c, hourly("upload", 1))
	ctx := context.Background()

	require.NoError(t, th.Reserve(ctx, "upload", "alice"))
	for range 5 {
		c.advance(10 * time.Minute)
		requireRefused(t, th.Reserve(ctx, "upload", "alice"))
	}
	assert.Equal(t, 1, countEvents(t, eng, "upload"))
	c.advance(10 * time.Minute)
	require.NoError(t, th.Reserve(ctx, "upload", "alice"))
}

func TestReserve_SubjectsAndActionsAreSeparate(t *testing.T) {
	c := newClock()
	th := newThrottle(t, dbtest.WithCommittedDB(t), c, hourly("upload", 1), hourly("llm", 1))
	ctx := context.Background()

	require.NoError(t, th.Reserve(ctx, "upload", "alice"))
	requireRefused(t, th.Reserve(ctx, "upload", "alice"))
	require.NoError(t, th.Reserve(ctx, "upload", "bob"), "alice's uploads are not bob's")
	require.NoError(t, th.Reserve(ctx, "llm", "alice"), "alice's uploads are not her llm calls")
}

func TestReserve_TellsTheObserverOfRefusals(t *testing.T) {
	obs := &recordingObserver{}
	th, err := throttle.New(dbtest.WithCommittedDB(t), &throttle.Config{
		Actions: []throttle.Action{hourly("upload", 1)}, Now: newClock().now, Observer: obs,
	})
	require.NoError(t, err)
	ctx := context.Background()

	require.NoError(t, th.Reserve(ctx, "upload", "alice"))
	requireRefused(t, th.Reserve(ctx, "upload", "alice"))
	assert.Equal(t, []string{"upload"}, obs.refused)
}

func TestReserve_RefusesAnUnknownAction(t *testing.T) {
	th := newThrottle(t, dbtest.WithCommittedDB(t), newClock(), hourly("upload", 1))
	err := th.Reserve(context.Background(), "uplaod", "alice")
	require.Error(t, err)
	var refused *throttle.RefusedError
	assert.False(t, errors.As(err, &refused), "a typo is a bug, not a rate limit")
}

// A reservation prunes, at most once per SweepEvery, each action's events
// older than that action's longest window -- and nothing younger.
func TestReserve_PrunesAgedOutEvents(t *testing.T) {
	c := newClock()
	eng := dbtest.WithCommittedDB(t)
	th, err := throttle.New(eng, &throttle.Config{
		Actions: []throttle.Action{
			hourly("short", 10),
			{Name: "long", Windows: []throttle.Window{{Limit: 10, Period: 24 * time.Hour}}},
		},
		Now:        c.now,
		SweepEvery: 10 * time.Minute,
	})
	require.NoError(t, err)
	ctx := context.Background()

	// t+0: the first reservation sweeps an empty table, starting the
	// interval.
	require.NoError(t, th.Reserve(ctx, "short", "alice"))
	require.NoError(t, th.Reserve(ctx, "long", "alice"))

	c.advance(55 * time.Minute) // t+55m
	require.NoError(t, th.Reserve(ctx, "short", "bob"))
	assert.Equal(t, 2, countEvents(t, eng, "short"), "the sweep is due, but alice's is inside the hour")

	c.advance(10 * time.Minute) // t+65m
	require.NoError(t, th.Reserve(ctx, "short", "carol"))
	assert.Equal(t, 2, countEvents(t, eng, "short"), "alice's has aged out and gone: bob's and carol's are left")
	assert.Equal(t, 1, countEvents(t, eng, "long"), "a day's window keeps an hour-old event")

	c.advance(55 * time.Minute) // t+120m
	require.NoError(t, th.Reserve(ctx, "short", "dave"))
	assert.Equal(t, 2, countEvents(t, eng, "short"), "bob's has gone: carol's and dave's are left")

	c.advance(5 * time.Minute) // t+125m
	require.NoError(t, th.Reserve(ctx, "short", "erin"))
	assert.Equal(t, 3, countEvents(t, eng, "short"), "carol's has aged out, but the last sweep was 5 minutes ago")

	c.advance(5 * time.Minute) // t+130m
	require.NoError(t, th.Reserve(ctx, "short", "frank"))
	assert.Equal(t, 3, countEvents(t, eng, "short"), "carol's has gone: dave's, erin's and frank's are left")
}

// Two replicas racing for one subject's last slots, through two pools on
// the same database: exactly the limit gets in, however the reservations
// interleave. Without the advisory lock, read committed lets racers each
// count the same rows and all insert.
func TestReserve_RacingReplicasNeverOverAdmit(t *testing.T) {
	const limit, racers, rounds = 5, 8, 5
	c := newClock()
	first := dbtest.WithCommittedDB(t)
	second := engine.NewPostgres(first.ConnString())
	require.NoError(t, second.Connect(context.Background()))
	t.Cleanup(func() { _ = second.Close() })

	for round := range rounds {
		subject := "alice-" + string(rune('a'+round))
		allowed := raceReservations(t, []engine.Engine{first, second}, c, hourly("upload", limit), racers,
			func(th *throttle.Throttle) error { return th.Reserve(context.Background(), "upload", subject) })
		assert.Equal(t, limit, allowed, "round %d", round)
	}
	assert.Equal(t, limit*rounds, countEvents(t, first, "upload"))
}

func reserveUnits(th *throttle.Throttle, action, subject string, units int) error {
	return th.ReserveRequest(context.Background(), &throttle.Request{Action: action, Subject: subject, Units: units})
}

// A reservation of several units fits only if all of them do: one that
// would go over is refused whole and records nothing, and its refusal
// says when enough will have aged out for all of them.
func TestReserveRequest_CountsEveryUnitOrNone(t *testing.T) {
	c := newClock()
	eng := dbtest.WithCommittedDB(t)
	th := newThrottle(t, eng, c, hourly("read", 5))

	require.NoError(t, reserveUnits(th, "read", "alice", 2)) // t+0
	c.advance(10 * time.Minute)
	require.NoError(t, reserveUnits(th, "read", "alice", 2)) // t+10m
	c.advance(10 * time.Minute)                              // t+20m

	refused := refusal(t, reserveUnits(th, "read", "alice", 2))
	assert.False(t, refused.TooLarge)
	assert.Equal(t, 40*time.Minute, refused.RetryAfter, "both of t+0's must age out to make room for two")
	assert.Equal(t, 4, countEvents(t, eng, "read"), "the refused pair recorded neither unit")

	require.NoError(t, reserveUnits(th, "read", "alice", 1), "the one unit left still fits")
	assert.Equal(t, 5, countEvents(t, eng, "read"))
	requireRefused(t, th.Reserve(context.Background(), "read", "alice"))

	c.advance(40 * time.Minute) // t+60m: t+0's pair has aged out
	require.NoError(t, reserveUnits(th, "read", "alice", 2))
	requireRefused(t, reserveUnits(th, "read", "alice", 1))
}

// Units count against every window: a daily one fills even while the
// hourly one keeps freeing up.
func TestReserveRequest_UnitsCountAgainstEveryWindow(t *testing.T) {
	c := newClock()
	th := newThrottle(t, dbtest.WithCommittedDB(t), c, throttle.Action{Name: "read", Windows: []throttle.Window{
		{Limit: 4, Period: time.Hour},
		{Limit: 6, Period: 24 * time.Hour},
	}})

	require.NoError(t, reserveUnits(th, "read", "alice", 4)) // t+0
	c.advance(time.Hour)
	require.NoError(t, reserveUnits(th, "read", "alice", 2)) // t+1h

	refused := refusal(t, reserveUnits(th, "read", "alice", 1))
	assert.Equal(t, 24*time.Hour, refused.Window.Period, "the hourly window has room for 2 more, the daily none")
	assert.Equal(t, 23*time.Hour, refused.RetryAfter)
}

// More units than a window's whole limit can never fit: refused at once,
// with no wait to suggest, and nothing recorded.
func TestReserveRequest_RefusesMoreThanAWholeWindow(t *testing.T) {
	obs := &recordingObserver{}
	eng := dbtest.WithCommittedDB(t)
	th, err := throttle.New(eng, &throttle.Config{
		Actions: []throttle.Action{hourly("read", 3)}, Now: newClock().now, Observer: obs,
	})
	require.NoError(t, err)

	refused := refusal(t, reserveUnits(th, "read", "alice", 4))
	assert.True(t, refused.TooLarge)
	assert.Zero(t, refused.RetryAfter)
	assert.Equal(t, throttle.Window{Limit: 3, Period: time.Hour}, refused.Window)
	assert.Equal(t, []string{"read"}, obs.refused)
	assert.Equal(t, 0, countEvents(t, eng, "read"))
	require.NoError(t, reserveUnits(th, "read", "alice", 3), "a whole window's worth fits")
}

func TestReserveRequest_RefusesFewerThanOneUnit(t *testing.T) {
	th := newThrottle(t, dbtest.WithCommittedDB(t), newClock(), hourly("read", 3))
	for _, units := range []int{0, -1} {
		err := reserveUnits(th, "read", "alice", units)
		require.Error(t, err)
		var refused *throttle.RefusedError
		assert.False(t, errors.As(err, &refused), "units %d is a bug, not a rate limit", units)
	}
}

// A request's own windows replace the action's -- one subject's allowance,
// say -- counting the same events.
func TestReserveRequest_OwnWindowsReplaceTheActions(t *testing.T) {
	c := newClock()
	th := newThrottle(t, dbtest.WithCommittedDB(t), c, throttle.Action{Name: "read", Windows: []throttle.Window{
		{Limit: 10, Period: time.Hour},
		{Limit: 20, Period: 24 * time.Hour},
	}})
	ctx := context.Background()
	small := []throttle.Window{{Limit: 2, Period: time.Hour}}

	require.NoError(t, th.ReserveRequest(ctx, &throttle.Request{Action: "read", Subject: "alice", Units: 2, Windows: small}))
	refused := refusal(t, th.ReserveRequest(ctx, &throttle.Request{Action: "read", Subject: "alice", Units: 1, Windows: small}))
	assert.Equal(t, small[0], refused.Window)
	require.NoError(t, th.Reserve(ctx, "read", "alice"), "the configured allowance still has room for alice")
	require.NoError(t, th.ReserveRequest(ctx, &throttle.Request{Action: "read", Subject: "bob", Units: 2, Windows: small}),
		"bob's allowance is his own")

	// Replaced, not intersected: a wider allowance admits what the
	// configured windows would refuse.
	wide := []throttle.Window{{Limit: 100, Period: time.Hour}}
	require.NoError(t, th.ReserveRequest(ctx, &throttle.Request{Action: "read", Subject: "carol", Units: 15, Windows: wide}))
	requireRefused(t, th.Reserve(ctx, "read", "carol"))
}

// A request's window may not outlast the action's configured ones, which
// are how long the sweep keeps events; nor may it switch the throttle off.
func TestReserveRequest_RefusesWindowsThatWouldNotLimit(t *testing.T) {
	th := newThrottle(t, dbtest.WithCommittedDB(t), newClock(), throttle.Action{Name: "read", Windows: []throttle.Window{
		{Limit: 10, Period: time.Hour},
		{Limit: 20, Period: 24 * time.Hour},
	}})
	cases := map[string][]throttle.Window{
		"longer than kept": {{Limit: 30, Period: 48 * time.Hour}},
		"empty":            {},
		"zero limit":       {{Limit: 0, Period: time.Hour}},
		"zero period":      {{Limit: 1}},
	}
	for name, windows := range cases {
		t.Run(name, func(t *testing.T) {
			err := th.ReserveRequest(context.Background(), &throttle.Request{Action: "read", Subject: "alice", Units: 1, Windows: windows})
			require.Error(t, err)
			var refused *throttle.RefusedError
			assert.False(t, errors.As(err, &refused), "a bad allowance is a bug, not a rate limit")
		})
	}
}

// Racers each wanting several units, through two replicas: never more
// units than the limit get in, and a racer is admitted whole or not at all
// -- here a limit of 7 fits three 2-unit racers, so exactly 3 get in and
// 6 units are recorded.
func TestReserveRequest_RacingMultiUnitReservationsNeverOverAdmit(t *testing.T) {
	const limit, units, racers, rounds = 7, 2, 8, 5
	c := newClock()
	first := dbtest.WithCommittedDB(t)
	second := engine.NewPostgres(first.ConnString())
	require.NoError(t, second.Connect(context.Background()))
	t.Cleanup(func() { _ = second.Close() })

	for round := range rounds {
		subject := "alice-" + string(rune('a'+round))
		allowed := raceReservations(t, []engine.Engine{first, second}, c, hourly("read", limit), racers,
			func(th *throttle.Throttle) error { return reserveUnits(th, "read", subject, units) })
		assert.Equal(t, limit/units, allowed, "round %d", round)
	}
	assert.Equal(t, (limit/units)*units*rounds, countEvents(t, first, "read"))
}

// Outside tests the time is the database's, shared by every replica: the
// event recorded is stamped with it, and a refusal counts from it.
func TestReserve_UsesTheDatabaseClockByDefault(t *testing.T) {
	eng := dbtest.WithCommittedDB(t)
	th, err := throttle.New(eng, &throttle.Config{Actions: []throttle.Action{hourly("upload", 1)}})
	require.NoError(t, err)
	ctx := context.Background()

	var before, after time.Time
	require.NoError(t, eng.QueryRowContext(ctx, `SELECT clock_timestamp()`).Scan(&before))
	require.NoError(t, th.Reserve(ctx, "upload", "alice"))
	require.NoError(t, eng.QueryRowContext(ctx, `SELECT clock_timestamp()`).Scan(&after))

	var at time.Time
	require.NoError(t, eng.QueryRowContext(ctx,
		`SELECT at FROM global_action_throttle_events WHERE action = 'upload'`).Scan(&at))
	assert.False(t, at.Before(before) || at.After(after), "recorded %s, outside the database's %s..%s", at, before, after)

	refused := refusal(t, th.Reserve(ctx, "upload", "alice"))
	assert.LessOrEqual(t, refused.RetryAfter, time.Hour)
	assert.Greater(t, refused.RetryAfter, time.Hour-time.Minute)
}

// A database that cannot be reached is an error, never an allowance.
func TestReserve_FailsClosed(t *testing.T) {
	eng := engine.NewPostgres(dbtest.WithCommittedDB(t).ConnString())
	require.NoError(t, eng.Connect(context.Background()))
	require.NoError(t, eng.Close())
	th := newThrottle(t, eng, newClock(), hourly("upload", 1))

	err := th.Reserve(context.Background(), "upload", "alice")
	require.Error(t, err)
	var refused *throttle.RefusedError
	assert.False(t, errors.As(err, &refused), "an outage is not a rate limit")
}

// A failure inside the transaction, after it has begun, is an error and
// never an allowance: nothing is recorded and no reservation reports
// success.
func TestReserve_FailsClosedInsideTheTransaction(t *testing.T) {
	cases := map[string]struct {
		hooks func(cancel context.CancelFunc) *txHooks
	}{
		"request cancelled after begin": {hooks: func(cancel context.CancelFunc) *txHooks {
			return &txHooks{afterBegin: func(context.Context) { cancel() }}
		}},
		"insert fails after the count passed": {hooks: func(context.CancelFunc) *txHooks {
			return &txHooks{beforeExec: func(query string) error {
				if strings.Contains(query, "INSERT INTO global_action_throttle_events") {
					return errInjected
				}
				return nil
			}}
		}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			eng := dbtest.WithCommittedDB(t)
			ctx, cancel := context.WithCancel(context.Background())
			t.Cleanup(cancel)
			hooks := tc.hooks(cancel)
			th := newThrottle(t, &hookedEngine{Engine: eng, hooks: hooks}, newClock(), hourly("upload", 1))

			err := th.Reserve(ctx, "upload", "alice")
			require.Error(t, err)
			var refused *throttle.RefusedError
			assert.False(t, errors.As(err, &refused), "a failure is not a rate limit")

			assert.Equal(t, 0, countEvents(t, eng, "upload"), "the failed reservation recorded nothing")
			hooks.afterBegin, hooks.beforeExec = nil, nil
			require.NoError(t, th.Reserve(context.Background(), "upload", "alice"),
				"the failed transaction rolled back, leaving the slot and the lock free")
		})
	}
}

func TestNew_RefusesAConfigThatWouldNotLimit(t *testing.T) {
	cases := map[string][]throttle.Action{
		"no name":         {{Windows: []throttle.Window{{Limit: 1, Period: time.Hour}}}},
		"no windows":      {{Name: "upload"}},
		"zero limit":      {{Name: "upload", Windows: []throttle.Window{{Limit: 0, Period: time.Hour}}}},
		"negative period": {{Name: "upload", Windows: []throttle.Window{{Limit: 1, Period: -time.Hour}}}},
		"duplicate":       {hourly("upload", 1), hourly("upload", 2)},
	}
	for name, actions := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := throttle.New(nil, &throttle.Config{Actions: actions})
			assert.Error(t, err)
		})
	}
}
