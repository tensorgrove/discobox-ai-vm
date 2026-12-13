package vercel

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sync"
	"sync/atomic"
	"time"

	"github.com/discobox-ai/vm/internal/fsutil"
	"github.com/discobox-ai/vm/pkg/machine"
)

// Vercel runs a command in a session by REST (POST .../cmd): argv,
// environment, directory, as root with sudo, its stdin held open. Asked to
// wait and for logs, it answers with a stream that lasts as long as the
// command: its record, its output as it comes, and its record again with
// its exit code. Vercel cuts a stream that lasts (one ended at 341 s, Dec
// 13, 2026) and the command runs on, so a stream that ends without the exit
// code is picked up again from the command's logs (GET .../logs), which
// start over from its first byte: what was passed on already is skipped.
// Vercel keeps all of a command's output (60 MB was replayed whole).
//
// Stdin goes a chunk a call (POST .../stdin), each at its offset, so a chunk
// sent twice is written once. A call waits until the command reads, and is a
// 504 after 30 s, with the chunk still to send.

// stdinChunk is the most stdin one call carries.
const stdinChunk = 512 << 10

// streamType is the CBOR form of a command's stream, whose output is bytes.
const streamType = "application/vnd.vercel.sandbox.command-stream+cbor-seq"

// The frames of a command's stream.
const (
	frameStdout  = 1
	frameStderr  = 2
	frameError   = 3
	frameCommand = 128
)

// command is the body of POST .../cmd.
type command struct {
	Command     string            `json:"command"`
	Args        []string          `json:"args"`
	Cwd         string            `json:"cwd"`
	Env         map[string]string `json:"env,omitempty"`
	Sudo        bool              `json:"sudo"`
	Wait        bool              `json:"wait,omitempty"`
	Logs        bool              `json:"logs,omitempty"`
	AttachStdin bool              `json:"attachStdin,omitempty"`
}

// commandRecord is a command as Vercel reports it.
type commandRecord struct {
	ID string `json:"id"`
	// ExitCode is nil until the command ended and something waited for it.
	ExitCode *int `json:"exitCode"`
}

// process is a running command: its stdin, its stdout and stderr, and its
// exit.
type process struct {
	api     *api
	session string
	id      string
	// token is in the arguments of the command that entered the guest
	// (enterScript), where Kill finds it.
	token string

	writeMu sync.Mutex
	// sent is how much stdin the command has taken.
	sent int64
	// lost is why stdin did not all reach the process (cut).
	lost atomic.Pointer[error]

	stdout, stderr *pipeBuffer
	done           chan struct{}
	exit           *int
	err            error
	// ctx is done once the process is killed, and stop ends it.
	ctx    context.Context
	stop   context.CancelFunc
	exited atomic.Bool
	// killed is set by Kill, whose process's end says nothing of the guest.
	killed atomic.Bool
	// enters is a process whose command enters systemd's namespaces
	// (enterScript); entered is set once its enteredMarker is read. Until
	// then its output is held: it is enterScript's own, and is either
	// passed on, the marker cut out, or the error of a process that never
	// entered.
	enters, entered bool
	held            []heldOutput
	heldOut         []byte
}

// heldOutput is a frame's bytes of one stream, held until the process
// enters.
type heldOutput struct {
	stdout bool
	b      []byte
}

// enterHoldLimit is the most output held before a process enters. Past it,
// what is held is passed on as it is and no marker is looked for: nothing
// but enterScript's own output comes before the marker, and that is short.
const enterHoldLimit = 64 << 10

// startLimit bounds the wait for Vercel to say a command started.
var startLimit = time.Minute

// newToken is a token for a command's arguments.
func newToken() string { return "disco-vm-" + fsutil.RandomHex(16) }

// stream is a command's output as it is read.
type stream struct {
	*bufio.Reader
	io.Closer
}

