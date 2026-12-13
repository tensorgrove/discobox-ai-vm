package boat

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/discobox-ai/vm/pkg/machine"
)

// The scripts the driver runs in a guest, with sh, as root.
const (
	infoScript = `uname -m; hostname`
	bootScript = `cat /proc/sys/kernel/random/boot_id`
	// rebootScript reboots the guest without shutting its services down,
	// its filesystems unmounted clean. It returns before the reboot, which
	// would cut its connection.
	rebootScript = `(sleep 0.3; systemctl reboot --force) </dev/null >/dev/null 2>&1 &`
	// orderlyRebootScript reboots it with its services stopped first.
	orderlyRebootScript = `(sleep 0.3; systemctl reboot) </dev/null >/dev/null 2>&1 &`
	// killScript kills, with SIGKILL, every process whose environment or
	// argv holds the word execVar=$1, an exec's token (command), until a
	// pass of /proc finds none: it exits 0 then, and killStillRuns if one
	// is still there after about ten seconds. Its own words hold the token
	// alone, never the whole word, so it never finds itself. A process
	// killed and not yet reaped has neither, and is gone.
	killScript = `t="` + execVar + `=$1"
nl='
'
n=0
while :; do
	left=
	for d in /proc/[0-9]*; do
		for f in environ cmdline; do
			case "$nl$(tr '\0' '\n' 2>/dev/null <"$d/$f")$nl" in
			*"$nl$t$nl"*)
				kill -KILL "${d#/proc/}" 2>/dev/null
				left=1
				break;;
			esac
		done
	done 2>/dev/null
	[ -z "$left" ] && exit 0
	n=$((n+1))
	[ "$n" -lt 50 ] || exit 3
	sleep 0.2
done`
)

const (
	// killStillRuns is killScript's exit for a process it still finds.
	killStillRuns = 3
	// execVar is the variable each exec's process is given its token in,
	// so Close finds it in the guest (killScript): sshd delivers no signal
	// to a session of root's (seen Dec 13, 2026).
	execVar = "DISCO_VM_EXEC"
	// processKillLimit bounds Close's kill.
	processKillLimit = 90 * time.Second
)

// drainLimit is how long a command's output may stay quiet once the
// command has exited, before the rest is given up: what it left running in
// the background may hold its output open for good. Tests shorten it.
var drainLimit = 5 * time.Second

// command is the line the guest's sshd runs for req, with sh: the
// request's argv, in its directory ("/" when empty), as root or as another
// account with that account's own environment, with its variables, and token
// in execVar after them, so none of them replaces it. Every step is an
// exec, so the command is the session's own process.
func command(req machine.ExecRequest, token string) string {
	dir := req.Dir
	if dir == "" {
		dir = "/"
	}
	line := "exec "
	if req.User != "" && req.User != "root" {
		u := quote(req.User)
		line = "g=$(id -g -- " + u + ") && exec setpriv --reuid=" + u + ` --regid="$g" --init-groups --reset-env -- `
	}
	words := append([]string{"env", "-u", "SSH_CLIENT", "-u", "SSH_CONNECTION", "-C", dir, "--"}, req.Env...)
	words = append(words, execVar+"="+token)
	words = append(words, req.Argv...)
	for i, w := range words {
		words[i] = quote(w)
	}
	return line + strings.Join(words, " ")
}

// quote makes s one shell word.
func quote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// script is the request that runs a script with sh, with args after it as $1
// and on.
func script(text string, args ...string) machine.ExecRequest {
	return machine.ExecRequest{Argv: append([]string{"sh", "-c", text, "sh"}, args...)}
}

