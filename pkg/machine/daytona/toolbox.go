package daytona

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/discobox-ai/vm/pkg/machine"
)

// The toolbox is Daytona's daemon in every guest, reached through a proxy of
// the sandbox's region. It runs processes, as root, outside systemd's
// namespaces, and keeps at most about 8 MiB of each one's output:
//
//   - POST /processes starts one. A name is refused while a live process has
//     it.
//   - GET /processes/{id}/logs?follow=true streams its output as server-sent
//     events: "log" (a frame of one channel, with a cursor), "warning" (output
//     was dropped before it was sent), "state" (its end), "eof". A stream that
//     is cut is picked up after the last cursor read.
//   - POST /processes/{id}/stdin writes to it, and answers once the guest's
//     pipe took the bytes.
//   - POST /processes/{id}/signals with SIGKILL ends it and all it started,
//     in whatever namespace or session.

// accessToken opens one sandbox's toolbox.
type accessToken struct {
	Token   string    `json:"access_token"`
	Expires time.Time `json:"expires_at"`
}

// tokenLife is how long a toolbox token lasts. It is minted when one is
// needed, for the toolbox alone, and is never kept outside this process.
const tokenLife = time.Hour

// toolboxToken is a token for a sandbox's toolbox, with minutes left: the
// key itself goes to the control plane alone.
func (a *api) toolboxToken(ctx context.Context, id string) (string, error) {
	a.mu.Lock()
	t := a.tokens[id]
	a.mu.Unlock()
	if time.Until(t.Expires) > 5*time.Minute {
		return t.Token, nil
	}
	body := map[string]any{"ttl_seconds": int(tokenLife / time.Second), "operations": []string{"toolbox"}, "ports": []int{}}
	err := repeat(ctx, func() error {
		return a.call(ctx, http.MethodPost, sandboxPath(id, "access-token"), nil, body, &t)
	})
	if err != nil {
		return "", err
	}
	a.mu.Lock()
	a.tokens[id] = t
	a.mu.Unlock()
	return t.Token, nil
}

func (a *api) dropToken(id, token string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.tokens[id].Token == token {
		delete(a.tokens, id)
	}
}

// toolbox is one sandbox's.
type toolbox struct {
	api *api
	id  string
	// url is where its region's proxy serves it.
	url string
}

func (a *api) toolbox(sb sandbox) *toolbox {
	return &toolbox{api: a, id: sb.ID, url: strings.TrimRight(sb.Toolbox, "/") + "/" + url.PathEscape(sb.ID)}
}

// request makes one request of the toolbox and returns its answer, whose
// body is the caller's to close; an error answered is an error. A token
// refused is replaced and the request made again, once: what was refused was
// not done.
func (t *toolbox) request(ctx context.Context, method, path string, header http.Header, in any) (resp *http.Response, err error) {
	started := time.Now()
	defer func() { machine.DebugCall(started, err, "daytona toolbox %s %s", method, path) }()
	if t.url == "/"+url.PathEscape(t.id) {
		return nil, fmt.Errorf("daytona: sandbox %s has no toolbox", t.id)
	}
	for try := 1; ; try++ {
		token, err := t.api.toolboxToken(ctx, t.id)
		if err != nil {
			return nil, err
		}
		resp, err := send(ctx, t.api.guest, method, t.url+path, "Bearer "+token, header, in)
		if err != nil {
			return nil, fmt.Errorf("daytona: the toolbox: %w", lost(ctx, err))
		}
		if resp.StatusCode < 300 {
			return resp, nil
		}
		err = answered(resp)
		_ = resp.Body.Close()
		if resp.StatusCode == http.StatusUnauthorized && try == 1 {
			t.api.dropToken(t.id, token)
			continue
		}
		return nil, fmt.Errorf("daytona: the toolbox: %w", err)
	}
}