// startProcess starts argv in the session, as root, its directory /, with
// stdin open where it enters. The process outlives ctx, which bounds only starting it.
// token is in argv, where Kill finds the command by it. A process that
// enters runs enterScript: its output starts after enteredMarker, which is
// cut out, and one that ends without it fails with
// machine.ErrGuestNotRunning, whatever its exit status.
func (a *api) startProcess(ctx context.Context, session string, argv []string, env map[string]string, token string, enters bool) (p *process, err error) {
	started := time.Now()
	defer func() { machine.DebugCall(started, err, "vercel command %s", session) }()
	streamCtx, stop := context.WithCancel(context.Background())
	p = &process{api: a, session: session, token: token, stdout: newPipeBuffer(), stderr: newPipeBuffer(), done: make(chan struct{}), ctx: streamCtx, stop: stop, enters: enters}
	// The stream outlives the call, so ctx and startLimit end it only until
	// its first frame, which names the command.
	var late atomic.Bool
	limit := time.AfterFunc(startLimit, func() { late.Store(true); stop() })
	unbind := context.AfterFunc(ctx, stop)
	st, err := p.open(argv, env)
	inTime := limit.Stop()
	bound := unbind()
	if err == nil && inTime && bound {
		go p.read(st)
		return p, nil
	}
	stop()
	if st != nil {
		st.Close()
	}
	// A command Vercel may have started all the same is not left running,
	// but a kill's own, which ends by itself.
	if !isKill(argv) && (err == nil || mayHaveHappened(err) && !errors.Is(err, errNotSent)) {
		if kerr := p.signal(giveUpLimit); kerr != nil {
			err = errors.Join(err, fmt.Errorf("and it may be running: %w", kerr))
		}
	}
	switch {
	case ctx.Err() != nil:
		err = ctx.Err()
	case late.Load():
		err = fmt.Errorf("no answer within %s that it started: %w", startLimit, machine.ErrUnavailable)
	}
	return nil, fmt.Errorf("vercel: start a command in %s: %w", session, sessionOver(err))
}

// giveUpLimit bounds the kill of a command whose start was given up.
const giveUpLimit = 15 * time.Second

// isKill reports whether argv runs killScript, which is not killed itself:
// the kill of a kill would never end.
func isKill(argv []string) bool {
	return len(argv) > 2 && argv[2] == killScript
}

// errNotSent is a call that was never made.
var errNotSent = errors.New("not sent")

// sessionOver makes a call refused because its session ended, or is gone,
// machine.ErrNotRunning.
func sessionOver(err error) error {
	if isStopped(err) || isNotFound(err) {
		return fmt.Errorf("%w: %w", machine.ErrNotRunning, err)
	}
	return err
}

// open starts the command and reads its record, the first frame of its
// stream. A stream that breaks before it leaves the command started or not.
func (p *process) open(argv []string, env map[string]string) (*stream, error) {
	if _, err := p.api.key(p.ctx); err != nil {
		return nil, fmt.Errorf("%w: %w", errNotSent, err)
	}
	resp, err := p.api.send(p.ctx, http.MethodPost, sessionPath(p.session)+"/cmd", nil, streamType, //nolint:bodyclose // the stream owns it, and is closed by its reader
		command{Command: argv[0], Args: argv[1:], Cwd: "/", Env: env, Sudo: true, Wait: true, Logs: true, AttachStdin: p.enters})
	if err != nil {
		return nil, err
	}
	st := &stream{bufio.NewReaderSize(resp.Body, 64<<10), resp.Body}
	kind, payload, err := readFrame(st.Reader)
	if err != nil {
		st.Close()
		return nil, fmt.Errorf("its stream broke before it named the command: %w: %w", machine.ErrUnavailable, err)
	}
	if kind == frameError {
		st.Close()
		return nil, frameErrorOf(payload)
	}
	rec := recordOf(payload)
	if kind != frameCommand || rec.ID == "" {
		st.Close()
		return nil, fmt.Errorf("its stream named no command: %w", machine.ErrUnavailable)
	}
	p.id = rec.ID
	return st, nil
}

