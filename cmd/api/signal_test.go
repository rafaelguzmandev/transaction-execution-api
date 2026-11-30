//go:build unix

package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"
)

// The signal tests run the real signal wiring in a child process (this test
// binary re-executed), because the default action of SIGTERM kills the
// process that receives it. The child serves one request that stays in
// flight and reports progress on stdout; the parent sends real SIGTERMs and
// waits for those lines, never for a fixed time.

const (
	signalChildEnv = "API_SIGNAL_CHILD"
	childGraceful  = "graceful" // the in-flight handler finishes once shutdown starts
	childHung      = "hung"     // the in-flight handler never finishes
	childReady     = "child: request in flight"
	childResponse  = "child: in-flight response 204"
	shutdownLine   = `"msg":"shutdown started"`
	completeLine   = `"msg":"shutdown complete"`

	// childDeadline only bounds a broken test; a passing run never waits it.
	childDeadline = 10 * time.Second
)

// TestSignalChildProcess is the child entry point; on its own it skips.
func TestSignalChildProcess(t *testing.T) {
	mode := os.Getenv(signalChildEnv)
	if mode == "" {
		t.Skip("helper process for the signal tests")
	}
	os.Exit(runSignalChild(mode))
}

func runSignalChild(mode string) int {
	ctx, stop := shutdownSignals()
	defer stop()

	started := make(chan struct{})
	handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(started)
		if mode == childHung {
			select {} // never returns: only the second signal ends the process
		}
		<-ctx.Done()
		w.WriteHeader(http.StatusNoContent)
	})

	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		fmt.Println("child: listen:", err)
		return 2
	}
	answered := make(chan struct{})
	go func() {
		defer close(answered)
		resp, err := http.Post("http://"+ln.Addr().String()+"/", "text/plain", nil) //nolint:noctx // test request; the server under test bounds it.
		if err != nil {
			fmt.Println("child: in-flight request failed:", err)
			return
		}
		_ = resp.Body.Close()
		fmt.Printf("child: in-flight response %d\n", resp.StatusCode)
	}()
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	served := make(chan error, 1)
	go func() { served <- serve(ctx, newServer(handler), ln, time.Minute, stop, logger) }()

	<-started
	fmt.Println(childReady)

	if err := <-served; err != nil {
		fmt.Println("child: serve:", err)
		return 1
	}
	<-answered
	return 0
}

// startSignalChild runs the child in mode and returns it with a channel of
// its stdout lines, closed when the child exits.
func startSignalChild(t *testing.T, mode string) (*exec.Cmd, <-chan string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), childDeadline)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestSignalChildProcess$") //nolint:gosec // G204: re-executes this same test binary, not external input.
	cmd.Env = append(os.Environ(), signalChildEnv+"="+mode)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("stdout pipe: %v", err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start child: %v", err)
	}
	lines := make(chan string, 64)
	go func() {
		defer close(lines)
		sc := bufio.NewScanner(stdout)
		for sc.Scan() {
			lines <- sc.Text()
		}
	}()
	return cmd, lines
}

// awaitLine consumes lines until one contains want. It fails if the child
// exits first or childDeadline passes.
func awaitLine(t *testing.T, lines <-chan string, want string) {
	t.Helper()
	timeout := time.After(childDeadline)
	for {
		select {
		case line, ok := <-lines:
			if !ok {
				t.Fatalf("child exited before printing %q", want)
			}
			if strings.Contains(line, want) {
				return
			}
		case <-timeout:
			t.Fatalf("timed out waiting for %q", want)
		}
	}
}

func sigterm(t *testing.T, cmd *exec.Cmd) {
	t.Helper()
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("send SIGTERM: %v", err)
	}
}

// L-01: the first SIGTERM starts the graceful shutdown, which lets the
// in-flight request finish and exits cleanly.
func TestMain_L01_FirstSIGTERMShutsDownGracefully(t *testing.T) {
	cmd, lines := startSignalChild(t, childGraceful)
	awaitLine(t, lines, childReady)

	sigterm(t, cmd)

	// The handler and the shutdown log race once ctx is cancelled, so the
	// lines are checked as a set after the child exits.
	var out []string
	for line := range lines {
		out = append(out, line)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("child exit = %v, want a clean exit; output:\n%s", err, strings.Join(out, "\n"))
	}
	all := strings.Join(out, "\n")
	for _, want := range []string{shutdownLine, childResponse, completeLine} {
		if !strings.Contains(all, want) {
			t.Errorf("child output lacks %q:\n%s", want, all)
		}
	}
}

// L-01: once the graceful shutdown started, a second SIGTERM gets the
// default action again and kills the process, even with a handler stuck.
func TestMain_L01_SecondSIGTERMKillsTheProcess(t *testing.T) {
	cmd, lines := startSignalChild(t, childHung)
	awaitLine(t, lines, childReady)

	sigterm(t, cmd)
	awaitLine(t, lines, shutdownLine) // printed after the handler was released

	sigterm(t, cmd)
	for range lines {
	}
	err := cmd.Wait()

	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		t.Fatalf("child exit = %v, want killed by SIGTERM", err)
	}
	ws, ok := exitErr.Sys().(syscall.WaitStatus)
	if !ok || !ws.Signaled() || ws.Signal() != syscall.SIGTERM {
		t.Fatalf("child exit = %v, want killed by SIGTERM (a stuck shutdown ignored the second signal or the deadline killed it)", err)
	}
}