// call is request with the answer decoded into out, where out is not nil,
// within callLimit.
func (t *toolbox) call(ctx context.Context, method, path string, in, out any) error {
	ctx, cancel := context.WithTimeout(ctx, callLimit)
	defer cancel()
	resp, err := t.request(ctx, method, path, nil, in)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return fmt.Errorf("daytona: the toolbox: %w", lost(ctx, err))
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(raw, out)
}

// errLost is a call, or a process, that ended for this side before Daytona
// said how: it may have been done, or still run. It is machine.ErrUnavailable,
// so no caller takes it for a command that failed.
var errLost = fmt.Errorf("the connection was lost, so what was asked may or may not have been done: %w", machine.ErrUnavailable)

// lost is err, a failed read or write, as errLost; one that failed because
// ctx ended stays ctx's.
func lost(ctx context.Context, err error) error {
	if ctx.Err() != nil && errors.Is(context.Cause(ctx), context.Canceled) {
		return err
	}
	return fmt.Errorf("%w: %w", errLost, err)
}

// processSpec starts a process.
type processSpec struct {
	Argv     []string          `json:"argv"`
	Name     string            `json:"name,omitempty"`
	Cwd      string            `json:"cwd"`
	Env      map[string]string `json:"env,omitempty"`
	Stdin    string            `json:"stdin"`
	KeepLogs string            `json:"keepLogs"`
}

// processRecord is a process as the toolbox reports it, and how it ended.
type processRecord struct {
	ID       string `json:"id"`
	State    string `json:"state"`
	ExitCode *int   `json:"exitCode"`
	Reason   string `json:"reason"`
	Signal   string `json:"signal"`
}

func processPath(id string, rest ...string) string {
	return strings.Join(append([]string{"/processes", url.PathEscape(id)}, rest...), "/")
}

// process is a process the driver started: its stdin, its output and its
// exit.
type process struct {
	box *toolbox
	id  string

	// ctx is the process's own, which outlives the one that started it and
	// ends once it has.
	ctx    context.Context
	cancel context.CancelFunc

	stdin sync.Mutex
	out   *frames
	done  chan struct{}

	// enters is a process that enters systemd's namespaces (enterScript):
	// what it writes before enteredMarker is enterScript's own.
	enters bool
	exact  bool

	mu      sync.Mutex
	err     error
	exit    processRecord
	exited  bool
	killed  bool
	dropped bool

	closing  sync.Once
	closeErr error
}

// start starts argv in the guest, outside systemd's namespaces: enterScript
// is what enters them. ctx bounds only starting it. It is never started
// again: an answer lost is errLost, and the process may run.
func (t *toolbox) start(ctx context.Context, argv []string, env map[string]string, enters, exact bool) (*process, error) {
	var rec processRecord
	spec := processSpec{Argv: argv, Cwd: "/", Env: env, Stdin: "open", KeepLogs: "on_exit_ttl"}
	if err := t.call(ctx, http.MethodPost, "/processes", spec, &rec); err != nil {
		return nil, err
	}
	p := &process{box: t, id: rec.ID, out: newFrames(), done: make(chan struct{}), enters: enters, exact: exact}
	p.ctx, p.cancel = context.WithCancel(context.Background())
	go p.follow()
	return p, nil
}

// streamTries is how many streams in a row may end with nothing read before a
// process is given up as lost.
const streamTries = 6

// follow reads the process's output and its end, picking up a stream that is
// cut after the last frame it read.
func (p *process) follow() {
	defer close(p.done)
	defer p.cancel()
	defer p.out.close()
	in := &intake{p: p}
	failures := 0
	for {
		before := in.cursor
		ended, err := p.stream(in)
		if ended {
			break
		}
		if p.isKilled() {
			p.fail(fmt.Errorf("daytona: process %s was killed", p.id))
			return
		}
		if in.cursor != before {
			failures = 0
		}
		failures++
		status := statusOf(err)
		gone := status >= 400 && status < 500 && status != http.StatusTooManyRequests && status != http.StatusRequestTimeout
		if errors.Is(err, errStop) {
			return
		}
		if gone || failures >= streamTries {
			// 404 and 409 are a toolbox that has no such process, or a guest
			// that stopped: how the command ended will never be known.
			p.fail(fmt.Errorf("daytona: process %s: %w: %w", p.id, errLost, err))
			if !gone {
				// Nobody will read it again: it is not left running.
				_ = p.Close()
			}
			return
		}
		select {
		case <-p.ctx.Done():
		case <-time.After(time.Duration(failures) * retryBackoff):
		}
	}
	in.finish()
}

