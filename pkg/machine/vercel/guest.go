package vercel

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

// A vercel guest's operations are commands of its session (process.go), with
// no agent of disco-vm's in the guest (ADR 26-11-03-676), each entering
// systemd's namespaces (systemd.go). The driver has no copy of its own: the
// core copies over its commands (Capabilities.Copy, ADR 26-12-10-283).

// infoScript is what Info runs, with sh, as root. It asks uname, not
// hostname, which Vercel's Arch Linux image does not have.
const infoScript = `uname -m; uname -n`

// commandOf is the argv a command runs for req: enterScript's, which runs
// its argv in systemd's namespaces, in its directory ("/" when empty), as
// root or as another account, with that account's HOME.
func commandOf(req machine.ExecRequest, token string) []string {
	dir := req.Dir
	if dir == "" {
		dir = "/"
	}
	return append([]string{"sh", "-c", enterScript, "sh", token, dir, req.User}, req.Argv...)
}

// envOf is a request's variables as Vercel takes them: never in the
// command's arguments, which Vercel keeps and lists.
func envOf(req machine.ExecRequest) map[string]string {
	if len(req.Env) == 0 {
		return nil
	}
	env := map[string]string{}
	for _, kv := range req.Env {
		if k, v, ok := strings.Cut(kv, "="); ok {
			env[k] = v
		}
	}
	return env
}

// guestMachine is a session of a VM's sandbox: the VM from one start to its
// stop. Nothing ties it to this process: Vercel runs it, and any number of
// processes may hold one (Attach). It watches the session's status only
// once something asks whether it stopped.
type guestMachine struct {
	api           *api
	session, name string
	done          chan struct{}
	err           error
	once          sync.Once
	watching      sync.Once
	ctx           context.Context
	stop          context.CancelFunc
	killed        atomic.Bool
	// poll is how often a wait reads the session.
	poll time.Duration
}

var _ machine.Machine = (*guestMachine)(nil)

func newMachine(a *api, session, name string, poll time.Duration) *guestMachine {
	ctx, stop := context.WithCancel(context.Background())
	return &guestMachine{api: a, session: session, name: name, done: make(chan struct{}), ctx: ctx, stop: stop, poll: poll}
}

// Exec starts req as a command of the session. The process is not bound to
// ctx, which only bounds starting it.
func (m *guestMachine) Exec(ctx context.Context, req machine.ExecRequest) (machine.Process, error) {
	if len(req.Argv) == 0 {
		return nil, errors.New("vercel: exec of nothing")
	}
	token := newToken()
	p, err := m.api.startProcess(ctx, m.session, commandOf(req, token), envOf(req), token, true)
	if err != nil {
		return nil, err
	}
	return &execProcess{p: p}, nil
}

// execProcess is a process as machine.Process.
type execProcess struct {
	p *process

	closeOnce sync.Once
	closeErr  error
}

func (e *execProcess) Write(b []byte) (int, error)                { return e.p.Write(b) }
func (e *execProcess) CloseStdin() error                          { return e.p.CloseStdin() }
func (e *execProcess) Wait(stdout, stderr io.Writer) (int, error) { return e.p.Wait(stdout, stderr) }

// Close kills the process if it still runs, and ends its output stream.
func (e *execProcess) Close() error {
	e.closeOnce.Do(func() { e.closeErr = e.p.Kill() })
	return e.closeErr
}

// CopyTo is unsupported: the core copies over Exec (Capabilities.Copy).
func (m *guestMachine) CopyTo(context.Context, string, io.Reader) error {
	return fmt.Errorf("vercel: copy in: %w", machine.ErrUnsupported)
}

// CopyFrom is unsupported, as CopyTo is.
func (m *guestMachine) CopyFrom(context.Context, string) (io.ReadCloser, error) {
	return nil, fmt.Errorf("vercel: copy out: %w", machine.ErrUnsupported)
}

func (m *guestMachine) Info(ctx context.Context) (machine.GuestInfo, error) {
	var out, stderr bytes.Buffer
	code, err := machine.Run(ctx, m, machine.ExecRequest{Argv: []string{"sh", "-c", infoScript}}, nil, &out, &stderr)
	if err == nil && code != 0 {
		err = fmt.Errorf("exit %d: %s", code, bytes.TrimSpace(stderr.Bytes()))
	}
	if err != nil {
		return machine.GuestInfo{}, fmt.Errorf("vercel: info: %w", err)
	}
	lines := strings.Fields(out.String())
	if len(lines) != 2 {
		return machine.GuestInfo{}, fmt.Errorf("vercel: info: the guest answered %q", out.String())
	}
	arch := map[string]string{"x86_64": "amd64", "aarch64": "arm64"}[lines[0]]
	if arch == "" {
		arch = lines[0]
	}
	return machine.GuestInfo{OS: string(machine.Linux), Arch: arch, Hostname: lines[1]}, nil
}

