package service

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"os/exec"
	"strconv"
	"time"

	"github.com/context4ai/sourcegraph/internal/contract"
	"github.com/context4ai/sourcegraph/internal/control"
)

var errCompletionRecorded = errors.New("completion already recorded")

// Retry uncertain writes within a bounded budget. The callback must be idempotent.
func retryJobCompletion(ctx context.Context, write func(context.Context) error) error {
	var last error
	for {
		attempt, cancel := context.WithTimeout(ctx, 5*time.Second)
		last = write(attempt)
		cancel()
		if last == nil {
			return nil
		}
		var ce *contract.Error
		if errors.As(last, &ce) && ce.Code != "REVISION_CONFLICT" && ce.Code != "CONTROL_STATE_UNAVAILABLE" {
			return last
		}
		select {
		case <-ctx.Done():
			return last
		case <-time.After(500 * time.Millisecond):
		}
	}
}
func jobFailureCode(err error) string {
	var ce *contract.Error
	if errors.As(err, &ce) {
		return ce.Code
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "CONTROL_WRITE_TIMEOUT"
	}
	return "CONTROL_STATE_UNAVAILABLE"
}
func logJobWriteFailure(name, id string, err error) {
	slog.Error("task completion could not be persisted; lease recovery required", "repo", name, "job_id", id, "code", jobFailureCode(err))
}

// Log only structured task metadata after persistence. Raw preparation errors
// may contain remote URLs, process output or credentials and must never appear.
func logJobCompletion(repo string, job control.Job) {
	if job.State != "succeeded" && job.State != "failed" {
		return
	}
	if job.State == "succeeded" && job.NoChanges && job.EffectiveSource() == control.SourceAutomatic {
		return
	}
	level, cause := slog.LevelInfo, ""
	if job.State == "failed" {
		// Repository-side failures (access, credentials, the code host) are
		// warnings; failures of this service are errors.
		level, cause = slog.LevelError, "service"
		if RepositorySideCode(job.Error) {
			level, cause = slog.LevelWarn, "repository"
		}
	}
	slog.Log(context.Background(), level, "repository_task_completed", "repo", repo, "job_id", job.ID,
		"kind", job.Kind, "group", job.Group, "commit", job.Commit,
		"state", job.State, "code", job.Error, "cause", cause, "attempt", job.Attempt,
		"duration_seconds", job.DurationSeconds, "peak_memory_bytes", job.PeakMemoryBytes,
		"content_only", job.ContentOnly, "origin", job.Origin)
}

// logIndexStart records whether an index job builds a commit that is still a
// branch head of its group; a build of a commit the branch has already moved
// past is work the next build supersedes.
func logIndexStart(r control.Repository, j control.Job) {
	head := false
	for _, sha := range r.Scope(j.Group).Heads {
		if sha == j.Commit {
			head = true
			break
		}
	}
	slog.Info("index_job_started", "repo", r.Name, "job_id", j.ID, "group", j.Group, "commit", j.Commit, "is_branch_head", head, "source", j.EffectiveSource())
}

// repositorySideCodes are failures caused by the repository or its code host
// rather than by this service. The website shows the same set as warnings.
var repositorySideCodes = map[string]bool{
	"GIT_AUTH_FAILED": true, "GIT_ACCESS_DENIED": true, "GIT_REPOSITORY_UNAVAILABLE": true,
	"GIT_CREDENTIAL_UNAVAILABLE": true, "GIT_FETCH_FAILED": true, "REMOTE_ACCESS_DENIED": true,
	"ACCESS_DENIED": true, "INVALID_CREDENTIAL": true, "CREDENTIAL_RECONFIGURATION_REQUIRED": true,
}

func RepositorySideCode(code string) bool { return repositorySideCodes[code] }

// logPreparationCause records what kind of error ended a job that has no
// structured code. Only the error's class is logged, never its text, which may
// carry remote URLs, process output or credentials.
func logPreparationCause(repo string, job control.Job, err error) {
	slog.Warn("preparation_error_class", "repo", repo, "job_id", job.ID, "kind", job.Kind,
		"group", job.Group, "stage", job.Stage, "class", errorClass(err))
}

func errorClass(err error) string {
	var ne net.Error
	switch {
	case err == nil:
		return "none"
	case errors.Is(err, context.DeadlineExceeded):
		return "inner_deadline"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.As(err, &ne) && ne.Timeout():
		return "network_timeout"
	case errors.As(err, &ne):
		return "network"
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return "process_exit_" + strconv.Itoa(ee.ExitCode())
	}
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return "filesystem_" + pe.Op
	}
	return fmt.Sprintf("%T", err)
}