// errStop ends a stream whose process was failed while it was read.
var errStop = errors.New("stopped")

// stream reads one stream of the process's output to its end, and reports
// whether that was the process's.
func (p *process) stream(in *intake) (ended bool, err error) {
	header := http.Header{}
	if in.cursor != "" {
		header.Set("Last-Event-ID", in.cursor)
	}
	resp, err := p.box.request(p.ctx, http.MethodGet, processPath(p.id, "logs")+"?follow=true&encoding=base64", header, nil)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	// A stream carries a keepalive every 15 seconds: one that has gone quiet
	// for longer is dead, and is cut here to be picked up again.
	quiet := time.AfterFunc(quietLimit, func() { _ = resp.Body.Close() })
	defer quiet.Stop()
	r := bufio.NewReaderSize(resp.Body, 64<<10)
	var event string
	for {
		line, err := r.ReadBytes('\n')
		if err != nil {
			return false, lost(p.ctx, err)
		}
		quiet.Reset(quietLimit)
		line = bytes.TrimRight(line, "\r\n")
		if rest, ok := bytes.CutPrefix(line, []byte("event:")); ok {
			event = string(bytes.TrimSpace(rest))
			continue
		}
		data, ok := bytes.CutPrefix(line, []byte("data:"))
		if !ok {
			continue
		}
		ended, err := in.event(event, bytes.TrimSpace(data))
		if ended || err != nil {
			return ended, err
		}
	}
}

// quietLimit is how long a stream may carry nothing, not even a keepalive.
var quietLimit = time.Minute

// intake is what a process's streams have carried so far.
type intake struct {
	p      *process
	cursor string
	// entered is set once enteredMarker is read, and held is what came
	// before: the marker's own start, and stderr.
	entered bool
	heldOut []byte
	heldErr []byte
}

// event takes one event, and reports whether it was the process's end.
func (in *intake) event(name string, data []byte) (ended bool, err error) {
	p := in.p
	switch name {
	case "log":
		var frame struct {
			Cursor  string `json:"cursor"`
			Channel string `json:"channel"`
			Data    []byte `json:"data"`
		}
		if err := json.Unmarshal(data, &frame); err != nil {
			return false, fmt.Errorf("a frame of output that is not one: %w", err)
		}
		in.output(frame.Channel == "stderr", frame.Data)
		in.cursor = frame.Cursor
	case "warning":
		// The toolbox says it only of output its retention dropped before
		// this stream read it.
		p.mu.Lock()
		p.dropped = true
		p.mu.Unlock()
		if p.exact {
			p.fail(p.droppedError())
			_ = p.Close()
			return false, errStop
		}
	case "state":
		var rec processRecord
		if err := json.Unmarshal(data, &rec); err != nil {
			return false, fmt.Errorf("a process's end that is not one: %w", err)
		}
		if rec.State == "" || rec.State == "terminal" {
			p.mu.Lock()
			p.exit, p.exited = rec, true
			p.mu.Unlock()
		}
	case "eof":
		return p.isExited(), nil
	}
	return false, nil
}

