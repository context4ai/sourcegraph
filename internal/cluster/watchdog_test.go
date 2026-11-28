package cluster

import (
	"io"
	"log/slog"
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"
)

func TestChildGroupsFindsSetpgidChildren(t *testing.T) {
	cmd := exec.Command("sleep", "30")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Skip(err)
	}
	defer cmd.Process.Kill()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		for _, g := range childGroups(os.Getpid()) {
			if g == cmd.Process.Pid {
				return
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("child group not found")
}

// The watchdog process body, started by TestWatchdogOutlivesStopSignal.
func TestWatchdogHelperProcess(t *testing.T) {
	if os.Getenv("SOURCEGRAPH_WATCHDOG_HELPER") != "1" {
		return
	}
	RunWatchdog(os.Getppid(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	os.Exit(0)
}

// A stop signal to the whole service must not end the watchdog: beats keep
// working, and the watchdog ends once the service closes the pipe.
func TestWatchdogOutlivesStopSignal(t *testing.T) {
	cmd := exec.Command(os.Args[0], "-test.run=TestWatchdogHelperProcess")
	cmd.Env = append(os.Environ(), "SOURCEGRAPH_WATCHDOG_HELPER=1")
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err = cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	time.Sleep(500 * time.Millisecond) // let it install its signal handling
	if err = cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		time.Sleep(300 * time.Millisecond)
		if _, err = io.WriteString(in, "beat\n"); err != nil {
			t.Fatalf("beat after SIGTERM: %v", err)
		}
	}
	select {
	case err = <-done:
		t.Fatalf("watchdog ended on SIGTERM: %v", err)
	default:
	}
	in.Close()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		cmd.Process.Kill()
		t.Fatal("watchdog did not end after the pipe closed")
	}
}
