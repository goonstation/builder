// Package runner executes build commands in their own process groups,
// streaming output line by line and killing the whole process tree on
// cancellation or timeout.
package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"
)

// maxLine is the longest single line passed to the output callback; longer
// lines are split.
const maxLine = 64 * 1024

// captureLimit bounds how much stdout/stderr is kept for return values and
// error messages.
const captureLimit = 256 * 1024

// OutputFunc receives each line of output. stream is "out" or "err".
type OutputFunc func(stream, line string)

// Cmd describes one command invocation.
type Cmd struct {
	Name string
	Args []string
	Dir  string
	// Env is the complete environment for the process. The builder's own
	// environment is never inherited, so secrets cannot leak into build steps.
	Env []string
	// Timeout bounds the command; zero means no timeout beyond the context.
	Timeout time.Duration
	// LogStdout / LogStderr control whether lines are passed to the output callback.
	LogStdout bool
	LogStderr bool
	// Cred runs the command as another user (the unprivileged build user).
	// Nil runs it as the builder itself.
	Cred *syscall.Credential
}

// String renders the command for error messages.
func (c Cmd) String() string {
	return strings.TrimSpace(c.Name + " " + strings.Join(c.Args, " "))
}

// Result is the captured output of a finished command.
type Result struct {
	Stdout string
	Stderr string
}

// CommandError is returned when a command exits unsuccessfully.
type CommandError struct {
	Cmd      string
	ExitCode int
	Stdout   string
	Stderr   string
}

func (e *CommandError) Error() string {
	return fmt.Sprintf("command %q exited with code %d", e.Cmd, e.ExitCode)
}

// Output returns the most useful captured output: stderr, or stdout when
// stderr is empty. This mirrors how the PHP builder reported failures.
func (e *CommandError) Output() string {
	if s := strings.TrimSpace(e.Stderr); s != "" {
		return s
	}
	return strings.TrimSpace(e.Stdout)
}

// TimeoutError is returned when a command exceeds its timeout.
type TimeoutError struct {
	Cmd     string
	Timeout time.Duration
}

func (e *TimeoutError) Error() string {
	return fmt.Sprintf("command %q timed out after %s", e.Cmd, e.Timeout)
}