// readFrame reads a frame, [type, payload].
func readFrame(r *bufio.Reader) (int64, any, error) {
	v, err := readCBOR(r)
	if err != nil {
		return 0, nil, err
	}
	pair, ok := v.([]any)
	if !ok || len(pair) != 2 {
		return 0, nil, fmt.Errorf("%w: a frame that is no pair", errCBOR)
	}
	kind, ok := pair[0].(int64)
	if !ok {
		return 0, nil, fmt.Errorf("%w: a frame with no type", errCBOR)
	}
	return kind, pair[1], nil
}

// recordOf is a command frame's record.
func recordOf(payload any) commandRecord {
	m, _ := payload.(map[string]any)
	rec := commandRecord{}
	rec.ID, _ = m["id"].(string)
	switch code := m["exitCode"].(type) {
	case int64:
		n := int(code)
		rec.ExitCode = &n
	case float64:
		n := int(code)
		rec.ExitCode = &n
	}
	return rec
}

// frameErrorOf is an error frame's error.
func frameErrorOf(payload any) error {
	m, _ := payload.(map[string]any)
	code, _ := m["code"].(string)
	message, _ := m["message"].(string)
	err := fmt.Errorf("vercel: %s (%s)", message, code)
	if code == "sandbox_stopped" {
		return fmt.Errorf("%w: %w", machine.ErrNotRunning, err)
	}
	return fmt.Errorf("%w: %w", machine.ErrUnavailable, err)
}

func (p *process) path() string { return sessionPath(p.session) + "/cmd/" + url.PathEscape(p.id) }

// streamRetries is how many times in a row a broken stream is picked up
// again with nothing new read, before the process fails.
const streamRetries = 5

// streamIdle is how long a stream may stay silent before it is picked up
// again. Vercel ends a stream long before, so one that lasts is a
// connection that died without a word. Each pick-up replays the command's
// output, so it is not short.
var streamIdle = 10 * time.Minute

// retryPause is the pause before a broken stream's first pick-up; each in a
// row adds one.
var retryPause = 500 * time.Millisecond

// read copies the command's output until it exits, from the stream its
// start answered, and then, where that breaks, from its logs.
func (p *process) read(st *stream) {
	defer close(p.done)
	defer p.stdout.close()
	defer p.stderr.close()
	// seen is what of stdout and stderr was passed on.
	var seen position
	failures := 0
	for {
		if st == nil {
			var err error
			if st, err = p.logs(); err != nil {
				if !p.again(&failures, err) {
					return
				}
				continue
			}
		}
		before := seen
		ended, err := p.follow(st, &seen)
		st = nil
		if ended {
			return
		}
		if seen != before {
			failures = 0
		}
		// The end of the logs says the command ended, and not how.
		if err == nil {
			if ended, err = p.askExit(); ended {
				return
			}
		}
		if !p.again(&failures, err) {
			return
		}
	}
}

// position is how far into a command's stdout and stderr a reader is.
type position struct{ out, err int64 }

// again reports whether a stream that broke is picked up again, after a
// pause: p.err is why where it is not.
func (p *process) again(failures *int, err error) bool {
	if p.ctx.Err() != nil {
		p.err = fmt.Errorf("vercel: command %s was killed", p.id)
		return false
	}
	if status, _ := statusOf(err); status != 0 && status < 500 && status != http.StatusTooManyRequests {
		// Its session ended under it, so how the command ended is not known.
		if isStopped(err) || isNotFound(err) {
			err = fmt.Errorf("%w: its VM stopped before it said how the command ended: %w", machine.ErrUnavailable, err)
		}
		p.err = fmt.Errorf("vercel: command %s: %w", p.id, err)
		return false
	}
	if *failures++; *failures > streamRetries {
		p.err = fmt.Errorf("vercel: command %s: its output stream broke %d times, and how it ended is not known: %w: %w", p.id, *failures-1, machine.ErrUnavailable, err)
		return false
	}
	select {
	case <-p.ctx.Done():
	case <-time.After(time.Duration(*failures) * retryPause):
	}
	return true
}

