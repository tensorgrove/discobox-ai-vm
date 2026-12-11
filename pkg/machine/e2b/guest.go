package e2b

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/discobox-ai/vm/pkg/machine"
)

// guestMachine is a running sandbox. Nothing ties it to this process: E2B
// runs it, and any number of processes may hold one (Attach). It watches
// the sandbox's state only once something asks whether it stopped.
type guestMachine struct {
	d        *Driver
	id, name string
	envd     *envd
	done     chan struct{}
	err      error
	once     sync.Once
	watching sync.Once
	ctx      context.Context
	cancel   context.CancelFunc
	killed   atomic.Bool
}

var _ machine.Machine = (*guestMachine)(nil)

func (d *Driver) machine(sb sandbox, name string) *guestMachine {
	ctx, cancel := context.WithCancel(context.Background())
	return &guestMachine{d: d, id: sb.ID, name: name, envd: d.api.envd(sb), done: make(chan struct{}), ctx: ctx, cancel: cancel}
}

// Exec starts req as a process of envd, as root unless req names a user.
// The process is not bound to ctx, which only bounds starting it.
func (m *guestMachine) Exec(ctx context.Context, req machine.ExecRequest) (machine.Process, error) {
	select {
	case <-m.done:
		return nil, fmt.Errorf("e2b: %s is stopped: %w", m.name, machine.ErrNotRunning)
	default:
	}
	return m.envd.start(ctx, req)
}

// CopyTo is unsupported: the core copies over Exec (Capabilities.Copy).
// envd's file API writes one file at a time, without the tar stream's
// modes and links.
func (m *guestMachine) CopyTo(context.Context, string, io.Reader) error {
	return fmt.Errorf("e2b: a copy through the driver: %w", machine.ErrUnsupported)
}

// CopyFrom is unsupported, as CopyTo is.
func (m *guestMachine) CopyFrom(context.Context, string) (io.ReadCloser, error) {
	return nil, fmt.Errorf("e2b: a copy through the driver: %w", machine.ErrUnsupported)
}

// run runs a shell script to its end, and fails on a nonzero exit.
func (m *guestMachine) run(ctx context.Context, script string) (string, error) {
	var out, stderr bytes.Buffer
	code, err := machine.Run(ctx, m, machine.ExecRequest{Argv: []string{"/bin/sh", "-c", script}}, nil, &out, &stderr)
	if err == nil && code != 0 {
		err = fmt.Errorf("exit %d: %s", code, bytes.TrimSpace(stderr.Bytes()))
	}
	return out.String(), err
}

func (m *guestMachine) Info(ctx context.Context) (machine.GuestInfo, error) {
	out, err := m.run(ctx, "uname -m; hostname")
	if err != nil {
		return machine.GuestInfo{}, fmt.Errorf("e2b: info: %w", err)
	}
	f := strings.Fields(out)
	if len(f) != 2 {
		return machine.GuestInfo{}, fmt.Errorf("e2b: info: the guest answered %q", out)
	}
	arch := map[string]string{"x86_64": "amd64", "aarch64": "arm64"}[f[0]]
	if arch == "" {
		arch = f[0]
	}
	return machine.GuestInfo{OS: string(machine.Linux), Arch: arch, Hostname: f[1]}, nil
}

// systemState is what systemd says of the guest
// (systemctl is-system-running): running, degraded, starting, and so on.
func (m *guestMachine) systemState(ctx context.Context) (string, error) {
	var out bytes.Buffer
	// It exits nonzero for any state but running, so the state is read
	// from its output alone.
	_, err := machine.Run(ctx, m, machine.ExecRequest{Argv: []string{"systemctl", "is-system-running"}}, nil, &out, io.Discard)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(out.String()), nil
}

// ready waits, within waitLimit, until envd answers and systemd has
// settled: running, or degraded (E2B's base boots with a unit failed,
// Dec 11, 2026). A guest operation before then may fail as envd starts.
func (m *guestMachine) ready(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, waitLimit)
	defer cancel()
	var last string
	var lastErr error
	for {
		state, err := m.systemState(ctx)
		switch {
		case err == nil && (state == "running" || state == "degraded"):
			return nil
		case err == nil:
			last = state
		default:
			lastErr = err
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("e2b: %s's guest did not settle within %s (systemd %q): %w", m.name, waitLimit, last, errors.Join(lastErr, machine.ErrUnreachable))
		case <-time.After(m.d.poll):
		}
	}
}

