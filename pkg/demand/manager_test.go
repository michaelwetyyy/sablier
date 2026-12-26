package demand

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"gotest.tools/v3/assert"
)

type fakeSource struct {
	active bool
	err    error
}

func (f fakeSource) Active(context.Context) (bool, error) { return f.active, f.err }

type pokeCall struct {
	target   TargetConfig
	duration time.Duration
}

type fakePoker struct {
	mu    sync.Mutex
	calls []pokeCall
}

func (f *fakePoker) Poke(_ context.Context, target TargetConfig, duration time.Duration) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, pokeCall{target: target, duration: duration})
	return nil
}

func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func TestManagerReconcile(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name          string
		source        Source
		failurePolicy string
		wantPokes     int
	}{
		{name: "active renews", source: fakeSource{active: true}, failurePolicy: FailurePolicyAwake, wantPokes: 1},
		{name: "idle expires naturally", source: fakeSource{}, failurePolicy: FailurePolicyAwake, wantPokes: 0},
		{name: "source error fails awake", source: fakeSource{err: errors.New("down")}, failurePolicy: FailurePolicyAwake, wantPokes: 1},
		{name: "source timeout while manager is live", source: fakeSource{err: context.DeadlineExceeded}, failurePolicy: FailurePolicyAwake, wantPokes: 1},
		{name: "source error can ignore", source: fakeSource{err: errors.New("down")}, failurePolicy: FailurePolicyIgnore, wantPokes: 0},
		{name: "last-known fails awake before first success", source: fakeSource{err: errors.New("down")}, failurePolicy: FailurePolicyLastKnown, wantPokes: 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			poker := &fakePoker{}
			manager := NewManagerWithSources(time.Second, poker, []NamedSource{{
				Config: SourceConfig{Name: "test", Type: "test", FailurePolicy: tc.failurePolicy, IdleAfter: 10 * time.Minute, Target: TargetConfig{Group: "target"}},
				Source: tc.source,
			}}, testLogger())
			manager.reconcile(t.Context(), manager.sources[0])
			assert.Equal(t, len(poker.calls), tc.wantPokes)
			if tc.wantPokes == 1 {
				assert.Equal(t, poker.calls[0].duration, 10*time.Minute)
				assert.Equal(t, poker.calls[0].target.Group, "target")
			}
		})
	}
}

func TestManagerLastKnownPolicyPreservesSuccessfulState(t *testing.T) {
	t.Parallel()

	poker := &fakePoker{}
	manager := NewManagerWithSources(time.Second, poker, []NamedSource{{
		Config: SourceConfig{
			Name: "test", Type: "test", FailurePolicy: FailurePolicyLastKnown,
			IdleAfter: 10 * time.Minute, Target: TargetConfig{Group: "target"},
		},
		Source: fakeSource{active: true},
	}}, testLogger())

	// A successful active observation establishes last-known=active.
	manager.reconcile(t.Context(), manager.sources[0])
	assert.Equal(t, len(poker.calls), 1)

	// A source outage while last-known=active keeps renewing the session.
	manager.sources[0].Source = fakeSource{err: errors.New("down")}
	manager.reconcile(t.Context(), manager.sources[0])
	assert.Equal(t, len(poker.calls), 2)

	// A successful idle observation establishes last-known=idle and does not poke.
	manager.sources[0].Source = fakeSource{active: false}
	manager.reconcile(t.Context(), manager.sources[0])
	assert.Equal(t, len(poker.calls), 2)

	// A later outage while last-known=idle preserves the idle countdown.
	manager.sources[0].Source = fakeSource{err: errors.New("down")}
	manager.reconcile(t.Context(), manager.sources[0])
	assert.Equal(t, len(poker.calls), 2)
}

func TestManagerSharedTargetKeepsDemandFromAnySource(t *testing.T) {
	t.Parallel()
	poker := &fakePoker{}
	target := TargetConfig{Group: "shared-workers"}
	sources := []NamedSource{
		{Config: SourceConfig{Name: "active-repository", FailurePolicy: FailurePolicyLastKnown, IdleAfter: time.Minute, Target: target}, Source: fakeSource{active: true}},
		{Config: SourceConfig{Name: "idle-repository", FailurePolicy: FailurePolicyLastKnown, IdleAfter: time.Minute, Target: target}, Source: fakeSource{}},
	}
	manager := NewManagerWithSources(time.Second, poker, sources, testLogger())
	manager.reconcile(t.Context(), sources[0])
	manager.reconcile(t.Context(), sources[1])
	assert.Equal(t, len(poker.calls), 1)
	assert.Equal(t, poker.calls[0].target.Group, target.Group)
	// An idle peer does not overwrite the active source's last-known state.
	sources[0].Source = fakeSource{err: errors.New("unavailable")}
	manager.reconcile(t.Context(), sources[0])
	assert.Equal(t, len(poker.calls), 2)
	sources[1].Source = fakeSource{err: errors.New("unavailable")}
	manager.reconcile(t.Context(), sources[1])
	assert.Equal(t, len(poker.calls), 2)
}

type blockedDemand struct{ started chan<- struct{} }

func (b blockedDemand) Active(ctx context.Context) (bool, error) {
	b.started <- struct{}{}
	<-ctx.Done()
	return false, ctx.Err()
}

type notifyingPoker struct{ calls chan string }

func (p notifyingPoker) Poke(_ context.Context, target TargetConfig, _ time.Duration) error {
	p.calls <- target.Group
	return nil
}

func TestConcurrentDemandCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	started := make(chan struct{}, 1)
	poker := notifyingPoker{calls: make(chan string, 2)}
	sources := []NamedSource{
		{Config: SourceConfig{Name: "blocked", Target: TargetConfig{Group: "blocked"}, FailurePolicy: FailurePolicyAwake}, Source: blockedDemand{started}},
		{Config: SourceConfig{Name: "ready", Target: TargetConfig{Group: "ready"}}, Source: fakeSource{active: true}},
	}
	m := NewManagerWithSources(time.Hour, poker, sources, testLogger())
	done := make(chan error, 1)
	go func() { done <- m.Run(ctx) }()
	timeout := time.After(5 * time.Second)
	select {
	case <-started:
	case <-timeout:
		t.Fatal("blocked source never started")
	}
	select {
	case group := <-poker.calls:
		assert.Equal(t, group, "ready")
	case <-timeout:
		t.Fatal("blocked source delayed independent demand")
	}
	cancel()
	select {
	case err := <-done:
		assert.NilError(t, err)
	case <-timeout:
		t.Fatal("manager failed to join workers on cancellation")
	}
	assert.Equal(t, len(poker.calls), 0, "shutdown must not trigger fail-awake")
}

func TestDemandCancellationBeforeCheck(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	started := make(chan struct{}, 1)
	poker := &fakePoker{}
	manager := NewManagerWithSources(time.Hour, poker, nil, testLogger())
	manager.reconcile(ctx, NamedSource{Source: blockedDemand{started}})
	assert.Equal(t, len(started), 0)
	assert.Equal(t, len(poker.calls), 0)
}
