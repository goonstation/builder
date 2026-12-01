package runner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

var testEnv = []string{"PATH=" + os.Getenv("PATH")}

type collector struct {
	mu    sync.Mutex
	lines []string
}

func (c *collector) out(stream, line string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lines = append(c.lines, stream+":"+line)
}

func (c *collector) get() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.lines...)
}

func sh(script string) Cmd {
	return Cmd{Name: "sh", Args: []string{"-c", script}, Env: testEnv, LogStdout: true, LogStderr: true}
}

func TestRunStreamsAndCapturesOutput(t *testing.T) {
	var c collector
	res, err := Run(context.Background(), sh(`echo one; echo two >&2; printf 'three'`), c.out)
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if res.Stdout != "one\nthree" || res.Stderr != "two\n" {
		t.Fatalf("captured stdout=%q stderr=%q", res.Stdout, res.Stderr)
	}
	got := strings.Join(c.get(), ",")
	for _, want := range []string{"out:one", "err:two", "out:three"} {
		if !strings.Contains(got, want) {
			t.Errorf("output %q missing %q", got, want)
		}
	}
}

func TestRunRespectsLogFlags(t *testing.T) {
	var c collector
	cmd := sh(`echo hidden; echo shown >&2`)
	cmd.LogStdout = false
	if _, err := Run(context.Background(), cmd, c.out); err != nil {
		t.Fatal(err)
	}
	if got := c.get(); len(got) != 1 || got[0] != "err:shown" {
		t.Fatalf("lines = %v", got)
	}
}

func TestRunReturnsCommandError(t *testing.T) {
	_, err := Run(context.Background(), sh(`echo out; echo boom >&2; exit 3`), nil)
	var ce *CommandError
	if !errors.As(err, &ce) {
		t.Fatalf("error = %v, want CommandError", err)
	}
	if ce.ExitCode != 3 || ce.Output() != "boom" {
		t.Fatalf("exit=%d output=%q", ce.ExitCode, ce.Output())
	}
}

func TestCommandErrorFallsBackToStdout(t *testing.T) {
	_, err := Run(context.Background(), sh(`echo compile failed; exit 1`), nil)
	var ce *CommandError
	if !errors.As(err, &ce) || ce.Output() != "compile failed" {
		t.Fatalf("error = %v", err)
	}
}

func TestRunDoesNotInheritEnvironment(t *testing.T) {
	t.Setenv("BUILDER_API_TOKEN", "super-secret")
	res, err := Run(context.Background(), sh(`echo "token=$BUILDER_API_TOKEN"`), nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(res.Stdout) != "token=" {
		t.Fatalf("child saw parent env: %q", res.Stdout)
	}
}

// grandchildScript starts a background grandchild that records its pid and
// then blocks.
func grandchildScript(pidFile string) string {
	return `sleep 60 & echo $! > ` + pidFile + `; wait`
}

func waitForPID(t *testing.T, path string) int {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if b, err := os.ReadFile(path); err == nil && len(strings.TrimSpace(string(b))) > 0 {
			var pid int
			for _, ch := range strings.TrimSpace(string(b)) {
				pid = pid*10 + int(ch-'0')
			}
			return pid
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("grandchild pid not written")
	return 0
}

func assertDead(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
			return
		}
		// A killed process may linger as a zombie until reaped by init.
		if b, err := os.ReadFile(filepath.Join("/proc", itoa(pid), "stat")); err == nil && strings.Contains(string(b), ") Z ") {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("process %d is still running", pid)
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	return string(b)
}

func TestTimeoutKillsProcessGroup(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "pid")
	cmd := sh(grandchildScript(pidFile))
	cmd.Timeout = 500 * time.Millisecond

	start := time.Now()
	_, err := Run(context.Background(), cmd, nil)
	var te *TimeoutError
	if !errors.As(err, &te) {
		t.Fatalf("error = %v, want TimeoutError", err)
	}
	if time.Since(start) > 10*time.Second {
		t.Fatal("Run did not return promptly after timeout")
	}
	assertDead(t, waitForPID(t, pidFile))
}

func TestCancelKillsProcessGroup(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "pid")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := Run(ctx, sh(grandchildScript(pidFile)), nil)
		done <- err
	}()

	pid := waitForPID(t, pidFile)
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("error = %v, want context.Canceled", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not return after cancel")
	}
	assertDead(t, pid)
}

func TestRunDoesNotHangOnLingeringGrandchild(t *testing.T) {
	// The command exits immediately but leaves a grandchild holding stdout.
	start := time.Now()
	if _, err := Run(context.Background(), sh(`sleep 60 & echo started`), nil); err != nil {
		t.Fatal(err)
	}
	if time.Since(start) > 10*time.Second {
		t.Fatal("Run waited for the lingering grandchild")
	}
}

func TestLongLinesAreSplit(t *testing.T) {
	var c collector
	if _, err := Run(context.Background(), sh(`head -c 150000 /dev/zero | tr '\0' 'a'; echo`), c.out); err != nil {
		t.Fatal(err)
	}
	lines := c.get()
	if len(lines) < 3 {
		t.Fatalf("got %d lines, want long line split into at least 3", len(lines))
	}
	for _, l := range lines {
		if len(l) > maxLine+len("out:") {
			t.Fatalf("line of %d bytes exceeds limit", len(l))
		}
	}
}

func TestProgressBarsCollapseToFinalState(t *testing.T) {
	var c collector
	if _, err := Run(context.Background(), sh(`printf 'Updating files:  50%%\rUpdating files: 100%%, done.\r\n' >&2`), c.out); err != nil {
		t.Fatal(err)
	}
	if got := c.get(); len(got) != 1 || got[0] != "err:Updating files: 100%, done." {
		t.Fatalf("lines = %q", got)
	}
}