// exec starts req in the guest. ctx bounds starting it. A failure before
// the guest took the command is machine.ErrUnreachable; one after, which may
// have left it running, is machine.ErrUnavailable.
func (g *guestSSH) exec(ctx context.Context, req machine.ExecRequest) (*process, error) {
	ch, reqs, conn, err := g.session(ctx)
	if err != nil {
		return nil, err
	}
	p := &process{guest: g, ch: ch, conn: conn, token: rand.Text(), over: make(chan struct{})}
	go p.watch(reqs)
	startCtx, cancel := context.WithTimeout(ctx, openTimeout)
	defer cancel()
	// SendRequest takes no context: the session is closed under it.
	stop := context.AfterFunc(startCtx, func() { _ = ch.Close() })
	ok, err := ch.SendRequest("exec", true, ssh.Marshal(struct{ Command string }{command(req, p.token)}))
	stopped := stop()
	switch {
	case err == nil && ok && stopped:
		return p, nil
	case err == nil && !ok && stopped:
		_ = ch.Close()
		return nil, errors.New("boat: the guest's SSH server refused a command")
	}
	_ = ch.Close()
	// The command may have started all the same, and nobody will read it.
	go func() { _ = p.Close() }()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return nil, fmt.Errorf("boat: the guest did not answer a command's start: %w: %w", machine.ErrUnavailable, errors.Join(err, startCtx.Err()))
}

// process is one exec: an SSH session, whose connection it holds until it
// is over.
type process struct {
	guest *guestSSH
	ch    ssh.Channel
	conn  *sshConn
	token string

	// over is closed once the command has exited, or its session ended
	// without saying so. exited and code are set before it.
	over     chan struct{}
	overOnce sync.Once
	exited   atomic.Bool
	code     int
	killed   atomic.Bool

	writeMu   sync.Mutex
	closeOnce sync.Once
	closeErr  error
}

var _ machine.Process = (*process)(nil)

// watch reads what the guest's sshd says of the session: how its command
// ended, which it says as soon as it has, its output still coming. The
// connection is released once the session is over.
func (p *process) watch(reqs <-chan *ssh.Request) {
	for req := range reqs {
		switch req.Type {
		case "exit-status":
			var m struct{ Status uint32 }
			if ssh.Unmarshal(req.Payload, &m) == nil {
				p.end(int(m.Status)) //nolint:gosec // G115: an exit status is a byte
			}
		case "exit-signal":
			var m struct {
				Signal     string
				CoreDumped bool
				Error      string
				Lang       string
			}
			if ssh.Unmarshal(req.Payload, &m) == nil {
				p.end(128 + signals[m.Signal])
			}
		}
		if req.WantReply {
			_ = req.Reply(false, nil)
		}
	}
	p.overOnce.Do(func() { close(p.over) })
	p.guest.release(p.conn)
}

// signals are the numbers of the signals SSH names, for an exit code as a
// shell gives one.
var signals = map[string]int{"HUP": 1, "INT": 2, "QUIT": 3, "ILL": 4, "ABRT": 6, "FPE": 8, "KILL": 9, "USR1": 10, "SEGV": 11, "USR2": 12, "PIPE": 13, "ALRM": 14, "TERM": 15}

func (p *process) end(code int) {
	p.overOnce.Do(func() {
		p.code = code
		p.exited.Store(true)
		close(p.over)
	})
}

// Write sends bytes to the command's stdin, waiting while it reads none.
func (p *process) Write(b []byte) (int, error) {
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	n, err := p.ch.Write(b)
	return n, p.stdinError(err)
}

func (p *process) stdinError(err error) error {
	switch {
	case err == nil:
		return nil
	case p.exited.Load():
		return fmt.Errorf("boat: exec stdin: the command has exited: %w", err)
	case p.killed.Load():
		return fmt.Errorf("boat: exec stdin: the command was killed: %w", err)
	}
	return fmt.Errorf("boat: exec stdin: %w: %w", machine.ErrUnavailable, err)
}

// CloseStdin ends the command's stdin. One that has exited has none.
func (p *process) CloseStdin() error {
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	err := p.ch.CloseWrite()
	if err != nil && (p.exited.Load() || p.killed.Load()) {
		return nil
	}
	return p.stdinError(err)
}

// outputReader reads one of a session's streams, and notes when it last
// gave something and whether its reader is still busy with it.
type outputReader struct {
	r    io.Reader
	last atomic.Int64
	busy atomic.Bool
}

func (o *outputReader) Read(b []byte) (int, error) {
	o.busy.Store(false)
	n, err := o.r.Read(b)
	if n > 0 {
		o.busy.Store(true)
		o.last.Store(time.Now().UnixNano())
	}
	return n, err
}

