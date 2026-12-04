package installer

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/user"
	"strings"
	"sync"
	"testing"
)

// TestMain fakes the panel service user for the whole package. The
// sandbox has no tong-panel user, and creating a system user from a
// test would mutate the host; the fake maps it to uid/gid 0 (root), so
// the Stage 6 chown is a no-op in tests. A test that needs a different
// panel user (the real-UID chown test, the missing-user test) overrides
// lookupPanelUser locally and restores it with t.Cleanup.
func TestMain(m *testing.M) {
	lookupPanelUser = func(string) (*user.User, error) {
		return &user.User{Uid: "0", Gid: "0", Username: PanelServiceUser}, nil
	}
	os.Exit(m.Run())
}

// fakeExec is a scripted Executor for tests: it records every call and
// returns canned results keyed by the exact command line. Unscripted
// commands fail loudly so a test never silently passes on an unexpected call.
type fakeExec struct {
	mu      sync.Mutex
	calls   []Command
	results map[string]fakeResult
}

type fakeResult struct {
	stdout string
	stderr string
	err    error
}

func newFakeExec() *fakeExec {
	return &fakeExec{results: map[string]fakeResult{}}
}

func (f *fakeExec) key(name string, args []string) string {
	return name + " " + strings.Join(args, " ")
}

// script registers a result for a command line.
func (f *fakeExec) script(name string, args []string, stdout, stderr string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.results[f.key(name, args)] = fakeResult{stdout: stdout, stderr: stderr, err: err}
}

func (f *fakeExec) Run(_ context.Context, name string, args ...string) (string, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, Command{Name: name, Args: append([]string{}, args...)})
	r, ok := f.results[f.key(name, args)]
	if !ok {
		return "", "", fmt.Errorf("fakeExec: unscripted command %q", f.key(name, args))
	}
	return r.stdout, r.stderr, r.err
}

func (f *fakeExec) called(name string, args ...string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	want := f.key(name, args)
	for _, c := range f.calls {
		if f.key(c.Name, c.Args) == want {
			return true
		}
	}
	return false
}

var errFake = errors.New("fake command failure")

// fakeVerifier is a scripted Verifier for tests.
type fakeVerifier struct {
	err error
}

func (f fakeVerifier) VerifySignature(_ context.Context, _, _, _ string) error {
	return f.err
}