// logs opens the command's output from its first byte, which lasts until
// the command ends.
func (p *process) logs() (*stream, error) {
	resp, err := p.api.send(p.ctx, http.MethodGet, p.path()+"/logs", nil, streamType, nil) //nolint:bodyclose // the stream owns it, and is closed by its reader
	if err != nil {
		return nil, err
	}
	return &stream{bufio.NewReaderSize(resp.Body, 64<<10), resp.Body}, nil
}

// follow reads a stream, which starts at the command's first byte, to its
// end, and passes on what is past seen. ended is a process whose exit was
// read, or that failed (p.err). A nil error is a stream that ended whole.
func (p *process) follow(st *stream, seen *position) (ended bool, err error) {
	var at position
	defer st.Close()
	idle := time.AfterFunc(streamIdle, func() { st.Close() })
	defer idle.Stop()
	for {
		kind, payload, err := readFrame(st.Reader)
		switch {
		case errors.Is(err, io.EOF):
			return false, nil
		case errors.Is(err, errCBOR):
			p.err = fmt.Errorf("vercel: command %s: its output stream: %w", p.id, err)
			return true, nil
		case err != nil:
			return false, fmt.Errorf("its output stream: %w", err)
		}
		idle.Reset(streamIdle)
		switch kind {
		case frameStdout, frameStderr:
			b, ok := payload.([]byte)
			if !ok {
				p.err = fmt.Errorf("vercel: command %s: output that is not bytes", p.id)
				return true, nil
			}
			now, past := &at.out, &seen.out
			if kind == frameStderr {
				now, past = &at.err, &seen.err
			}
			skip := min(max(*past-*now, 0), int64(len(b)))
			*now += int64(len(b))
			*past = max(*past, *now)
			// A reader that holds the stream up is not a silent stream.
			idle.Stop()
			p.output(kind == frameStdout, b[skip:])
			idle.Reset(streamIdle)
		case frameCommand:
			if rec := recordOf(payload); rec.ExitCode != nil {
				p.ended(*rec.ExitCode)
				return true, nil
			}
		case frameError:
			return false, frameErrorOf(payload)
		}
	}
}

// askLimit bounds one wait for a command's exit code.
const askLimit = time.Minute

// askExit asks how a command whose logs ended did. ended is false where it
// could not be asked, or still runs.
func (p *process) askExit() (ended bool, err error) {
	ctx, cancel := context.WithTimeout(p.ctx, askLimit)
	defer cancel()
	var v struct {
		Command commandRecord `json:"command"`
	}
	if err := p.api.call(ctx, http.MethodGet, p.path(), url.Values{"wait": {"true"}}, nil, &v); err != nil {
		return false, err
	}
	if v.Command.ExitCode == nil {
		return false, errors.New("it has no exit code yet")
	}
	p.ended(*v.Command.ExitCode)
	return true, nil
}

// ended records the process's exit.
func (p *process) ended(code int) {
	p.exit = &code
	p.exited.Store(true)
	// One killed says nothing of the guest.
	if p.enters && !p.entered && !p.killed.Load() {
		p.err = p.notEntered()
	}
}

// output passes a frame's bytes of a stream on, or holds them until the
// process enters (enters).
func (p *process) output(stdout bool, b []byte) {
	if !p.enters || p.entered {
		p.pass(stdout, b)
		return
	}
	p.held = append(p.held, heldOutput{stdout, b})
	if stdout {
		p.heldOut = append(p.heldOut, b...)
	}
	at := bytes.Index(p.heldOut, []byte(enteredMarker))
	if at < 0 && len(p.heldOut) <= enterHoldLimit {
		return
	}
	// The marker's bytes are cut from stdout wherever its frames split it.
	cut, cutEnd := at, at+len(enteredMarker)
	if at < 0 {
		cut, cutEnd = 0, 0
	}
	p.entered = true
	pos := 0
	for _, h := range p.held {
		if !h.stdout {
			p.pass(false, h.b)
			continue
		}
		start := pos
		pos += len(h.b)
		lo := min(max(cut-start, 0), len(h.b))
		hi := min(max(cutEnd-start, 0), len(h.b))
		p.pass(true, h.b[:lo])
		p.pass(true, h.b[hi:])
	}
	p.held, p.heldOut = nil, nil
}