// Wait copies the command's output to stdout and stderr until it exits, and
// returns its exit code. Output the guest has sent is never dropped: a
// caller that reads slowly holds the command up. Once the command has
// exited, a stream something it left behind holds open is given up after
// drainLimit without a byte. A session that ended with no exit code is
// machine.ErrUnavailable: the command may still run.
func (p *process) Wait(stdout, stderr io.Writer) (int, error) {
	if stdout == nil {
		stdout = io.Discard
	}
	if stderr == nil {
		stderr = io.Discard
	}
	// A caller may give one writer for both, so every write goes through
	// one lock.
	var mu sync.Mutex
	out, errOut := &lockedWriter{mu: &mu, w: stdout}, &lockedWriter{mu: &mu, w: stderr}
	readers := []*outputReader{{r: p.ch}, {r: p.ch.Stderr()}}
	var wg sync.WaitGroup
	for i, w := range []*lockedWriter{out, errOut} {
		// A writer that fails is read past, so the command never waits on
		// it, and its error is returned once the command ends.
		wg.Go(func() {
			_, _ = io.Copy(w, readers[i])
			_, _ = io.Copy(io.Discard, readers[i])
		})
	}
	read := make(chan struct{})
	go func() { wg.Wait(); close(read) }()
	p.drain(readers, read)
	<-read
	// Both streams ended: the exit is said by now, or comes next, or the
	// connection ends.
	<-p.over
	switch {
	case !p.exited.Load() && p.killed.Load():
		return -1, errors.New("boat: exec: the command was killed")
	case !p.exited.Load():
		return -1, fmt.Errorf("boat: exec: the connection to the guest ended before the command did: %w", machine.ErrUnavailable)
	case out.err != nil:
		return p.code, fmt.Errorf("boat: exec: write its stdout: %w", out.err)
	case errOut.err != nil:
		return p.code, fmt.Errorf("boat: exec: write its stderr: %w", errOut.err)
	}
	return p.code, nil
}

// drain waits until both streams are read to their end (read is closed), or
// until the command has exited and they have been quiet for drainLimit, and
// then ends them.
func (p *process) drain(readers []*outputReader, read <-chan struct{}) {
	select {
	case <-read:
		return
	case <-p.over:
	}
	quiet := time.Now()
	for {
		select {
		case <-read:
			return
		case <-time.After(drainLimit / 10):
		}
		for _, r := range readers {
			if last := time.Unix(0, r.last.Load()); last.After(quiet) {
				quiet = last
			}
			if r.busy.Load() {
				quiet = time.Now()
			}
		}
		if time.Since(quiet) > drainLimit {
			_ = p.ch.Close()
			return
		}
	}
}

// Close kills the command where it has not exited, by its token, in a
// session of its own, since its connection may be the one that broke, and
// ends its session. It is nil once the guest says nothing of the command
// runs, or the machine itself is stopped.
func (p *process) Close() error {
	p.closeOnce.Do(func() {
		defer p.ch.Close()
		if p.exited.Load() {
			return
		}
		p.killed.Store(true)
		p.closeErr = p.guest.kill(p.token)
	})
	return p.closeErr
}

// kill runs killScript for an exec's token.
func (g *guestSSH) kill(token string) error {
	ctx, cancel := context.WithTimeout(context.Background(), processKillLimit)
	defer cancel()
	code, _, stderr, err := g.run(ctx, script(killScript, token))
	switch {
	case errors.Is(err, machine.ErrNotRunning):
		return nil
	case err != nil:
		return fmt.Errorf("boat: kill a command, which may still be running: %w", err)
	case code == killStillRuns:
		return errors.New("boat: a command killed is still running")
	case code != 0:
		return fmt.Errorf("boat: kill a command, which may still be running: exit %d: %s", code, bytes.TrimSpace(stderr))
	}
	return nil
}

// run runs req to its end with no input and returns its exit code, stdout,
// and stderr. It ends with ctx, whatever the guest does.
func (g *guestSSH) run(ctx context.Context, req machine.ExecRequest) (int, []byte, []byte, error) {
	p, err := g.exec(ctx, req)
	if err != nil {
		return -1, nil, nil, err
	}
	stop := context.AfterFunc(ctx, func() { _ = p.ch.Close() })
	defer stop()
	defer p.ch.Close()
	_ = p.CloseStdin()
	var out, errOut bytes.Buffer
	code, err := p.Wait(&out, &errOut)
	if err != nil && ctx.Err() != nil {
		err = fmt.Errorf("%w: %w", ctx.Err(), err)
	}
	return code, out.Bytes(), errOut.Bytes(), err
}

