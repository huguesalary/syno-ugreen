package main

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// Runner runs external commands and prints progress.
//
// Query runs commands that only read; Do runs commands that change something.
type Runner struct {
	Yes bool
	Out io.Writer
}

func (r *Runner) Logf(format string, a ...any) {
	fmt.Fprintf(r.Out, format+"\n", a...)
}

func (r *Runner) Step(format string, a ...any) {
	fmt.Fprintf(r.Out, "\n\033[1;34m==> "+format+"\033[0m\n", a...)
}

func (r *Runner) OK(format string, a ...any) {
	fmt.Fprintf(r.Out, "\033[1;32m    OK: "+format+"\033[0m\n", a...)
}

func (r *Runner) Warn(format string, a ...any) {
	fmt.Fprintf(r.Out, "\033[1;33m    WARN: "+format+"\033[0m\n", a...)
}

// Query runs a command that does not modify anything and returns stdout.
func (r *Runner) Query(name string, args ...string) (string, error) {
	out, err := r.queryOutput(name, args...)
	return out, err
}

// queryOutput runs a read-only command quietly, keeping stdout apart from
// stderr (callers parse stdout). A long one still gets the heartbeat.
func (r *Runner) queryOutput(name string, args ...string) (string, error) {
	line := shellJoin(name, args)
	var stdout bytes.Buffer
	errw := &liveWriter{out: r.Out}
	errw.touch()
	cmd := exec.Command(name, args...)
	cmd.Stdout, cmd.Stderr = &stdout, errw
	stop := startHeartbeat(errw, line)
	err := cmd.Run()
	stop()
	if err != nil {
		return stdout.String(), fmt.Errorf("%s: %w %s", line, err, strings.TrimSpace(errw.buf.String()))
	}
	return stdout.String(), nil
}

// Do runs a command that changes something and returns its output.
func (r *Runner) Do(name string, args ...string) (string, error) {
	line := shellJoin(name, args)
	r.Logf("    $ %s", line)
	return r.run(line, true, name, args...)
}

// Stream runs a long command that changes something, showing its output as
// it comes.
func (r *Runner) Stream(name string, args ...string) (string, error) {
	return r.Do(name, args...)
}

// run runs a command, prints its output as it comes (when show is set) and
// returns it. While the command is quiet it prints a line every heartbeat
// saying it is still running, so a long step never looks stuck.
func (r *Runner) run(line string, show bool, name string, args ...string) (string, error) {
	w := &liveWriter{out: r.Out, show: show}
	w.touch()
	cmd := exec.Command(name, args...)
	cmd.Stdout, cmd.Stderr = w, w
	stop := startHeartbeat(w, line)
	err := cmd.Run()
	stop()
	w.flush()
	out := w.buf.String()
	if err != nil {
		msg := ""
		if !show {
			msg = strings.TrimSpace(out)
		}
		return out, fmt.Errorf("%s: %w %s", line, err, msg)
	}
	return out, nil
}

// startHeartbeat prints a "still running" line through w whenever the
// command has been quiet for a heartbeat. stop waits for it to finish.
func startHeartbeat(w *liveWriter, line string) (stop func()) {
	every, start := heartbeat, time.Now()
	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		t := time.NewTicker(every)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-t.C:
				if time.Since(w.lastWrite()) >= every {
					w.printf("      ... still running after %s: %s\n", time.Since(start).Round(time.Second), truncate(line, 100))
				}
			}
		}
	}()
	return func() { close(done); wg.Wait() }
}

// heartbeat is how long a command may stay quiet before run says it is still
// running.
var heartbeat = 20 * time.Second

// liveWriter collects a command's output and, when show is set, prints each
// line as it comes.
type liveWriter struct {
	out     io.Writer
	show    bool
	mu      sync.Mutex
	buf     bytes.Buffer
	partial []byte
	last    time.Time
}

func (w *liveWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.buf.Write(p)
	w.last = time.Now()
	if !w.show {
		return len(p), nil
	}
	w.partial = append(w.partial, p...)
	for {
		i := bytes.IndexAny(w.partial, "\r\n")
		if i < 0 {
			break
		}
		if l := strings.TrimSpace(string(w.partial[:i])); l != "" {
			fmt.Fprintf(w.out, "      %s\n", l)
		}
		w.partial = w.partial[i+1:]
	}
	return len(p), nil
}

func (w *liveWriter) flush() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if l := strings.TrimSpace(string(w.partial)); l != "" && w.show {
		fmt.Fprintf(w.out, "      %s\n", l)
	}
	w.partial = nil
}

func (w *liveWriter) touch() {
	w.mu.Lock()
	w.last = time.Now()
	w.mu.Unlock()
}

func (w *liveWriter) lastWrite() time.Time {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.last
}

func (w *liveWriter) printf(format string, a ...any) {
	w.mu.Lock()
	defer w.mu.Unlock()
	fmt.Fprintf(w.out, format, a...)
	w.last = time.Now()
}

// Confirm asks the operator to type "yes" on the terminal.
func (r *Runner) Confirm(prompt string) error {
	fmt.Fprintf(r.Out, "\n\033[1;33m%s\033[0m\n", prompt)
	if r.Yes {
		r.Logf("    --yes given: continuing without asking")
		return nil
	}
	tty, err := os.Open("/dev/tty")
	if err != nil {
		return fmt.Errorf("cannot open /dev/tty for confirmation (use an interactive session): %w", err)
	}
	defer tty.Close()
	fmt.Fprint(os.Stderr, "    Type yes to continue: ")
	line, _ := bufio.NewReader(tty).ReadString('\n')
	if strings.TrimSpace(line) != "yes" {
		return errors.New("not confirmed - nothing further done")
	}
	return nil
}

func shellJoin(name string, args []string) string {
	parts := []string{shellQuote(name)}
	for _, a := range args {
		parts = append(parts, shellQuote(a))
	}
	return strings.Join(parts, " ")
}

// shellQuote quotes s for a shell, if it needs quoting.
func shellQuote(s string) string {
	if s == "" {
		return "''"
	}
	if !strings.ContainsFunc(s, needsQuoting) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func needsQuoting(c rune) bool {
	safe := c >= 'a' && c <= 'z' ||
		c >= 'A' && c <= 'Z' ||
		c >= '0' && c <= '9' ||
		strings.ContainsRune("-_./:=,+@%", c)
	return !safe
}

// ticker says when a loop that takes a while should report progress again:
// every heartbeat.
type ticker struct{ next time.Time }

func newTicker() *ticker { return &ticker{next: time.Now().Add(heartbeat)} }

func (t *ticker) due() bool {
	if time.Now().Before(t.next) {
		return false
	}
	t.next = time.Now().Add(heartbeat)
	return true
}
