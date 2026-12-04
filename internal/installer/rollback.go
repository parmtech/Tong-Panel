package installer

import (
	"context"
	"fmt"
	"os"
	"strings"
)

// Rollback undoes journaled steps in reverse order by running each step's
// recorded inverse. A step that was never applied is skipped; a step whose
// inverse fails is reported and rollback continues with the remaining
// steps — the journal remains the source of truth for what is left. The
// design's rule: any unverifiable effect is a failed upgrade/install, and
// rollback restores the prior state (design §5.2, §6).
//
// Inverses are typed commands recorded by the installer, never shell
// strings and never operator input. The supported forms are:
//
//	remove-package <name>   — dpkg --remove <name>
//	remove-file <path>      — delete a file created by the install
//	remove-files <p...>     — delete several files created by the install
//	remove-dir <path>       — delete a directory created by the install
//	systemctl-disable <svc> — systemctl disable <svc> (and stop)
//	release-reserve         — delete the disk-reserve placeholders
//
// The journal itself is never removed by rollback: it is the evidence of
// what the failed install did and what rollback undid.
func Rollback(ctx context.Context, j *Journal, exec Executor) error {
	// Latest row per step only: a retried step has several rows, and
	// running a superseded row's inverse would undo the retry's effects
	// (e.g. remove a package the retry just installed). The latest row
	// is the step's current state (self-audit S3).
	steps, err := j.LatestSteps(ctx)
	if err != nil {
		return err
	}
	var failures []string
	for i := len(steps) - 1; i >= 0; i-- {
		s := steps[i]
		if s.State != StepApplied && s.State != StepVerified && s.State != StepFailed {
			continue
		}
		if strings.TrimSpace(s.Inverse) == "" {
			continue
		}
		if err := runInverse(ctx, exec, s.Inverse, s.Detail); err != nil {
			failures = append(failures, fmt.Sprintf("step %s (%s): %v", s.StepID, s.Inverse, err))
			continue
		}
		_ = j.SetState(ctx, s.Seq, StepRolledBack, "rolled back")
	}
	if len(failures) > 0 {
		return fmt.Errorf("rollback incomplete: %s", strings.Join(failures, "; "))
	}
	return nil
}

func runInverse(ctx context.Context, exec Executor, inverse, detail string) error {
	parts := strings.Fields(inverse)
	if len(parts) == 0 {
		return fmt.Errorf("empty inverse")
	}
	switch parts[0] {
	case "remove-package":
		if len(parts) != 2 {
			return fmt.Errorf("malformed inverse %q", inverse)
		}
		return RemovePackage(ctx, exec, parts[1])
	case "remove-file":
		if len(parts) != 2 {
			return fmt.Errorf("malformed inverse %q", inverse)
		}
		if err := os.Remove(parts[1]); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	case "remove-files":
		if len(parts) < 2 {
			return fmt.Errorf("malformed inverse %q", inverse)
		}
		for _, p := range parts[1:] {
			if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
				return err
			}
		}
		return nil
	case "remove-dir":
		if len(parts) != 2 {
			return fmt.Errorf("malformed inverse %q", inverse)
		}
		if err := os.RemoveAll(parts[1]); err != nil {
			return err
		}
		return nil
	case "systemctl-disable":
		if len(parts) != 2 {
			return fmt.Errorf("malformed inverse %q", inverse)
		}
		if _, _, err := exec.Run(ctx, "systemctl", "disable", "--now", parts[1]); err != nil {
			return err
		}
		return nil
	case "release-reserve":
		// The journal detail holds the comma-separated placeholder paths
		// created by the run; delete them.
		for _, p := range strings.Split(detail, ",") {
			p = strings.TrimSpace(p)
			if p == "" {
				continue
			}
			if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
				return err
			}
		}
		return nil
	default:
		return fmt.Errorf("unknown inverse %q", inverse)
	}
}