// Run executes cmd, calling out for each logged line. It returns
// context.Canceled (wrapped) if ctx is cancelled.
func Run(ctx context.Context, cmd Cmd, out OutputFunc) (Result, error) {
	runCtx := ctx
	var cancel context.CancelFunc
	if cmd.Timeout > 0 {
		runCtx, cancel = context.WithTimeout(ctx, cmd.Timeout)
		defer cancel()
	}

	c := exec.Command(cmd.Name, cmd.Args...)
	c.Dir = cmd.Dir
	c.Env = cmd.Env
	if c.Env == nil {
		c.Env = []string{}
	}
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Credential: cmd.Cred}

	var mu sync.Mutex // serialises calls to out
	emit := func(stream, line string) {
		if out == nil {
			return
		}
		mu.Lock()
		defer mu.Unlock()
		out(stream, line)
	}

	outW := &lineWriter{stream: "out", log: cmd.LogStdout, emit: emit}
	errW := &lineWriter{stream: "err", log: cmd.LogStderr, emit: emit}

	// Use real pipes so Wait returns when the command exits, rather than when
	// every process holding the pipes (e.g. a lingering grandchild) has exited.
	outR, outPW, err := os.Pipe()
	if err != nil {
		return Result{}, err
	}
	errR, errPW, err := os.Pipe()
	if err != nil {
		outR.Close()
		outPW.Close()
		return Result{}, err
	}
	c.Stdout = outPW
	c.Stderr = errPW

	if err := ctx.Err(); err != nil {
		closeAll(outR, outPW, errR, errPW)
		return Result{}, err
	}
	if err := c.Start(); err != nil {
		closeAll(outR, outPW, errR, errPW)
		return Result{}, fmt.Errorf("start %q: %w", cmd.String(), err)
	}
	// The child has its own copies of the write ends.
	outPW.Close()
	errPW.Close()
	pgid := c.Process.Pid

	var readers sync.WaitGroup
	readers.Add(2)
	go func() { defer readers.Done(); copyTo(outW, outR) }()
	go func() { defer readers.Done(); copyTo(errW, errR) }()

	// Kill the whole process group when the context ends.
	stopWatch := make(chan struct{})
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		select {
		case <-runCtx.Done():
			_ = syscall.Kill(-pgid, syscall.SIGKILL)
		case <-stopWatch:
		}
	}()

	waitErr := c.Wait()
	close(stopWatch)
	<-watchDone

	// Reap anything the command left running in its group, then give the
	// readers a moment to drain. Processes that escaped the group (setsid)
	// could hold the pipes open forever, so stop reading after a grace period.
	_ = syscall.Kill(-pgid, syscall.SIGKILL)
	readersDone := make(chan struct{})
	go func() { readers.Wait(); close(readersDone) }()
	select {
	case <-readersDone:
	case <-time.After(5 * time.Second):
		outR.Close()
		errR.Close()
		<-readersDone
	}
	outR.Close()
	errR.Close()

	outW.Flush()
	errW.Flush()
	res := Result{Stdout: outW.buf.String(), Stderr: errW.buf.String()}

	if ctxErr := ctx.Err(); ctxErr != nil {
		return res, ctxErr
	}
	if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
		return res, &TimeoutError{Cmd: cmd.String(), Timeout: cmd.Timeout}
	}
	if waitErr != nil {
		var exitErr *exec.ExitError
		if errors.As(waitErr, &exitErr) {
			return res, &CommandError{
				Cmd:      cmd.String(),
				ExitCode: exitErr.ExitCode(),
				Stdout:   res.Stdout,
				Stderr:   res.Stderr,
			}
		}
		return res, fmt.Errorf("wait %q: %w", cmd.String(), waitErr)
	}
	return res, nil
}

func closeAll(files ...*os.File) {
	for _, f := range files {
		f.Close()
	}
}

func copyTo(w *lineWriter, r *os.File) {
	buf := make([]byte, 32*1024)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			_, _ = w.Write(buf[:n])
		}
		if err != nil {
			return
		}
	}
}

// lineWriter splits written output into lines, captures it, and passes each
// non-empty line to emit when logging is enabled.
type lineWriter struct {
	stream  string
	log     bool
	emit    func(stream, line string)
	buf     capBuffer
	partial []byte
}

func (w *lineWriter) Write(p []byte) (int, error) {
	w.buf.Write(p)
	data := p
	for len(data) > 0 {
		i := bytes.IndexByte(data, '\n')
		if i < 0 {
			w.partial = append(w.partial, data...)
			if len(w.partial) >= maxLine {
				w.line(w.partial)
				w.partial = w.partial[:0]
			}
			break
		}
		w.partial = append(w.partial, data[:i]...)
		w.line(w.partial)
		w.partial = w.partial[:0]
		data = data[i+1:]
	}
	return len(p), nil
}

// Flush emits any trailing partial line.
func (w *lineWriter) Flush() {
	if len(w.partial) > 0 {
		w.line(w.partial)
		w.partial = nil
	}
}

func (w *lineWriter) line(b []byte) {
	if !w.log {
		return
	}
	// Progress bars redraw with carriage returns; keep only the final state.
	b = bytes.TrimRight(b, "\r")
	if i := bytes.LastIndexByte(b, '\r'); i >= 0 {
		b = b[i+1:]
	}
	for len(b) > 0 {
		n := min(len(b), maxLine)
		line := strings.TrimRight(string(b[:n]), "\r")
		if strings.TrimSpace(line) != "" {
			w.emit(w.stream, line)
		}
		b = b[n:]
	}
}

// capBuffer keeps the last captureLimit bytes written to it.
type capBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *capBuffer) Write(p []byte) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf.Write(p)
	if over := b.buf.Len() - captureLimit; over > 0 {
		b.buf.Next(over)
	}
}

func (b *capBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