func (p *process) pass(stdout bool, b []byte) {
	switch {
	case len(b) == 0:
	case stdout:
		p.stdout.write(b)
	default:
		p.stderr.write(b)
	}
}

// notEntered is the error of a process that exited before it entered
// systemd's namespaces, with what it said, its NULs (a part of the marker,
// say) dropped.
func (p *process) notEntered() error {
	var said []byte
	for _, h := range p.held {
		said = append(said, h.b...)
	}
	msg := string(bytes.TrimSpace(bytes.ReplaceAll(said, []byte{0}, nil)))
	if msg == "" {
		msg = "it did not enter systemd's namespaces"
	}
	return fmt.Errorf("vercel: command %s: %s: %w", p.id, msg, machine.ErrGuestNotRunning)
}

// stdinRequest is the body of POST .../stdin: data goes at offset, and
// Close ends stdin after it.
type stdinRequest struct {
	Data   string `json:"data"`
	Offset int64  `json:"offset"`
	Close  bool   `json:"close,omitempty"`
}

// Write sends bytes to the process's stdin, a chunk a call.
func (p *process) Write(b []byte) (int, error) {
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	n := 0
	for len(b) > 0 {
		chunk := b[:min(len(b), stdinChunk)]
		if err := p.stdin(chunk, false); err != nil {
			p.cut(err)
			return n, err
		}
		p.sent += int64(len(chunk))
		n += len(chunk)
		b = b[len(chunk):]
	}
	return n, nil
}

// CloseStdin ends the process's stdin. A process that already exited has
// nothing to close.
func (p *process) CloseStdin() error {
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	if lost := p.lost.Load(); lost != nil {
		return *lost
	}
	err := p.stdin(nil, true)
	if p.stdinOver(err) {
		return nil
	}
	if err != nil {
		p.cut(err)
	}
	return err
}

// errStdinOver is stdin for a process that exited.
var errStdinOver = errors.New("the process exited before it read its stdin")

// stdinOver is a stdin call refused because the process takes no more: it
// exited, or its stdin was closed, or its VM stopped.
func (p *process) stdinOver(err error) bool {
	return errors.Is(err, errStdinOver) || isNotFound(err) || isStopped(err)
}

// stdin sends one chunk, or closes stdin, and waits until the command has
// taken it. A chunk goes at its offset, so one sent again, after a call
// that did not say whether it was taken, is written once. A command that
// does not read is waited for while it runs, as a pipe would; a call that
// fails otherwise is made again streamRetries times. A command that exits
// once a call may have given it the chunk has taken it: the last chunk
// asked for by one that then exits is often answered so late.
func (p *process) stdin(chunk []byte, end bool) error {
	req := stdinRequest{Data: base64.StdEncoding.EncodeToString(chunk), Offset: p.sent, Close: end}
	for failures, sent := 0, false; ; sent = true {
		err := p.api.callWithin(p.ctx, againLimit, http.MethodPost, p.path()+"/stdin", nil, req, nil)
		status, _ := statusOf(err)
		switch {
		case err == nil, sent && isNotFound(err), (sent || mayHaveHappened(err)) && p.exited.Load():
			return nil
		case p.ctx.Err() != nil:
			return fmt.Errorf("vercel: command %s was killed", p.id)
		case p.exited.Load():
			return fmt.Errorf("vercel: command %s: %w: %w", p.id, errStdinOver, err)
		case status == http.StatusGatewayTimeout:
			// It did not read within Vercel's 30 s.
			continue
		case !mayHaveHappened(err) && status != http.StatusTooManyRequests:
			return fmt.Errorf("vercel: command %s: its stdin: %w", p.id, err)
		}
		if failures++; failures > streamRetries {
			return fmt.Errorf("vercel: command %s: its stdin: %w", p.id, err)
		}
		select {
		case <-p.ctx.Done():
		case <-time.After(time.Duration(failures) * retryPause):
		}
	}
}