// lockedWriter writes to w under mu, which the writers of one process
// share, and keeps the first error a write of its own returned, a short
// write among them.
type lockedWriter struct {
	mu  *sync.Mutex
	w   io.Writer
	err error
}

func (l *lockedWriter) Write(b []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	n, err := l.w.Write(b)
	if err == nil && n < len(b) {
		err = io.ErrShortWrite
	}
	if err != nil && l.err == nil {
		l.err = err
	}
	return n, err
}

// guestMachine is a running sandbox. Nothing ties it to this process: Boat
// runs it, and any number of processes may hold one (Attach). It watches
// the sandbox's state only once something asks whether it stopped.
type guestMachine struct {
	d        *Driver
	id, name string
	guest    *guestSSH
	done     chan struct{}
	err      error
	once     sync.Once
	watching sync.Once
	killed   atomic.Bool
	// last is the state watch last read, so a Kill that runs out of time
	// says what Boat was answering.
	last atomic.Value
	// killLimit bounds Kill's wait for the sandbox to stop.
	killLimit time.Duration
}

var _ machine.Machine = (*guestMachine)(nil)

func (d *Driver) machine(id, name string) *guestMachine {
	return &guestMachine{d: d, id: id, name: name, guest: d.guest(id), done: make(chan struct{}), killLimit: waitLimit}
}

// Exec starts req in the guest, over SSH. The process is not bound to ctx,
// which only bounds starting it.
func (m *guestMachine) Exec(ctx context.Context, req machine.ExecRequest) (machine.Process, error) {
	if len(req.Argv) == 0 {
		return nil, errors.New("boat: exec of nothing")
	}
	select {
	case <-m.done:
		return nil, fmt.Errorf("boat: %s is stopped", m.name)
	default:
	}
	p, err := m.guest.exec(ctx, req)
	if err != nil {
		return nil, err
	}
	return p, nil
}

// CopyTo is unsupported: Boat's file API writes a file at a time, and the
// core copies over Exec (Capabilities.Copy).
func (*guestMachine) CopyTo(context.Context, string, io.Reader) error {
	return fmt.Errorf("boat: copy in: %w", machine.ErrUnsupported)
}

// CopyFrom is unsupported, as CopyTo is.
func (*guestMachine) CopyFrom(context.Context, string) (io.ReadCloser, error) {
	return nil, fmt.Errorf("boat: copy out: %w", machine.ErrUnsupported)
}

func (m *guestMachine) Info(ctx context.Context) (machine.GuestInfo, error) {
	code, out, stderr, err := m.guest.run(ctx, script(infoScript))
	if err == nil && code != 0 {
		err = fmt.Errorf("exit %d: %s", code, bytes.TrimSpace(stderr))
	}
	if err != nil {
		return machine.GuestInfo{}, fmt.Errorf("boat: info: %w", err)
	}
	lines := strings.Fields(string(out))
	if len(lines) != 2 {
		return machine.GuestInfo{}, fmt.Errorf("boat: info: the guest answered %q", out)
	}
	arch := map[string]string{"x86_64": "amd64", "aarch64": "arm64"}[lines[0]]
	if arch == "" {
		arch = lines[0]
	}
	return machine.GuestInfo{OS: string(machine.Linux), Arch: arch, Hostname: lines[1]}, nil
}

// Shutdown flushes the guest's writes and asks Boat's stop, which saves its
// files as they are; it returns once Boat has accepted it, and Done closes
// when Boat says the sandbox stopped. Boat shuts nothing in the guest down,
// and a guest that powered itself off would hold Boat's stop up (DESIGN.md).
// A flush that fails is an error, and no stop is asked: the caller's
// fallback is Kill. A reboot is the guest's own, its services stopped
// first; the sandbox runs on through it.
func (m *guestMachine) Shutdown(ctx context.Context, reboot bool) error {
	what := "flush its writes"
	req := machine.ExecRequest{Argv: []string{"sync"}}
	if reboot {
		what, req = "reboot it", script(orderlyRebootScript)
	}
	code, _, stderr, err := m.guest.run(ctx, req)
	if errors.Is(err, machine.ErrNotRunning) {
		return nil
	}
	if err == nil && code != 0 {
		err = fmt.Errorf("exit %d: %s", code, bytes.TrimSpace(stderr))
	}
	if err != nil {
		return fmt.Errorf("boat: shut %s down: %s: %w", m.name, what, err)
	}
	m.guest.forget()
	if reboot {
		return nil
	}
	if err := m.d.api.stop(ctx, m.id, false); err != nil && !isNotFound(err) {
		return fmt.Errorf("boat: stop %s: %w", m.name, err)
	}
	return nil
}

