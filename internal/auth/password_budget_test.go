package auth

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func TestPasswordVerifyBudgetLimits(t *testing.T) {
	for _, limit := range []int{-1, 0, 5, 100} {
		if b, err := NewPasswordVerifyBudget(limit); err == nil || b != nil {
			t.Fatalf("accepted invalid concurrency limit %d", limit)
		}
	}
	for _, limit := range []int{1, 2, 4} {
		b, err := NewPasswordVerifyBudget(limit)
		if err != nil || cap(b.slots) != limit {
			t.Fatalf("limit %d: %+v err=%v", limit, b, err)
		}
	}
	var nilBudget *PasswordVerifyBudget
	if accepted, err := nilBudget.Verify(nil, ""); accepted || !errors.Is(err, ErrPasswordVerifierBusy) {
		t.Fatalf("nil verifier accepted: %v %v", accepted, err)
	}
}

func TestPasswordVerifyBudgetRejectsOverloadAndReleasesSlot(t *testing.T) {
	b, err := NewPasswordVerifyBudget(1)
	if err != nil {
		t.Fatal(err)
	}
	entered := make(chan struct{})
	release := make(chan struct{})
	var started sync.Once
	b.verify = func(password []byte, encoded string) bool {
		if string(password) != "long-password" || encoded != "opaque-hash" {
			t.Errorf("verification mutated inputs")
		}
		started.Do(func() { close(entered) })
		<-release
		return true
	}
	var wg sync.WaitGroup
	wg.Add(1)
	var verified bool
	var verifyErr error
	go func() {
		defer wg.Done()
		verified, verifyErr = b.Verify([]byte("long-password"), "opaque-hash")
	}()
	<-entered
	if ok, err := b.Verify([]byte("wrong"), "wrong-hash"); ok || !errors.Is(err, ErrPasswordVerifierBusy) {
		t.Fatalf("overloaded password verification not rejected: %v %v", ok, err)
	}
	close(release)
	wg.Wait()
	if !verified || verifyErr != nil {
		t.Fatalf("admitted verification failed: %v %v", verified, verifyErr)
	}
	if ok, err := b.Verify([]byte("long-password"), "opaque-hash"); !ok || err != nil {
		t.Fatalf("slot not released after verification: %v %v", ok, err)
	}
}

func TestPasswordVerifyBudgetAdmitsAtMostConfiguredCapacity(t *testing.T) {
	const slots = 2
	b, _ := NewPasswordVerifyBudget(slots)
	block := make(chan struct{})
	started := make(chan struct{}, slots)
	var active int32
	var peak int32
	b.verify = func([]byte, string) bool {
		n := atomic.AddInt32(&active, 1)
		for {
			old := atomic.LoadInt32(&peak)
			if n <= old || atomic.CompareAndSwapInt32(&peak, old, n) {
				break
			}
		}
		started <- struct{}{}
		<-block
		atomic.AddInt32(&active, -1)
		return true
	}
	var wg sync.WaitGroup
	for i := 0; i < slots; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if ok, err := b.Verify(nil, ""); !ok || err != nil {
				t.Errorf("verification failed: %v %v", ok, err)
			}
		}()
	}
	<-started
	<-started
	// More callers are rejected without scheduling more expensive work.
	for i := 0; i < 50; i++ {
		if ok, err := b.Verify(nil, ""); ok || !errors.Is(err, ErrPasswordVerifierBusy) {
			t.Fatalf("unexpected verification during capacity exhaustion: %v %v", ok, err)
		}
	}
	close(block)
	wg.Wait()
	if atomic.LoadInt32(&peak) != slots || atomic.LoadInt32(&active) != 0 {
		t.Fatalf("capacity constraint broken: peak=%d active=%d", peak, active)
	}
}

func TestPasswordVerifyBudgetReturnsRejectedCredentialsWithoutError(t *testing.T) {
	b, _ := NewPasswordVerifyBudget(1)
	b.verify = func([]byte, string) bool { return false }
	if accepted, err := b.Verify([]byte("incorrect"), "malformed"); accepted || err != nil {
		t.Fatalf("rejected password should not be confused with overload: %v %v", accepted, err)
	}
}

type passwordBudgetBenchmarkJob struct {
	start <-chan struct{}
}