// Shutdown kills systemd and flushes the guest's writes (haltScript), then
// stops the session, which answers once Vercel keeps its disk. Nothing in
// the guest is shut down in order: a discobox has no shutdown to run. A
// flush that fails is an error, and no stop is asked: the caller's fallback
// is Kill. A reboot is refused: a stop and a start would leave the start in
// a goroutine of this process.
func (m *guestMachine) Shutdown(ctx context.Context, reboot bool) error {
	if reboot {
		return fmt.Errorf("vercel: a reboot: %w", machine.ErrUnsupported)
	}
	s, err := m.api.session(ctx, m.session)
	if isNotFound(err) || err == nil && s.ended() {
		return nil
	}
	if err != nil {
		return fmt.Errorf("vercel: %s: %w", m.name, err)
	}
	if s.Status == statusRunning {
		if err := m.halt(ctx); err != nil && !errors.Is(err, machine.ErrNotRunning) {
			return err
		}
	}
	return m.stopSession(ctx)
}

// Kill stops the session and waits for it to stop. Vercel has no power cut:
// a stop keeps the disk as it is, with no word to the guest, so nothing is
// flushed first.
func (m *guestMachine) Kill(ctx context.Context) error {
	m.killed.Store(true)
	err := m.stopSession(ctx)
	if err == nil {
		m.finish(nil)
	}
	return err
}

// stopLimit bounds a wait for a session to stop, its disk kept.
const stopLimit = 10 * time.Minute

// stopSession stops the session and waits until it has. One whose disk
// Vercel could not keep is an error: what was written since the last stop
// is gone. A session that is gone has stopped.
func (m *guestMachine) stopSession(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, stopLimit)
	defer cancel()
	// The session is read beside the stop, which answers once the disk is
	// kept, however long that takes: an answer that never comes is not
	// waited for (readLimit).
	answer := make(chan error, 1)
	ask := func() { _, err := m.api.stop(ctx, m.session); answer <- err }
	go ask()
	asking := true
	var serr error
	for {
		select {
		case <-ctx.Done():
			return fmt.Errorf("vercel: %s has not stopped, and may still be running: %w", m.name, errors.Join(ctx.Err(), serr))
		case serr = <-answer:
			// A stop that failed may have stopped it: the session says.
			asking = false
			if serr != nil && !isNotFound(serr) && !isStopped(serr) && !mayHaveHappened(serr) {
				return fmt.Errorf("vercel: stop %s: %w", m.name, serr)
			}
		case <-time.After(m.poll):
		}
		s, err := m.api.session(ctx, m.session)
		switch {
		case isNotFound(err):
			return nil
		case err != nil && !mayHaveHappened(err):
			return fmt.Errorf("vercel: stop %s: %w", m.name, err)
		case err == nil && s.Status == statusStopped:
			return nil
		case err == nil && s.ended():
			return fmt.Errorf("vercel: stop %s: its session %s is %s, so its disk may be as it was at its last stop", m.name, m.session, s.Status)
		case err == nil && s.Status == statusRunning && !asking && serr != nil:
			asking = true
			go ask()
		}
	}
}

func (m *guestMachine) watched() <-chan struct{} {
	m.watching.Do(func() { go m.watch() })
	return m.done
}

// giveUpAfter is how long Vercel may not answer before watch gives the
// machine up, rather than hold its caller forever.
const giveUpAfter = 5 * time.Minute

// watch polls the session until it has ended.
func (m *guestMachine) watch() {
	failing := time.Time{}
	for {
		select {
		case <-m.ctx.Done():
			return
		case <-time.After(m.poll * 2):
		}
		s, err := m.api.session(m.ctx, m.session)
		switch {
		case isNotFound(err):
			m.finish(fmt.Errorf("vercel: the sandbox of %s was deleted", m.name))
			return
		case err != nil:
			if failing.IsZero() {
				failing = time.Now()
			} else if time.Since(failing) > giveUpAfter {
				m.finish(fmt.Errorf("vercel: gave up on %s: %w", m.name, err))
				return
			}
			continue
		}
		failing = time.Time{}
		if !s.ended() {
			continue
		}
		if s.Status != statusStopped {
			m.finish(fmt.Errorf("vercel: the session of %s is %s", m.name, s.Status))
			return
		}
		m.finish(nil)
		return
	}
}

func (m *guestMachine) finish(err error) {
	m.once.Do(func() {
		if !m.killed.Load() {
			m.err = err
		}
		m.stop()
		close(m.done)
	})
}

// Pause is unsupported: Vercel keeps a stopped sandbox's disk and no
// memory.
func (m *guestMachine) Pause(context.Context) error {
	return fmt.Errorf("vercel: a pause, as Vercel keeps no sandbox's memory: %w", machine.ErrUnsupported)
}

func (m *guestMachine) Done() <-chan struct{} { return m.watched() }

func (m *guestMachine) Err() error {
	<-m.watched()
	return m.err
}

// Dial is unsupported: Vercel reaches a sandbox's port only at its URL
// (Service).
func (m *guestMachine) Dial(context.Context, uint32) (net.Conn, error) {
	return nil, fmt.Errorf("vercel: a guest port: %w", machine.ErrUnsupported)
}