func (m *guestMachine) watched() <-chan struct{} {
	m.watching.Do(func() { go m.watch() })
	return m.done
}

// giveUp is how long watch reads an API that answers nothing but errors
// before it gives the machine up.
const giveUp = 5 * time.Minute

// watch polls the sandbox's state until it has stopped.
func (m *guestMachine) watch() {
	failing := time.Time{}
	for {
		time.Sleep(2 * m.d.poll)
		sb, err := m.d.api.sandbox(context.Background(), m.id)
		switch {
		case isNotFound(err):
			m.finish(fmt.Errorf("boat: the sandbox of %s was deleted", m.name))
			return
		case err != nil:
			if failing.IsZero() {
				failing = time.Now()
			} else if time.Since(failing) > giveUp {
				m.finish(fmt.Errorf("boat: gave up on %s: %w", m.name, err))
				return
			}
			continue
		}
		failing = time.Time{}
		m.last.Store(sb.State + sb.said())
		switch {
		case sb.State == stateArchived:
			m.finish(nil)
			return
		case sb.up() && m.d.off(context.Background(), sb):
			// The guest powered itself off, which Boat does not tell.
			m.finish(nil)
			return
		case sb.failed():
			m.finish(fmt.Errorf("boat: %s is %s%s", m.name, sb.State, sb.said()))
			return
		}
	}
}

func (m *guestMachine) finish(err error) {
	m.once.Do(func() {
		if !m.killed.Load() {
			m.err = err
		}
		m.guest.forget()
		close(m.done)
	})
}

// Kill stops the sandbox without a flush and waits for it, for killLimit at
// most. Boat refuses to stop one whose disk it can't save, as a guest that
// powered itself off leaves it: the stop is then forced, which keeps Boat's
// last save and loses what was written after it. A kill is all that does
// so.
func (m *guestMachine) Kill(ctx context.Context) error {
	select {
	case <-m.done:
		return nil
	default:
	}
	m.killed.Store(true)
	ctx, cancel := context.WithTimeout(ctx, m.killLimit)
	defer cancel()
	if err := m.d.api.stop(ctx, m.id, false); err != nil && !isNotFound(err) {
		return fmt.Errorf("boat: stop %s: %w", m.name, err)
	}
	m.guest.forget()
	done, forced := m.watched(), false
	for {
		select {
		case <-done:
			return nil
		case <-ctx.Done():
			last, _ := m.last.Load().(string)
			if last == "" {
				last = "unknown"
			}
			return fmt.Errorf("boat: %s did not stop and may still be running: Boat last reported it %s: %w", m.name, last, ctx.Err())
		case <-time.After(m.d.poll):
		}
		if forced {
			continue
		}
		sb, err := m.d.api.sandbox(ctx, m.id)
		if err != nil || sb.Stop == nil || sb.Stop.Status != "failing" && sb.Stop.Status != "failed" {
			continue
		}
		forced = m.d.api.stop(ctx, m.id, true) == nil
	}
}

// Pause is unsupported: Boat has only a stop, which keeps the disk.
func (*guestMachine) Pause(context.Context) error {
	return fmt.Errorf("boat: Boat has no pause: %w", machine.ErrUnsupported)
}

func (m *guestMachine) Done() <-chan struct{} { return m.watched() }

func (m *guestMachine) Err() error {
	<-m.watched()
	return m.err
}

// Dial is unsupported: a guest's port is reached only at its URL (Service).
func (*guestMachine) Dial(context.Context, uint32) (net.Conn, error) {
	return nil, fmt.Errorf("boat: a guest port: %w", machine.ErrUnsupported)
}
