package auth

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestPasswordHashSharesVerificationAdmission(t *testing.T) {
	budget, _ := NewPasswordVerifyBudget(1)
	budget.hash = func(password []byte) (string, error) {
		if string(password) != "exact password bytes" {
			t.Fatal("hash input changed")
		}
		if _, err := budget.Verify(nil, ""); !errors.Is(err, ErrPasswordVerifierBusy) {
			t.Fatal("hash did not occupy verification slot")
		}
		return "fixture", nil
	}
	budget.verify = func([]byte, string) bool {
		if _, err := budget.Hash(nil); !errors.Is(err, ErrPasswordVerifierBusy) {
			t.Fatal("verification did not occupy hash slot")
		}
		return true
	}
	if hash, err := budget.Hash([]byte("exact password bytes")); err != nil || hash != "fixture" {
		t.Fatal("admitted hash failed")
	}
	if ok, err := budget.Verify(nil, ""); err != nil || !ok {
		t.Fatal("hash slot was not released")
	}
}

func TestPasswordVerifyBudgetBoundsMixedHashAndVerify(t *testing.T) {
	budget, err := NewPasswordVerifyBudget(2)
	if err != nil {
		t.Fatal(err)
	}

	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseWorkers := func() {
		releaseOnce.Do(func() { close(release) })
	}
	entered := make(chan string, 4)
	var active int32
	var peak int32
	var calls int32
	blockFirstTwoCalls := func(operation string) {
		call := atomic.AddInt32(&calls, 1)
		current := atomic.AddInt32(&active, 1)
		for {
			previous := atomic.LoadInt32(&peak)
			if current <= previous || atomic.CompareAndSwapInt32(&peak, previous, current) {
				break
			}
		}
		entered <- operation
		if call <= 2 {
			<-release
		}
		atomic.AddInt32(&active, -1)
	}
	budget.hash = func([]byte) (string, error) {
		blockFirstTwoCalls("hash")
		return "fixture-hash", nil
	}
	budget.verify = func([]byte, string) bool {
		blockFirstTwoCalls("verify")
		return true
	}

	type result struct {
		operation string
		hash      string
		verified  bool
		err       error
	}
	type probeResult struct {
		operation string
		verified  bool
		err       error
	}
	results := make(chan result, 2)
	var workers sync.WaitGroup
	workers.Add(2)
	defer func() {
		releaseWorkers()
		workers.Wait()
	}()
	go func() {
		defer workers.Done()
		hash, err := budget.Hash([]byte("password"))
		results <- result{operation: "hash", hash: hash, err: err}
	}()
	go func() {
		defer workers.Done()
		verified, err := budget.Verify([]byte("password"), "fixture")
		results <- result{operation: "verify", verified: verified, err: err}
	}()

	enteredOperations := make(map[string]int, 2)
	startTimer := time.NewTimer(5 * time.Second)
	defer startTimer.Stop()
	for i := 0; i < 2; i++ {
		select {
		case operation := <-entered:
			enteredOperations[operation]++
		case <-startTimer.C:
			t.Fatal("hash and verify did not both enter the shared budget")
		}
	}
	if enteredOperations["hash"] != 1 || enteredOperations["verify"] != 1 {
		t.Fatalf("unexpected admitted operations: %v", enteredOperations)
	}
	if got := atomic.LoadInt32(&active); got != 2 {
		t.Errorf("active KDF callbacks = %d, want 2 while both are blocked", got)
	}
	if got := atomic.LoadInt32(&peak); got > 2 {
		t.Errorf("peak active KDF callbacks = %d, want at most 2", got)
	}

	probes := make(chan probeResult, 2)
	workers.Add(2)
	go func() {
		defer workers.Done()
		_, err := budget.Hash(nil)
		probes <- probeResult{operation: "hash", err: err}
	}()
	go func() {
		defer workers.Done()
		verified, err := budget.Verify(nil, "")
		probes <- probeResult{operation: "verify", verified: verified, err: err}
	}()
	probeResults := make(map[string]probeResult, 2)
	probeTimer := time.NewTimer(5 * time.Second)
	defer probeTimer.Stop()
	timedOut := false
	for len(probeResults) < 2 {
		select {
		case probe := <-probes:
			probeResults[probe.operation] = probe
		case <-probeTimer.C:
			t.Errorf("overload probes did not return promptly")
			timedOut = true
		}
		if timedOut {
			break
		}
	}
	if timedOut {
		// Release the admitted calls so a regression that queues overload work
		// can finish its probes instead of hanging the test.
		releaseWorkers()
		settleTimer := time.NewTimer(5 * time.Second)
		defer settleTimer.Stop()
		for len(probeResults) < 2 {
			select {
			case probe := <-probes:
				probeResults[probe.operation] = probe
			case <-settleTimer.C:
				t.Fatalf("overload probes did not finish after releasing admitted calls")
			}
		}
	}
	if probe, ok := probeResults["hash"]; !ok || !errors.Is(probe.err, ErrPasswordVerifierBusy) {
		t.Errorf("extra hash was not rejected as busy: present=%v err=%v", ok, probe.err)
	}
	if probe, ok := probeResults["verify"]; !ok || probe.verified || !errors.Is(probe.err, ErrPasswordVerifierBusy) {
		t.Errorf("extra verify was not rejected as busy: present=%v verified=%v err=%v", ok, probe.verified, probe.err)
	}
	if got := atomic.LoadInt32(&calls); got != 2 {
		t.Errorf("KDF callback calls = %d, want only the two admitted callbacks", got)
	}
	if got := atomic.LoadInt32(&peak); got > 2 {
		t.Errorf("peak active KDF callbacks = %d after overload probes, want at most 2", got)
	}

	releaseWorkers()
	completed := make(map[string]result, 2)
	for i := 0; i < 2; i++ {
		call := <-results
		completed[call.operation] = call
	}
	if got := completed["hash"]; got.err != nil || got.hash != "fixture-hash" {
		t.Errorf("admitted hash result = %q, %v; want fixture hash and no error", got.hash, got.err)
	}
	if got := completed["verify"]; got.err != nil || !got.verified {
		t.Errorf("admitted verify result = %v, %v; want true and no error", got.verified, got.err)
	}
	workers.Wait()
	if got := atomic.LoadInt32(&active); got != 0 {
		t.Errorf("active KDF callbacks after release = %d, want 0", got)
	}
	if got := len(budget.slots); got != 0 {
		t.Errorf("occupied KDF budget slots after release = %d, want 0", got)
	}
}

func TestPasswordHashBudgetReleasesOnErrorAndPanic(t *testing.T) {
	budget, _ := NewPasswordVerifyBudget(1)
	failure := errors.New("fixture failure")
	budget.hash = func([]byte) (string, error) { return "", failure }
	if _, err := budget.Hash(nil); !errors.Is(err, failure) {
		t.Fatal("hash error lost")
	}
	budget.hash = func([]byte) (string, error) { panic("fixture panic") }
	func() {
		defer func() {
			if recover() == nil {
				t.Error("fixture panic missing")
			}
		}()
		_, _ = budget.Hash(nil)
	}()
	if len(budget.slots) != 0 {
		t.Fatal("hash leaked admission slot")
	}
	var missing *PasswordVerifyBudget
	if _, err := missing.Hash(nil); !errors.Is(err, ErrPasswordVerifierBusy) {
		t.Fatal("nil hash budget accepted")
	}
}
