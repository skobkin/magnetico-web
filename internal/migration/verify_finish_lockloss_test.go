package migration

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/skobkin/magnetico-web/internal/migration/state"
)

// Issue #55: the run lock is lost while a verification is finishing, after the check that the
// finish path used to make and before the verdict is reported. The monitor notices a loss only at
// its next ping, so the pass must establish for itself that the lock was held until the verdict
// was read back, and report the lock loss, never a verdict, when it was not.
//
// These tests are serial on purpose: finishStageHook is a package-level seam, so no other test
// may run a verification while it is set (parallel tests wait until the serial ones are done).

// onFinishStage installs a hook for the duration of the test that fires fn the first time the
// named stage is reached. The hook runs on the goroutine of the verification pass, and fn calls
// t.Fatal when it fails (killRunLockHolder): FailNow on any goroutine but the test's only
// unwinds that goroutine, which would end the pass in the middle of the finish and leave the test
// waiting for an outcome that never comes. So fn runs on a goroutine of its own, the failure
// fails the test at once and the pass goes on to its (wrong) outcome.
func onFinishStage(t *testing.T, stage string, fn func()) {
	t.Helper()
	var once sync.Once
	h := func(got string) {
		if got == stage {
			once.Do(func() {
				done := make(chan struct{})
				go func() {
					defer close(done)
					fn()
				}()
				<-done
			})
		}
	}
	finishStageHook.Store(&h)
	t.Cleanup(func() { finishStageHook.Store(nil) })
}

func requireLockLossNoVerdict(t *testing.T, o passOutcome) {
	t.Helper()
	if o.res != nil || o.err == nil {
		t.Fatalf("outcome = %+v, %v; a lost run lock must not yield a verdict", o.res, o.err)
	}
	if errors.Is(o.err, ErrInterrupted) {
		t.Fatalf("a lock loss was reported as an operator interruption: %v", o.err)
	}
	if !strings.Contains(o.err.Error(), "run lock connection lost") {
		t.Fatalf("error = %v, want the lock-loss cause", o.err)
	}
}

// (a) The lock is lost during the reconciliation of an ambiguous finish: the verdict is durable
// (the proxy swallowed the acknowledgement, the operator cancelled), the reconciliation reads it
// back, and the lock goes away right then. Another process may have adopted the run.
func TestVerifyFinishLockLostDuringReconciliationReportsNoVerdict(t *testing.T) {
	for _, sc := range finishScenarios() {
		t.Run(sc.name, func(t *testing.T) {
			tgt, run := sc.setup(t)
			proxy, proxied := startFinishProxy(t, tgt, ackHeld)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			reached := make(chan struct{})
			onFinishStage(t, "reconciled", func() {
				close(reached)
				killRunLockHolder(t, tgt)
			})
			out := startPass(run, ctx, proxied)
			awaitIntercepted(t, proxy)
			awaitState(t, tgt, sc.kind, string(state.VerificationCompletedPass))
			cancel() // the operator's cancellation that makes the finish ambiguous (issue #52)
			o := waitOutcome(t, out)
			select {
			case <-reached:
			default:
				t.Fatal("the reconciliation stage was never reached: the scenario is vacuous")
			}
			requireLockLossNoVerdict(t, o)
		})
	}
}

// (b) The lock is lost during the post-commit recount: the finish was clean, the verdict is
// durable, and the report-only recount is the last thing before the result.
func TestVerifyFinishLockLostDuringTheRecountReportsNoVerdict(t *testing.T) {
	for _, sc := range finishScenarios() {
		t.Run(sc.name, func(t *testing.T) {
			tgt, run := sc.setup(t)
			reached := make(chan struct{})
			onFinishStage(t, "recounted", func() {
				close(reached)
				killRunLockHolder(t, tgt)
			})
			out := startPass(run, context.Background(), tgt)
			o := waitOutcome(t, out)
			select {
			case <-reached:
			default:
				t.Fatal("the recount stage was never reached: the scenario is vacuous")
			}
			requireLockLossNoVerdict(t, o)
		})
	}
}

// Control: with the lock held throughout, the same hooked paths still end in the verdict.
func TestVerifyFinishLockHeldThroughTheHookedStagesReportsTheVerdict(t *testing.T) {
	for _, sc := range finishScenarios() {
		t.Run(sc.name, func(t *testing.T) {
			tgt, run := sc.setup(t)
			var stages []string
			var mu sync.Mutex
			h := func(stage string) {
				mu.Lock()
				stages = append(stages, stage)
				mu.Unlock()
			}
			finishStageHook.Store(&h)
			t.Cleanup(func() { finishStageHook.Store(nil) })
			o := waitOutcome(t, startPass(run, context.Background(), tgt))
			if o.err != nil || o.res == nil || !o.res.Pass {
				t.Fatalf("outcome = %+v, %v, want the pass", o.res, o.err)
			}
			mu.Lock()
			defer mu.Unlock()
			if len(stages) != 1 || stages[0] != "recounted" {
				t.Fatalf("stages = %v, want [recounted] (a clean finish does not reconcile)", stages)
			}
		})
	}
}
