package e2b

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/discobox-ai/vm/pkg/machine"
)

// envd is E2B's agent in each sandbox, a service of the guest's systemd. Its
// process API is Connect's protocol over HTTP with JSON: a process is a
// streamed answer (Start) of its PID, its output, and its end, and its stdin
// and signals are calls of their own. It is called with the sandbox's token.

// envdPort is the guest port E2B's proxy reaches envd at.
const envdPort = 49983

const (
	// stdinChunk is the most stdin one call carries.
	stdinChunk = 512 << 10
	// keepalive is how often envd is asked to say a silent stream lives.
	keepalive = 30 * time.Second
	// maxFrame is the most a frame of a stream may hold.
	maxFrame = 64 << 20
)

// streamIdle is how long a stream may say nothing, keepalives included,
// before it is taken as lost.
var streamIdle = 3 * keepalive

// envdRequest is a call to the sandbox's envd as user.
func (a *api) envdRequest(ctx context.Context, sb sandbox, method, path, user, contentType string, body []byte) (*http.Response, error) {
	u := fmt.Sprintf("https://%d-%s.%s%s", envdPort, sb.ID, a.domain, path)
	req, err := http.NewRequestWithContext(ctx, method, u, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-Access-Token", sb.Token)
	req.Header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(user+":")))
	req.Header.Set("Connect-Protocol-Version", "1")
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	req.Header.Set("Keepalive-Ping-Interval", fmt.Sprint(int(keepalive.Seconds())))
	resp, err := a.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("e2b: envd %s: %w", path, err)
	}
	if resp.StatusCode >= 300 {
		defer resp.Body.Close()
		return nil, statusError(resp)
	}
	return resp, nil
}

// envdCall is a call to a method of envd's process service that answers once.
func (a *api) envdCall(ctx context.Context, sb sandbox, method string, in any) (err error) {
	started := time.Now()
	defer func() { machine.DebugCall(started, err, "e2b envd %s %s", sb.ID, method) }()
	raw, err := json.Marshal(in)
	if err != nil {
		return err
	}
	resp, err := a.envdRequest(ctx, sb, http.MethodPost, "/process.Process/"+method, "root", "application/json", raw)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, err = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	return err
}

// healthTry bounds one ask of envd's health.
var healthTry = 5 * time.Second

// answers reports whether the sandbox's envd answers. It is false, with no
// error, only where E2B's proxy was reached and envd was not: a guest that
// powered itself off, which E2B goes on reading as running (Dec 14, 2026).
func (a *api) answers(ctx context.Context, sb sandbox) (bool, error) {
	for try := 1; ; try++ {
		var reached atomic.Bool
		hctx, cancel := context.WithTimeout(ctx, healthTry)
		hctx = httptrace.WithClientTrace(hctx, &httptrace.ClientTrace{WroteRequest: func(i httptrace.WroteRequestInfo) {
			if i.Err == nil {
				reached.Store(true)
			}
		}})
		resp, err := a.envdRequest(hctx, sb, http.MethodGet, "/health", "root", "", nil)
		timedOut := hctx.Err() != nil
		cancel()
		if err == nil {
			_ = resp.Body.Close()
			return true, nil
		}
		silent := statusOf(err) == http.StatusBadGateway || statusOf(err) == http.StatusGatewayTimeout || timedOut && reached.Load()
		switch {
		case ctx.Err() != nil:
			return false, ctx.Err()
		case try < 3:
		case silent:
			return false, nil
		default:
			return false, err
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(a.poll):
		}
	}
}

// processConfig is what a process runs.
type processConfig struct {
	Cmd  string            `json:"cmd"`
	Args []string          `json:"args,omitempty"`
	Envs map[string]string `json:"envs,omitempty"`
	Cwd  string            `json:"cwd,omitempty"`
}

type startRequest struct {
	Process processConfig `json:"process"`
	Stdin   bool          `json:"stdin"`
}

type selector struct {
	PID uint32 `json:"pid"`
}

type processRequest struct {
	Process selector    `json:"process"`
	Input   *stdinInput `json:"input,omitempty"`
	Signal  string      `json:"signal,omitempty"`
}

type stdinInput struct {
	Stdin []byte `json:"stdin"`
}

// event is one message of a process's stream.
type event struct {
	Start *struct {
		PID uint32 `json:"pid"`
	} `json:"start"`
	Data *struct {
		Stdout []byte `json:"stdout"`
		Stderr []byte `json:"stderr"`
	} `json:"data"`
	// End is a process's end. An exit code of 0 is left out, and -1 is a
	// process a signal ended.
	End *struct {
		ExitCode int    `json:"exitCode"`
		Exited   bool   `json:"exited"`
		Status   string `json:"status"`
	} `json:"end"`
}