// output passes a frame on, once the process has entered systemd's
// namespaces, the marker that says so cut out.
func (in *intake) output(stderr bool, b []byte) {
	if !in.p.enters || in.entered {
		in.p.out.push(stderr, b)
		return
	}
	if stderr {
		in.heldErr = append(in.heldErr, b...)
		return
	}
	in.heldOut = append(in.heldOut, b...)
	if rest, ok := bytes.CutPrefix(in.heldOut, []byte(enteredMarker)); ok {
		in.entered = true
		in.p.out.push(true, in.heldErr)
		in.p.out.push(false, rest)
		in.heldOut, in.heldErr = nil, nil
	}
}

// finish settles a process whose end was read: one that never entered
// systemd's namespaces did not run its command, whatever it exited.
func (in *intake) finish() {
	p := in.p
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.enters || in.entered || p.killed || p.dropped || p.err != nil {
		return
	}
	said := string(bytes.TrimSpace(append(in.heldErr, bytes.ReplaceAll(in.heldOut, []byte{0}, nil)...)))
	if said == "" {
		said = "it did not enter systemd's namespaces"
	}
	p.err = fmt.Errorf("daytona: %s: %w", said, machine.ErrGuestNotRunning)
}

// fail records why a process is over for this side, the first reason alone.
func (p *process) fail(err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.err == nil {
		p.err = err
	}
}

func (p *process) isExited() bool { p.mu.Lock(); defer p.mu.Unlock(); return p.exited }
func (p *process) isKilled() bool { p.mu.Lock(); defer p.mu.Unlock(); return p.killed }

func (p *process) droppedError() error {
	return fmt.Errorf("daytona: process %s: Daytona dropped some of its output, which came faster than it was read: it keeps about 8 MiB", p.id)
}

// Write sends bytes to the process's stdin, and returns once the guest's pipe
// has them: a command that reads nothing holds it. Bytes sent to one that has
// exited, or closed its stdin, are dropped, as a pipe's last ones are. A
// write that fails can't be made again, since nothing says whether the guest
// got it, so it fails the process.
func (p *process) Write(b []byte) (int, error) {
	p.stdin.Lock()
	defer p.stdin.Unlock()
	n := 0
	for len(b) > 0 {
		chunk := b[:min(len(b), machine.CopyChunk)]
		if err := p.sendStdin(map[string]any{"data": base64.StdEncoding.EncodeToString(chunk), "encoding": "base64"}); err != nil {
			return n, err
		}
		n += len(chunk)
		b = b[len(chunk):]
	}
	return n, nil
}

// CloseStdin ends the process's stdin.
func (p *process) CloseStdin() error {
	p.stdin.Lock()
	defer p.stdin.Unlock()
	return p.sendStdin(map[string]any{"data": "", "eof": true})
}

func (p *process) sendStdin(body map[string]any) error {
	resp, err := p.box.request(p.ctx, http.MethodPost, processPath(p.id, "stdin"), nil, body)
	if err == nil {
		_ = resp.Body.Close()
		return nil
	}
	if isConflict(err) || p.isExited() {
		// PROCESS_TERMINAL, STDIN_CLOSED.
		return nil
	}
	select {
	case <-p.done:
		// It ended while this was sent, which ended p.ctx.
		return nil
	default:
	}
	err = fmt.Errorf("daytona: process %s: write its stdin: %w", p.id, err)
	p.fail(err)
	_ = p.Close()
	return err
}

// killLimit bounds a kill.
const killLimit = 30 * time.Second

// Close kills the process, and all it started, unless it has exited. Every
// Close after the first returns its answer.
func (p *process) Close() error {
	p.closing.Do(func() { p.closeErr = p.kill() })
	return p.closeErr
}

// abandon stops reading a process whose guest has stopped: it is gone, and
// nothing is asked of the toolbox.
func (p *process) abandon() {
	p.mu.Lock()
	p.killed = true
	p.mu.Unlock()
	p.cancel()
	p.out.abort()
}

