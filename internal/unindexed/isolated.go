package unindexed

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"syscall"
	"time"

	"github.com/context4ai/sourcegraph/internal/contract"
)

const workerArgument = "--sourcegraph-internal-unindexed-search"

// workerNice is the scan's CPU priority (higher is lower priority).
const workerNice = 10

// maxWorkerOutput bounds what the parent reads back from one scan.
const maxWorkerOutput = 32 << 20

type workerReply struct {
	Result  Result
	Code    string `json:",omitempty"`
	Message string `json:",omitempty"`
}

// Re-exec, like the index worker: the scan's CPU, memory and garbage
// collection stay out of the serving process, and cancellation kills the
// whole process group (git children included).
func init() {
	if len(os.Args) == 2 && os.Args[1] == workerArgument {
		os.Exit(worker(os.Stdin, os.Stdout))
	}
}

func worker(in io.Reader, out io.Writer) int {
	var req Request
	if err := json.NewDecoder(io.LimitReader(in, 1<<20)).Decode(&req); err != nil {
		return 2
	}
	result, err := Scan(context.Background(), req)
	reply := workerReply{Result: result}
	if err != nil {
		var ce *contract.Error
		if errors.As(err, &ce) {
			reply.Code, reply.Message = ce.Code, ce.Message
		} else {
			reply.Code, reply.Message = "UNINDEXED_SEARCH_FAILED", err.Error()
		}
	}
	if json.NewEncoder(out).Encode(reply) != nil {
		return 1
	}
	return 0
}

// RunIsolated scans in a child process with GOMAXPROCS=2 and lowered CPU
// priority. ctx cancellation (or the request deadline plus a grace period)
// kills the process group.
func RunIsolated(ctx context.Context, req Request) (Result, error) {
	executable, err := os.Executable()
	if err != nil {
		return Result{}, err
	}
	if !req.Deadline.IsZero() {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, req.Deadline.Add(3*time.Second))
		defer cancel()
	}
	input, err := json.Marshal(req)
	if err != nil {
		return Result{}, err
	}
	command := exec.Command(executable, workerArgument)
	// The worker needs no service secrets: only what Go and Git need to run.
	command.Env = append(gitEnv(), "GOMAXPROCS=2", "TMPDIR="+os.TempDir())
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	command.Stdin = bytes.NewReader(input)
	var stdout limitedBuffer
	stdout.limit = maxWorkerOutput
	command.Stdout = &stdout
	command.Stderr = io.Discard
	if err = command.Start(); err != nil {
		return Result{}, err
	}
	// Nice is per thread on Linux: lower the whole process group, so every
	// thread of the worker and every git child it starts inherits it.
	_ = syscall.Setpriority(syscall.PRIO_PGRP, command.Process.Pid, workerNice)
	done := make(chan error, 1)
	go func() { done <- command.Wait() }()
	select {
	case err = <-done:
	case <-ctx.Done():
		_ = syscall.Kill(-command.Process.Pid, syscall.SIGKILL)
		<-done
		return Result{}, ctx.Err()
	}
	if err != nil || stdout.over {
		// A crashed worker may leave git children. They keep the process
		// group (and so its number) alive, so this cannot reach a reused PID;
		// after a normal exit the scan has already ended its children and the
		// group is not signalled at all.
		_ = syscall.Kill(-command.Process.Pid, syscall.SIGKILL)
		return Result{}, errors.New("unindexed search worker failed")
	}
	var reply workerReply
	if err = json.Unmarshal(stdout.Bytes(), &reply); err != nil {
		return Result{}, err
	}
	if reply.Code != "" {
		if reply.Code == "UNINDEXED_SEARCH_FAILED" {
			return reply.Result, errors.New(reply.Message)
		}
		return reply.Result, contract.Fail(reply.Code, reply.Message, 400)
	}
	return reply.Result, nil
}

// limitedBuffer keeps at most limit bytes. The buffer is a named field: an
// embedded bytes.Buffer would promote ReadFrom, which os/exec uses to copy
// stdout, bypassing Write and its limit.
type limitedBuffer struct {
	buf   bytes.Buffer
	limit int
	over  bool
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if b.buf.Len()+len(p) > b.limit {
		b.over = true
		return 0, errors.New("worker output limit")
	}
	return b.buf.Write(p)
}

func (b *limitedBuffer) Bytes() []byte { return b.buf.Bytes() }