// process is a process envd runs, in a session of its own, which its stream
// is read from by Wait.
type process struct {
	api    *api
	sb     sandbox
	pid    uint32
	stream io.ReadCloser
	// cancel ends the stream and any call of the process's.
	cancel context.CancelFunc
	ctx    context.Context

	writeMu  sync.Mutex
	inClosed bool

	// ended is closed once the stream said how the process ended.
	ended   chan struct{}
	endOnce sync.Once
	killed  atomic.Bool
	// lost is why stdin did not all reach the process.
	lost atomic.Pointer[error]

	closeOnce sync.Once
	closeErr  error
}

// start runs argv in the sandbox as user, in dir, with stdin open. ctx
// bounds starting it alone. The command is the leader of a session of its
// own (setsid, which keeps envd's PID for it), so a kill reaches what it
// started: envd's signal reaches one process (Dec 14, 2026).
func (a *api) start(ctx context.Context, sb sandbox, user, dir string, env map[string]string, argv []string) (_ *process, err error) {
	started := time.Now()
	defer func() { machine.DebugCall(started, err, "e2b process %s", sb.ID) }()
	if user == "" {
		user = "root"
	}
	raw, err := json.Marshal(startRequest{Process: processConfig{Cmd: "setsid", Args: append([]string{"--wait", "--"}, argv...), Envs: env, Cwd: dir}, Stdin: true})
	if err != nil {
		return nil, err
	}
	frame := binary.BigEndian.AppendUint32([]byte{0}, uint32(len(raw))) //nolint:gosec // G115: a command line's length
	streamCtx, cancel := context.WithCancel(context.Background())
	stop := context.AfterFunc(ctx, cancel)
	resp, err := a.envdRequest(streamCtx, sb, http.MethodPost, "/process.Process/Start", user, "application/connect+json", append(frame, raw...))
	if err != nil {
		cancel()
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		return nil, fmt.Errorf("e2b: start a process in %s: %w", sb.ID, err)
	}
	p := &process{api: a, sb: sb, stream: resp.Body, ctx: streamCtx, cancel: cancel, ended: make(chan struct{})}
	for p.pid == 0 {
		ev, err := p.next()
		if err != nil {
			cancel()
			_ = resp.Body.Close()
			if ctx.Err() != nil {
				err = ctx.Err()
			}
			return nil, fmt.Errorf("e2b: start a process in %s: %w", sb.ID, err)
		}
		if ev.Start != nil {
			p.pid = ev.Start.PID
		}
	}
	if !stop() {
		// Canceled as it started: the stream is gone with ctx.
		_ = p.kill()
		return nil, ctx.Err()
	}
	return p, nil
}

// errCut is a stream that stopped before it said how the process ended.
var errCut = errors.New("its output stream ended before the process did")

