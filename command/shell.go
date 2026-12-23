package command

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

// shTimeout and shCap bound a sh command: its run time and the characters of
// output the model gets back.
const (
	shTimeout = 60 * time.Second
	shCap     = 2000
)

var (
	shMu   sync.Mutex
	shStop = map[int]context.CancelFunc{}
	shN    int
	shRun  sync.WaitGroup
	shQuit bool
)

// sh starts a one-line command or a block ("<<", its lines, "end") and
// returns at once. When it ends, the loop gets "sh exit N: CMD" and the output.
func sh(c Cmd, e *Env) error {
	script, name := c.Text, c.Text
	if lines := strings.Split(c.Text, "\n"); len(lines) > 1 {
		script = strings.Join(lines[1:len(lines)-1], "\n")
		name = fmt.Sprintf("<< (%d lines)", len(lines)-2)
	}
	if strings.TrimSpace(script) == "" {
		return fmt.Errorf("want sh CMD, or sh << then lines then end")
	}
	if risky, reason := NeedsShellConfirmation(script); risky {
		confirmFn := confirmShellDefault
		if e != nil && e.ConfirmShell != nil {
			confirmFn = e.ConfirmShell
		}
		if !confirmFn(script, reason) {
			if e != nil && e.Line != nil {
				e.Line(fmt.Sprintf("sh cancelled: user declined confirmation (%s): %s", reason, name))
			}
			return fmt.Errorf("user declined confirmation (%s)", reason)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), shTimeout)
	cmd := shell(ctx, script)
	out := &capped{}
	cmd.Stdout, cmd.Stderr = out, out
	shMu.Lock()
	err := errors.New("OpenDive is quitting")
	if !shQuit {
		err = cmd.Start()
	}
	if err != nil {
		shMu.Unlock()
		cancel()
		return err
	}
	shN++
	key := shN
	shStop[key] = cancel
	shRun.Add(1)
	shMu.Unlock()
	go func() {
		cmd.Wait()
		shRun.Done()
		shMu.Lock()
		delete(shStop, key)
		shMu.Unlock()
		status := fmt.Sprintf("exit %d", cmd.ProcessState.ExitCode())
		switch {
		case errors.Is(ctx.Err(), context.DeadlineExceeded):
			status = fmt.Sprintf("stopped after %v", shTimeout)
		case ctx.Err() != nil:
			status = "stopped by the user"
		}
		cancel()
		o := clip(strings.TrimRight(strings.ReplaceAll(strings.ToValidUTF8(out.String(), "?"), "\r\n", "\n"), "\n"))
		r := "sh " + status + ": " + name
		if o != "" {
			r += "\n" + o
		}
		if why := denied(o); why != "" {
			r += "\n" + why
		}
		e.Line(r)
	}()
	return nil
}

// StopShells ends every sh command still running (the user's stop).
func StopShells() {
	shMu.Lock()
	defer shMu.Unlock()
	for _, cancel := range shStop {
		cancel()
	}
}

// QuitShells is StopShells for good: no sh command starts after it, and it
// returns when they have ended (at most shell's WaitDelay), so that none
// outlives OpenDive.
func QuitShells() {
	shMu.Lock()
	shQuit = true
	shMu.Unlock()
	StopShells()
	shRun.Wait()
}

// clip keeps the head and the tail of a long output.
func clip(s string) string {
	if len(s) <= shCap {
		return s
	}
	return strings.ToValidUTF8(s[:shCap/2], "") + fmt.Sprintf("\n... %d characters cut ...\n", len(s)-shCap) + strings.ToValidUTF8(s[len(s)-shCap/2:], "")
}

// capped is an output buffer that stops growing at 1 MB.
type capped struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (c *capped) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.b.Len() < 1<<20 {
		c.b.Write(p)
	}
	return len(p), nil
}

func (c *capped) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.b.String()
}