// Shutdown flushes the guest's writes and stops the sandbox, which E2B
// does by pausing it with its disk alone. Nothing in the guest is shut
// down in order. A reboot is a stop and a start.
func (m *guestMachine) Shutdown(ctx context.Context, reboot bool) error {
	_, _ = m.run(ctx, "sync")
	if err := m.d.stop(ctx, m.id); err != nil {
		return err
	}
	if reboot {
		if _, err := m.d.api.connect(ctx, m.id); err != nil {
			return fmt.Errorf("e2b: start %s again: %w", m.name, err)
		}
	}
	return nil
}

func (m *guestMachine) watched() <-chan struct{} {
	m.watching.Do(func() { go m.watch() })
	return m.done
}

// watch reads the sandbox until it is not running. An API that stops
// answering gives the machine up after a while rather than hold its
// caller forever.
func (m *guestMachine) watch() {
	failing := time.Time{}
	for {
		select {
		case <-m.ctx.Done():
			return
		case <-time.After(m.d.poll * 2):
		}
		sb, err := m.d.api.sandbox(m.ctx, m.id)
		switch {
		case isNotFound(err):
			m.finish(fmt.Errorf("e2b: sandbox of %s was deleted", m.name))
			return
		case err != nil:
			if failing.IsZero() {
				failing = time.Now()
			} else if time.Since(failing) > 5*time.Minute {
				m.finish(fmt.Errorf("e2b: gave up on %s: %w", m.name, err))
				return
			}
			continue
		}
		failing = time.Time{}
		// A pause with the memory kept is not a stop, and one whose mode
		// E2B has yet to read is neither yet.
		if sb.State != stateRunning && sb.PauseMode != "" && sb.PauseMode != pauseFull {
			m.finish(nil)
			return
		}
	}
}

func (m *guestMachine) finish(err error) {
	m.once.Do(func() {
		if !m.killed.Load() {
			m.err = err
		}
		m.cancel()
		close(m.done)
	})
}

// Kill stops the sandbox without a flush and waits until E2B reads it
// stopped, within waitLimit.
func (m *guestMachine) Kill(ctx context.Context) error {
	m.killed.Store(true)
	m.watched()
	sb, err := m.d.api.sandbox(ctx, m.id)
	if isNotFound(err) {
		m.finish(nil)
		return nil
	}
	if err != nil {
		return fmt.Errorf("e2b: kill %s: %w", m.name, err)
	}
	if sb.State == stateRunning {
		if err := m.d.stop(ctx, m.id); err != nil {
			return fmt.Errorf("e2b: kill %s: %w", m.name, err)
		}
	}
	m.finish(nil)
	return nil
}

// Pause pauses the sandbox with its memory, and returns once E2B reads it
// paused so. One stopped is machine.ErrNotRunning.
func (m *guestMachine) Pause(ctx context.Context) error {
	sb, err := m.d.api.sandbox(ctx, m.id)
	if err != nil {
		return fmt.Errorf("e2b: %s: %w", m.name, err)
	}
	switch stateOf(sb) {
	case machine.StatePaused:
		return nil
	case machine.StateStopped:
		return fmt.Errorf("e2b: %s is stopped: %w", m.name, machine.ErrNotRunning)
	}
	if err := m.d.api.pause(ctx, m.id, true); err != nil && !isConflict(err) {
		return fmt.Errorf("e2b: pause %s: %w", m.name, err)
	}
	sb, err = m.d.waitFor(ctx, m.id, func(sb sandbox) bool { return sb.State == statePaused && sb.PauseMode != "" })
	if err != nil {
		return err
	}
	if sb.PauseMode != pauseFull {
		return fmt.Errorf("e2b: %s was paused without its memory: %w", m.name, machine.ErrNotRunning)
	}
	return nil
}

func (m *guestMachine) Done() <-chan struct{} { return m.watched() }

func (m *guestMachine) Err() error {
	<-m.watched()
	return m.err
}

// Dial is unsupported: E2B reaches a sandbox's port only at its URL.
func (m *guestMachine) Dial(context.Context, uint32) (net.Conn, error) {
	return nil, fmt.Errorf("e2b: a guest port: %w", machine.ErrUnsupported)
}