// cut ends a process whose stdin could not be delivered whole: it is killed
// before it can read an end of input and succeed on part of its input, and
// Wait fails with err. One that already exited, or was killed, is left as
// it is.
func (p *process) cut(err error) {
	if p.stdinOver(err) || p.exited.Load() || p.killed.Load() {
		return
	}
	p.lost.Store(&err)
	_ = p.Kill()
}

// Kill ends the process with SIGKILL, and everything it started that did
// not leave its session, and then its output stream. One that exited is
// spared.
func (p *process) Kill() error {
	if p.exited.Load() {
		return nil
	}
	p.killed.Store(true)
	err := p.signal(killLimit)
	p.stop()
	p.stdout.abort()
	p.stderr.abort()
	if err != nil && p.exited.Load() {
		return nil
	}
	return err
}

// killLimit bounds a kill: the script's own limit is shorter (killScript).
const killLimit = 45 * time.Second

// signal kills the command by killScript, as a command of its own, since
// Vercel's kill reaches the sudo it runs a command under and not the
// command (Dec 13, 2026). It returns once nothing of it runs. The token
// goes in two halves, so the script does not find itself. A VM that
// stopped runs nothing.
func (p *process) signal(limit time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	half := len(p.token) / 2
	code, _, stderr, err := p.api.run(ctx, p.session, killScript, p.token[:half], p.token[half:])
	switch {
	case errors.Is(err, machine.ErrNotRunning):
		return nil
	case err != nil:
		return fmt.Errorf("vercel: kill command %s: %w", p.id, err)
	case code != 0:
		return fmt.Errorf("vercel: kill command %s: exit %d: %s", p.id, code, bytes.TrimSpace(stderr))
	}
	return nil
}

// Wait copies the process's output to stdout and stderr until it exits, and
// returns its exit code.
func (p *process) Wait(stdout, stderr io.Writer) (int, error) {
	if stdout == nil {
		stdout = io.Discard
	}
	if stderr == nil {
		stderr = io.Discard
	}
	// The two copies run at once, and a caller may give one writer for
	// both (the conformance suite does), so every write goes through one
	// lock, as a Write alone: io.Copy into a bytes.Buffer is its ReadFrom,
	// which holds a slice of the buffer while it waits to read, and the
	// other copy's writes were lost under it.
	var mu sync.Mutex
	out, errOut := &lockedWriter{mu: &mu, w: stdout}, &lockedWriter{mu: &mu, w: stderr}
	var wg sync.WaitGroup
	wg.Add(2)
	// A writer that fails is read past, so the process's output never
	// waits on it, and its error is returned once the process ends.
	go func() { defer wg.Done(); _, _ = io.Copy(out, p.stdout); _, _ = io.Copy(io.Discard, p.stdout) }()
	go func() { defer wg.Done(); _, _ = io.Copy(errOut, p.stderr); _, _ = io.Copy(io.Discard, p.stderr) }()
	wg.Wait()
	code, err := p.result()
	if err != nil {
		return code, err
	}
	if out.err != nil {
		return code, fmt.Errorf("vercel: command %s: write its stdout: %w", p.id, out.err)
	}
	if errOut.err != nil {
		return code, fmt.Errorf("vercel: command %s: write its stderr: %w", p.id, errOut.err)
	}
	return code, nil
}

// lockedWriter writes to w under mu, which writers of one process share,
// and keeps the first error a write of its own returned, a short write
// among them.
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