// next reads the stream's next message. An error envd sent in the stream is
// returned as it is; any other is errCut.
func (p *process) next() (event, error) {
	// Only the reads are timed: a caller slow to take output holds the
	// stream, and envd with it, for as long as it likes.
	idle := time.AfterFunc(streamIdle, p.cancel)
	defer idle.Stop()
	var head [5]byte
	if _, err := io.ReadFull(p.stream, head[:]); err != nil {
		return event{}, fmt.Errorf("%w: %w", errCut, err)
	}
	n := binary.BigEndian.Uint32(head[1:])
	if n > maxFrame {
		return event{}, fmt.Errorf("%w: a message of %d bytes", errCut, n)
	}
	raw := make([]byte, n)
	if _, err := io.ReadFull(p.stream, raw); err != nil {
		return event{}, fmt.Errorf("%w: %w", errCut, err)
	}
	if head[0]&2 != 0 {
		// The stream's last message, which holds its error if it has one.
		var last struct {
			Error *struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal(raw, &last); err != nil {
			return event{}, fmt.Errorf("%w: %w", errCut, err)
		}
		if last.Error == nil || last.Error.Code == "unavailable" {
			msg := "with no exit"
			if last.Error != nil {
				msg = last.Error.Message
			}
			return event{}, fmt.Errorf("%w: %s", errCut, msg)
		}
		return event{}, fmt.Errorf("%s (%s)", last.Error.Message, last.Error.Code)
	}
	var msg struct {
		Event event `json:"event"`
	}
	if err := json.Unmarshal(raw, &msg); err != nil {
		return event{}, fmt.Errorf("%w: %w", errCut, err)
	}
	return msg.Event, nil
}

// Wait copies the process's output until it ends. One whose stream is cut
// fails with machine.ErrUnavailable: envd takes a second reader, but gives
// it only what is written from then on, so output would be missing with
// nothing to say so (Dec 14, 2026).
func (p *process) Wait(stdout, stderr io.Writer) (int, error) {
	defer p.cancel()
	defer p.stream.Close()
	var writeErr error
	write := func(w io.Writer, b []byte) {
		if w == nil || len(b) == 0 || writeErr != nil {
			return
		}
		n, err := w.Write(b)
		if err == nil && n < len(b) {
			err = io.ErrShortWrite
		}
		writeErr = err
	}
	for {
		ev, err := p.next()
		if lost := p.lost.Load(); lost != nil && (err != nil || ev.End != nil) {
			p.end()
			return -1, fmt.Errorf("e2b: process %d: its stdin did not all reach it: %w", p.pid, *lost)
		}
		switch {
		case err != nil && p.killed.Load():
			return -1, fmt.Errorf("e2b: process %d was killed", p.pid)
		case errors.Is(err, errCut):
			return -1, fmt.Errorf("e2b: process %d: %w, and it may still run: %w", p.pid, err, machine.ErrUnavailable)
		case err != nil:
			return -1, fmt.Errorf("e2b: process %d: %w", p.pid, err)
		case ev.Data != nil:
			write(stdout, ev.Data.Stdout)
			write(stderr, ev.Data.Stderr)
		case ev.End != nil:
			p.end()
			switch {
			case !ev.End.Exited:
				return -1, fmt.Errorf("e2b: process %d ended: %s", p.pid, ev.End.Status)
			case writeErr != nil:
				return ev.End.ExitCode, fmt.Errorf("e2b: process %d: write its output: %w", p.pid, writeErr)
			}
			return ev.End.ExitCode, nil
		}
	}
}

func (p *process) end() { p.endOnce.Do(func() { close(p.ended) }) }

func (p *process) over() bool {
	select {
	case <-p.ended:
		return true
	default:
		return false
	}
}

// Write sends b to the process's stdin, a chunk a call. A call is answered
// once the process has room for it, however long that takes, so it is
// bounded by the process's life. One that fails kills the process, so it
// never takes part of its input for the whole.
func (p *process) Write(b []byte) (int, error) {
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	if p.inClosed {
		return 0, io.ErrClosedPipe
	}
	n := 0
	for len(b) > 0 {
		chunk := b[:min(len(b), stdinChunk)]
		err := p.api.envdCall(p.ctx, p.sb, "SendInput", processRequest{Process: selector{p.pid}, Input: &stdinInput{Stdin: chunk}})
		if err != nil {
			return n, p.cut(err)
		}
		n += len(chunk)
		b = b[len(chunk):]
	}
	return n, nil
}

// CloseStdin ends the process's stdin. One that ended has none to close.
func (p *process) CloseStdin() error {
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	if p.inClosed || p.over() {
		return nil
	}
	p.inClosed = true
	err := p.api.envdCall(p.ctx, p.sb, "CloseStdin", processRequest{Process: selector{p.pid}})
	if err == nil || isNotFound(err) {
		return nil
	}
	return p.cut(err)
}

// cut ends a process a stdin call failed for. One already over took what it
// wanted: envd answers 404 for it.
func (p *process) cut(err error) error {
	if isNotFound(err) || p.over() || p.killed.Load() || p.ctx.Err() != nil {
		return io.ErrClosedPipe
	}
	p.lost.Store(&err)
	_ = p.Close()
	return err
}

// killScript kills the session $1 leads, or the process alone in the moment
// before it leads one.
const killScript = `kill -KILL "-$1" 2>/dev/null || kill -KILL "$1" 2>/dev/null || :`

const killLimit = 30 * time.Second

// Close kills the process and all its session, unless it ended, and then
// its stream. Its answer is nil once the guest has none of it left to run.
func (p *process) Close() error {
	p.closeOnce.Do(func() {
		if !p.over() {
			p.killed.Store(true)
			p.closeErr = p.kill()
		}
		p.cancel()
	})
	return p.closeErr
}

func (p *process) kill() error {
	ctx, cancel := context.WithTimeout(context.Background(), killLimit)
	defer cancel()
	code, _, err := p.api.run(ctx, p.sb, killScript, fmt.Sprint(p.pid))
	if err == nil && code != 0 {
		err = fmt.Errorf("exit %d", code)
	}
	if err == nil {
		return nil
	}
	err = fmt.Errorf("e2b: kill process %d: %w", p.pid, err)
	// A sandbox that stopped, or is gone, runs nothing.
	if sb, rerr := p.api.sandbox(ctx, p.sb.ID); isNotFound(rerr) || rerr == nil && sb.State == statePaused && sb.PauseMode != pauseFull && sb.PauseMode != "" {
		return nil
	}
	return err
}

// run runs a script with sh as root, args after it as $1 and on, with no
// stdin, and returns its exit code and its output, both streams together.
func (a *api) run(ctx context.Context, sb sandbox, script string, args ...string) (int, string, error) {
	p, err := a.start(ctx, sb, "", "/", nil, append([]string{"sh", "-c", script, "sh"}, args...))
	if err != nil {
		return -1, "", err
	}
	// The stream ends with ctx; what it leaves in the guest is a script of
	// the driver's, which ends by itself.
	stop := context.AfterFunc(ctx, p.cancel)
	defer stop()
	_ = p.CloseStdin()
	var out bytes.Buffer
	code, err := p.Wait(&out, &out)
	if err != nil && ctx.Err() != nil {
		err = fmt.Errorf("%w (%w)", ctx.Err(), err)
	}
	return code, strings.TrimSpace(out.String()), err
}
