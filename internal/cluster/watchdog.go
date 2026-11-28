package cluster

import (
	"bufio"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// WatchdogArgument starts the binary as the local watchdog.
const WatchdogArgument = "-watchdog"

// WatchdogSilence: without a beat from the service for this long, the
// watchdog kills the service's child process groups (Git, index workers).
var WatchdogSilence = 15 * time.Second

// Watchdog is the service side: it beats once a second while the service
// process runs. A frozen or stopped service stops beating; the watchdog then
// kills its write subprocesses, which otherwise keep writing to the shared data root.
type Watchdog struct {
	mu     sync.Mutex
	closed bool
	in     io.WriteCloser
	cmd    *exec.Cmd
	stop   chan struct{}
}

func StartWatchdog(logger *slog.Logger) (*Watchdog, error) {
	executable, err := os.Executable()
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(executable, WatchdogArgument, strconv.Itoa(os.Getpid()))
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	// Its own process group, so the service's group kills never reach it.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	if err = cmd.Start(); err != nil {
		return nil, err
	}
	w := &Watchdog{in: in, cmd: cmd, stop: make(chan struct{})}
	go func() {
		t := time.NewTicker(time.Second)
		defer t.Stop()
		for {
			select {
			case <-w.stop:
				return
			case <-t.C:
				w.mu.Lock()
				if w.closed {
					// Close won the race with this tick: a normal stop.
					w.mu.Unlock()
					return
				}
				_, err := io.WriteString(w.in, "beat\n")
				w.mu.Unlock()
				if err != nil {
					logger.Error("watchdog beat failed", "error", err)
					return
				}
			}
		}
	}()
	go cmd.Wait()
	logger.Info("watchdog started", "pid", cmd.Process.Pid)
	return w, nil
}

// Close ends the watchdog; it kills any remaining child groups of the service.
func (w *Watchdog) Close() {
	close(w.stop)
	w.mu.Lock()
	w.closed = true
	w.in.Close()
	w.mu.Unlock()
}

// RunWatchdog is the watchdog process body.
func RunWatchdog(parent int, logger *slog.Logger) {
	logger = logger.With("component", "watchdog", "service_pid", parent)
	// A stop signal to the whole service (systemd KillMode=control-group, a
	// container stop) must not end the watchdog first: it would close the
	// service's beat pipe mid-shutdown and stop guarding Git subprocesses.
	// The watchdog ends when the service closes its stdin or exits.
	signal.Ignore(syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
	var mu sync.Mutex
	last := time.Now()
	closed := false
	go func() {
		r := bufio.NewReader(os.Stdin)
		for {
			if _, err := r.ReadString('\n'); err != nil {
				mu.Lock()
				closed = true
				mu.Unlock()
				return
			}
			mu.Lock()
			last = time.Now()
			mu.Unlock()
		}
	}()
	known := map[int]bool{}
	silent := false
	for {
		time.Sleep(time.Second)
		for _, g := range childGroups(parent) {
			known[g] = true
		}
		mu.Lock()
		quiet, gone := time.Since(last), closed
		mu.Unlock()
		if gone || quiet > WatchdogSilence {
			// Keep killing new groups every second while the service is silent.
			killed := 0
			for g := range known {
				if syscall.Kill(-g, syscall.SIGKILL) == nil {
					killed++
				}
			}
			switch {
			case killed > 0 || (!silent && !gone):
				logger.Error("service silent; killed its subprocess groups", "silent_for", quiet.Round(time.Second).String(), "service_exited", gone, "groups", killed)
			case gone:
				logger.Info("service exited; watchdog stopping")
			}
			known = map[int]bool{}
			silent = true
			if gone {
				return
			}
			continue
		}
		if silent {
			logger.Info("service beating again")
			silent = false
		}
		// Forget groups that ended.
		for g := range known {
			if syscall.Kill(-g, 0) != nil {
				delete(known, g)
			}
		}
	}
}

// childGroups lists process groups led by direct children of parent (Git
// and index workers run with Setpgid). The watchdog itself is excluded.
func childGroups(parent int) []int {
	self := os.Getpid()
	entries, _ := filepath.Glob("/proc/[0-9]*/stat")
	var out []int
	for _, path := range entries {
		raw, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		s := string(raw)
		i := strings.LastIndexByte(s, ')')
		if i < 0 {
			continue
		}
		f := strings.Fields(s[i+1:])
		if len(f) < 3 {
			continue
		}
		if f[0] == "Z" || f[0] == "X" {
			continue // already dead; only the frozen parent can reap it
		}
		pid, _ := strconv.Atoi(filepath.Base(filepath.Dir(path)))
		ppid, _ := strconv.Atoi(f[1])
		pgrp, _ := strconv.Atoi(f[2])
		if ppid == parent && pgrp == pid && pid != self {
			out = append(out, pid)
		}
	}
	return out
}