type passwordBudgetBenchmarkResult struct {
	worker int
	value  string
	err    error
}

// runConcurrentPasswordBudgetBenchmark runs each benchmark operation as a
// synchronized wave: exactly workers goroutines each invoke operation once
// before the next wave begins. Thus ns/op is per wave, and the reported kdfs/op
// metric gives the number of actual KDF calls in that wave.
func runConcurrentPasswordBudgetBenchmark(b *testing.B, workers int, operation func() (string, error)) []string {
	b.Helper()
	jobs := make([]chan passwordBudgetBenchmarkJob, workers)
	results := make(chan passwordBudgetBenchmarkResult, workers)
	var workerGroup sync.WaitGroup
	for worker := 0; worker < workers; worker++ {
		jobs[worker] = make(chan passwordBudgetBenchmarkJob)
		workerGroup.Add(1)
		go func(worker int, queue <-chan passwordBudgetBenchmarkJob) {
			defer workerGroup.Done()
			for job := range queue {
				<-job.start
				value, err := operation()
				results <- passwordBudgetBenchmarkResult{worker: worker, value: value, err: err}
			}
		}(worker, jobs[worker])
	}

	lastValues := make([]string, workers)
	var firstErr error
	b.ReportAllocs()
	b.ResetTimer()
	for wave := 0; wave < b.N; wave++ {
		start := make(chan struct{})
		for _, queue := range jobs {
			queue <- passwordBudgetBenchmarkJob{start: start}
		}
		close(start)
		for range workers {
			result := <-results
			lastValues[result.worker] = result.value
			if result.err != nil && firstErr == nil {
				firstErr = fmt.Errorf("worker %d: %w", result.worker, result.err)
			}
		}
	}
	b.StopTimer()
	for _, queue := range jobs {
		close(queue)
	}
	workerGroup.Wait()
	if firstErr != nil {
		b.Fatalf("KDF operation was rejected or incorrect: %v", firstErr)
	}
	b.ReportMetric(float64(workers), "kdfs/op")
	return lastValues
}

// BenchmarkExploratoryNonProductionPasswordVerifyBudget measures real Argon2id
// hash and verify calls through the admission budget at the proposed default
// profile. Each operation is one synchronized wave of limit KDF calls. This is
// exploratory evidence only, not a production capacity result or policy choice.
// Run explicitly on a disposable, owner-declared smallest supported VM:
// go test ./internal/auth -run '^$' -bench '^BenchmarkExploratoryNonProductionPasswordVerifyBudget$' -benchmem
func BenchmarkExploratoryNonProductionPasswordVerifyBudget(b *testing.B) {
	password := []byte("correct horse battery staple")
	profilePrefix := fmt.Sprintf("$argon2id$v=19$m=%d,t=%d,p=%d$", passwordHashMemoryKiB, passwordHashTime, passwordHashThreads)
	phc, err := HashPassword(password)
	if err != nil {
		b.Fatal(err)
	}
	if !strings.HasPrefix(phc, profilePrefix) || !VerifyPassword(password, phc) {
		b.Fatal("benchmark verifier fixture does not match the current proposed profile")
	}

	for _, limit := range []int{1, 2, 3, 4} {
		b.Run("capacity="+strconv.Itoa(limit), func(b *testing.B) {
			budget, err := NewPasswordVerifyBudget(limit)
			if err != nil {
				b.Fatal(err)
			}

			b.Run("Hash", func(b *testing.B) {
				hashes := runConcurrentPasswordBudgetBenchmark(b, limit, func() (string, error) {
					hash, err := budget.Hash(password)
					if err != nil {
						return "", err
					}
					if !strings.HasPrefix(hash, profilePrefix) {
						return "", errors.New("hash returned an unexpected PHC profile")
					}
					return hash, nil
				})
				for worker, hash := range hashes {
					if !VerifyPassword(password, hash) {
						b.Fatalf("worker %d produced a hash that does not verify", worker)
					}
				}
			})

			b.Run("Verify", func(b *testing.B) {
				runConcurrentPasswordBudgetBenchmark(b, limit, func() (string, error) {
					verified, err := budget.Verify(password, phc)
					if err != nil {
						return "", err
					}
					if !verified {
						return "", errors.New("correct password was rejected")
					}
					return "", nil
				})
			})
		})
	}
}