// result waits for the process to end and returns its exit code. Its output
// must be read, or the process's reader waits on it.
func (p *process) result() (int, error) {
	<-p.done
	if lost := p.lost.Load(); lost != nil {
		return -1, fmt.Errorf("vercel: command %s: its stdin did not all reach it: %w", p.id, *lost)
	}
	if p.err != nil {
		return -1, p.err
	}
	if p.exit == nil {
		return -1, fmt.Errorf("vercel: command %s ended with no exit code", p.id)
	}
	return *p.exit, nil
}

// run runs one of the driver's scripts to its end, with sh, as root, args
// after it as $1 and on, and returns its exit code, stdout and stderr. It
// does not enter systemd's namespaces. A script's last argument is a token,
// so a run given up is killed.
func (a *api) run(ctx context.Context, session, script string, args ...string) (int, []byte, []byte, error) {
	token := newToken()
	argv := append([]string{"sh", "-c", script, "sh"}, args...)
	p, err := a.startProcess(ctx, session, append(argv, token), nil, token, false)
	if err != nil {
		return -1, nil, nil, err
	}
	stop := context.AfterFunc(ctx, func() {
		if script != killScript {
			_ = p.signal(giveUpLimit)
		}
		p.stop()
		p.stdout.abort()
		p.stderr.abort()
	})
	defer stop()
	var out, errOut bytes.Buffer
	code, err := p.Wait(&out, &errOut)
	if err != nil && ctx.Err() != nil {
		err = ctx.Err()
	}
	return code, out.Bytes(), errOut.Bytes(), err
}

// pipeBuffer is output that arrives as frames and is read as a stream. It
// holds at most pipeLimit bytes: write blocks the stream's reader until
// Read makes room, and abort ends that wait. This bounds the host's memory
// only: Vercel keeps the whole of a command's output, so a reader held up
// loses nothing.
type pipeBuffer struct {
	mu      sync.Mutex
	cond    *sync.Cond
	buf     bytes.Buffer
	closed  bool
	aborted bool
}

// pipeLimit is the most output a pipeBuffer holds unread.
const pipeLimit = 2 << 20

func newPipeBuffer() *pipeBuffer {
	b := &pipeBuffer{}
	b.cond = sync.NewCond(&b.mu)
	return b
}

func (b *pipeBuffer) write(p []byte) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for b.buf.Len() > 0 && b.buf.Len()+len(p) > pipeLimit && !b.aborted {
		b.cond.Wait()
	}
	if !b.aborted {
		b.buf.Write(p)
	}
	b.cond.Broadcast()
}

func (b *pipeBuffer) close() {
	b.mu.Lock()
	b.closed = true
	b.mu.Unlock()
	b.cond.Broadcast()
}

// abort drops what is unread and every later write, and ends a write's wait
// for room: the process is being killed, and nobody will read the rest.
func (b *pipeBuffer) abort() {
	b.mu.Lock()
	b.aborted, b.closed = true, true
	b.buf.Reset()
	b.mu.Unlock()
	b.cond.Broadcast()
}

func (b *pipeBuffer) Read(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for b.buf.Len() == 0 && !b.closed {
		b.cond.Wait()
	}
	if b.buf.Len() == 0 {
		return 0, io.EOF
	}
	n, err := b.buf.Read(p)
	b.cond.Broadcast()
	return n, err
}

// launch starts one of the driver's scripts with sh, as root, and leaves it
// running. A call that did not say whether it started is made again, so the
// script is one that may run twice.
func (a *api) launch(ctx context.Context, session, script string) error {
	body := command{Command: "sh", Args: []string{"-c", script}, Cwd: "/", Sudo: true}
	for failures := 0; ; {
		err := a.call(ctx, http.MethodPost, sessionPath(session)+"/cmd", nil, body, nil)
		if err == nil || ctx.Err() != nil || !mayHaveHappened(err) {
			return err
		}
		if failures++; failures > streamRetries {
			return err
		}
		select {
		case <-ctx.Done():
		case <-time.After(time.Duration(failures) * retryPause):
		}
	}
}