func (p *process) kill() error {
	p.mu.Lock()
	if p.exited {
		p.mu.Unlock()
		return nil
	}
	p.killed = true
	p.mu.Unlock()
	defer p.cancel()
	defer p.out.abort()
	ctx, cancel := context.WithTimeout(context.Background(), killLimit)
	defer cancel()
	// Killing it again is safe, so a lost answer is asked again.
	err := repeat(ctx, func() error {
		return p.box.call(ctx, http.MethodPost, processPath(p.id, "signals"), map[string]string{"signal": "SIGKILL"}, nil)
	})
	if isConflict(err) || isNotFound(err) {
		// PROCESS_TERMINAL, SANDBOX_NOT_RUNNING, or a process the toolbox
		// has none of: gone in each.
		return nil
	}
	if err != nil {
		return fmt.Errorf("daytona: kill process %s, which may still run: %w", p.id, err)
	}
	return nil
}

// Wait copies the process's output to stdout and stderr until it exits, and
// returns its exit code. A writer that fails is read past.
func (p *process) Wait(stdout, stderr io.Writer) (int, error) {
	for {
		isErr, b, ok := p.out.pop()
		if !ok {
			break
		}
		if w := map[bool]io.Writer{false: stdout, true: stderr}[isErr]; w != nil {
			_, _ = w.Write(b)
		}
	}
	<-p.done
	p.mu.Lock()
	defer p.mu.Unlock()
	switch {
	case p.err != nil:
		return -1, p.err
	case p.dropped:
		return -1, p.droppedError()
	case p.exit.ExitCode != nil:
		return *p.exit.ExitCode, nil
	case p.exit.Signal != "":
		return -1, fmt.Errorf("daytona: process %s was ended by %s", p.id, p.exit.Signal)
	}
	return -1, fmt.Errorf("daytona: process %s ended %s, with no exit code", p.id, p.exit.Reason)
}

// run runs argv outside systemd's namespaces to its end and returns its exit
// code and output.
func (t *toolbox) run(ctx context.Context, argv ...string) (int, []byte, []byte, error) {
	p, err := t.start(ctx, argv, nil, false, false)
	if err != nil {
		return -1, nil, nil, err
	}
	stop := context.AfterFunc(ctx, func() { _ = p.Close() })
	defer stop()
	var stdout, stderr bytes.Buffer
	code, err := p.Wait(&stdout, &stderr)
	if err != nil && ctx.Err() != nil {
		err = ctx.Err()
	}
	return code, stdout.Bytes(), stderr.Bytes(), err
}

// frames is a process's output in the order it came, held until Wait takes
// it: at most framesLimit of it, past which push waits for room, so a slow
// reader slows the stream and not this process's memory.
type frames struct {
	mu      sync.Mutex
	cond    *sync.Cond
	queue   []frame
	size    int
	closed  bool
	aborted bool
}

type frame struct {
	stderr bool
	b      []byte
}

const framesLimit = 16 << 20

func newFrames() *frames {
	f := &frames{}
	f.cond = sync.NewCond(&f.mu)
	return f
}

func (f *frames) push(stderr bool, b []byte) {
	if len(b) == 0 {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for f.size > 0 && f.size+len(b) > framesLimit && !f.aborted {
		f.cond.Wait()
	}
	if !f.aborted {
		f.queue = append(f.queue, frame{stderr, b})
		f.size += len(b)
	}
	f.cond.Broadcast()
}

func (f *frames) pop() (stderr bool, b []byte, ok bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for len(f.queue) == 0 && !f.closed {
		f.cond.Wait()
	}
	if len(f.queue) == 0 {
		return false, nil, false
	}
	first := f.queue[0]
	f.queue = f.queue[1:]
	f.size -= len(first.b)
	f.cond.Broadcast()
	return first.stderr, first.b, true
}

// close ends the output once what is held is taken.
func (f *frames) close() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed = true
	f.cond.Broadcast()
}

// abort drops what is held and all that comes: the process is killed, and
// nobody will read the rest.
func (f *frames) abort() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.aborted, f.queue, f.size = true, nil, 0
	f.cond.Broadcast()
}
