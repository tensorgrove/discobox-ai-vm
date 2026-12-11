package e2b

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/discobox-ai/vm/pkg/machine"
)

// envdPort is the port E2B serves each sandbox's envd at, on a host of the
// sandbox's own: <port>-<sandbox ID>.<domain>.
const envdPort = 49983

// envd is one sandbox's envd: its process service over the Connect
// protocol, in JSON (spec/envd/process/process.proto), called with the
// access token E2B gave the sandbox (X-Access-Token) and as a user of the
// guest (Basic auth, no password), root unless asked for another.
type envd struct {
	http  *http.Client
	base  string
	token string
}

func (a *api) envd(sb sandbox) *envd {
	return &envd{http: a.http, base: a.portURL(sb, envdPort), token: sb.EnvdToken}
}

// portURL is where E2B's edge serves a sandbox's port: at the domain the
// sandbox reports, or the driver's where it reports none.
func (a *api) portURL(sb sandbox, port uint32) string {
	domain := sb.Domain
	if domain == "" {
		domain = a.domain
	}
	return fmt.Sprintf("https://%d-%s.%s", port, sb.ID, domain)
}

// stdinChunk is the most one SendInput carries: base64 in JSON makes it a
// third bigger on the wire.
const stdinChunk = 256 << 10

func (e *envd) header(user string) http.Header {
	if user == "" {
		user = "root"
	}
	return http.Header{
		"X-Access-Token":           {e.token},
		"Connect-Protocol-Version": {"1"},
		"Authorization":            {"Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"))},
	}
}

// connectError is an error envd answered with (Connect's error JSON).
type connectError struct {
	Status  int
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (c *connectError) Error() string {
	return fmt.Sprintf("e2b: envd: %s (%s, %d)", c.Message, c.Code, c.Status)
}

// envdError is the error an envd answer of 300 or over is. A 502 is E2B's
// gateway finding no sandbox there (a paused one's envd answers it).
func envdError(status int, raw []byte) error {
	ce := &connectError{Status: status}
	_ = json.Unmarshal(raw, ce)
	if ce.Message == "" {
		ce.Message = strings.TrimSpace(string(raw))
	}
	if unavailable(status) {
		return fmt.Errorf("%w: %w", machine.ErrUnreachable, ce)
	}
	return ce
}

// unary is one unary call of the process service.
func (e *envd) unary(ctx context.Context, method string, in any) error {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	raw, err := json.Marshal(in)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.base+"/process.Process/"+method, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header = e.header("")
	req.Header.Set("Content-Type", "application/json")
	resp, err := e.http.Do(req)
	if err != nil {
		return fmt.Errorf("e2b: envd %s: %w", method, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return envdError(resp.StatusCode, body)
	}
	return nil
}

// event is one message of a process's stream (ProcessEvent), as JSON.
type event struct {
	Event struct {
		Start *struct {
			PID uint32 `json:"pid"`
		} `json:"start"`
		Data *struct {
			Stdout []byte `json:"stdout"`
			Stderr []byte `json:"stderr"`
		} `json:"data"`
		End *struct {
			ExitCode int    `json:"exitCode"`
			Exited   bool   `json:"exited"`
			Status   string `json:"status"`
			Error    string `json:"error"`
		} `json:"end"`
	} `json:"event"`
}

// endOfStream is the trailing message of a Connect stream (flag 2): empty,
// or the error the stream ended with.
type endOfStream struct {
	Error *connectError `json:"error"`
}

// process is a process envd started, read from its stream.
type process struct {
	e    *envd
	pid  uint32
	body io.ReadCloser
	r    *bufio.Reader

	// mu guards what follows: who reads the stream, and what it ended with.
	mu      sync.Mutex
	reading bool
	ended   chan struct{}
	code    int
	err     error

	closeOnce sync.Once
	closeErr  error
}

// start starts req's process and reads its stream to its start event.
func (e *envd) start(ctx context.Context, req machine.ExecRequest) (*process, error) {
	if len(req.Argv) == 0 {
		return nil, errors.New("e2b: exec: no command")
	}
	cfg := map[string]any{"cmd": req.Argv[0], "args": req.Argv[1:]}
	if env := envOf(req.Env); len(env) > 0 {
		cfg["envs"] = env
	}
	if req.Dir != "" {
		cfg["cwd"] = req.Dir
	}
	msg, err := json.Marshal(map[string]any{"process": cfg, "stdin": true})
	if err != nil {
		return nil, err
	}
	frame := make([]byte, 5, 5+len(msg))
	binary.BigEndian.PutUint32(frame[1:], uint32(len(msg))) //nolint:gosec // G115: a request of ours, far under 4 GiB
	frame = append(frame, msg...)
	// The stream outlives ctx, which bounds starting it alone.
	streamCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	hreq, err := http.NewRequestWithContext(streamCtx, http.MethodPost, e.base+"/process.Process/Start", bytes.NewReader(frame))
	if err != nil {
		cancel()
		return nil, err
	}
	hreq.Header = e.header(req.User)
	hreq.Header.Set("Content-Type", "application/connect+json")
	stop := context.AfterFunc(ctx, cancel)
	resp, err := e.http.Do(hreq)
	if err != nil {
		cancel()
		return nil, fmt.Errorf("e2b: envd start %s: %w", req.Argv[0], errors.Join(machine.ErrUnreachable, err))
	}
	if resp.StatusCode != http.StatusOK {
		defer cancel()
		defer resp.Body.Close()
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return nil, envdError(resp.StatusCode, raw)
	}
	p := &process{e: e, body: bodyCancel{resp.Body, cancel}, r: bufio.NewReader(resp.Body), ended: make(chan struct{})}
	ev, end, err := p.next()
	stop()
	switch {
	case err != nil:
		_ = p.body.Close()
		return nil, fmt.Errorf("e2b: envd start %s: %w", req.Argv[0], err)
	case end != nil:
		_ = p.body.Close()
		return nil, fmt.Errorf("e2b: envd start %s: %w", req.Argv[0], end)
	case ev.Event.Start == nil:
		_ = p.body.Close()
		return nil, fmt.Errorf("e2b: envd start %s: the stream began without a start event", req.Argv[0])
	}
	p.pid = ev.Event.Start.PID
	return p, nil
}

// bodyCancel closes a stream's body and cancels its request.
type bodyCancel struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (b bodyCancel) Close() error {
	err := b.ReadCloser.Close()
	b.cancel()
	return err
}

// envOf is req.Env's KEY=VALUE pairs as a map.
func envOf(env []string) map[string]string {
	out := map[string]string{}
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		out[k] = v
	}
	return out
}

// maxMessage is the most one stream message may hold.
const maxMessage = 16 << 20

// next reads the stream's next message: an event, or its end (nil when it
// ended cleanly, as an error when it did not).
func (p *process) next() (event, error, error) {
	var hdr [5]byte
	if _, err := io.ReadFull(p.r, hdr[:]); err != nil {
		return event{}, nil, err
	}
	n := binary.BigEndian.Uint32(hdr[1:])
	if n > maxMessage {
		return event{}, nil, fmt.Errorf("a message of %d bytes", n)
	}
	raw := make([]byte, n)
	if _, err := io.ReadFull(p.r, raw); err != nil {
		return event{}, nil, err
	}
	if hdr[0]&2 != 0 {
		var eos endOfStream
		if err := json.Unmarshal(raw, &eos); err != nil {
			return event{}, nil, err
		}
		if eos.Error != nil {
			return event{}, eos.Error, nil
		}
		return event{}, io.EOF, nil
	}
	var ev event
	return ev, nil, json.Unmarshal(raw, &ev)
}

func (p *process) selector() map[string]any { return map[string]any{"pid": p.pid} }

// Write sends b to the process's stdin, a chunk per call.
func (p *process) Write(b []byte) (int, error) {
	sent := 0
	for len(b) > 0 {
		n := min(len(b), stdinChunk)
		if err := p.e.unary(context.Background(), "SendInput", map[string]any{
			"process": p.selector(), "input": map[string]any{"stdin": b[:n]},
		}); err != nil {
			// What was sent can't be told from what was not: the process
			// is killed, so what it read never passes for the whole input.
			_ = p.Close()
			return sent, fmt.Errorf("e2b: stdin: %w", err)
		}
		sent += n
		b = b[n:]
	}
	return sent, nil
}

func (p *process) CloseStdin() error {
	return p.e.unary(context.Background(), "CloseStdin", map[string]any{"process": p.selector()})
}

// Wait copies the process's output until it ends, and returns its exit
// code. A stream cut before its end event is an error: the process may
// still run.
func (p *process) Wait(stdout, stderr io.Writer) (int, error) {
	p.mu.Lock()
	if p.reading {
		p.mu.Unlock()
		<-p.ended
		return p.result()
	}
	p.reading = true
	p.mu.Unlock()
	p.read(stdout, stderr)
	return p.result()
}

func (p *process) result() (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.code, p.err
}

// read reads the stream to its end, writing output to stdout and stderr.
func (p *process) read(stdout, stderr io.Writer) {
	code, err := -1, error(nil)
	defer func() {
		_ = p.body.Close()
		p.mu.Lock()
		p.code, p.err = code, err
		p.mu.Unlock()
		close(p.ended)
	}()
	for {
		ev, end, rerr := p.next()
		switch {
		case rerr != nil:
			err = fmt.Errorf("e2b: lost process %d's stream before it ended: %w", p.pid, rerr)
			return
		case end != nil:
			err = fmt.Errorf("e2b: process %d's stream ended before the process did: %w", p.pid, end)
			return
		}
		switch e := ev.Event; {
		case e.Data != nil:
			if len(e.Data.Stdout) > 0 && stdout != nil {
				_, _ = stdout.Write(e.Data.Stdout)
			}
			if len(e.Data.Stderr) > 0 && stderr != nil {
				_, _ = stderr.Write(e.Data.Stderr)
			}
		case e.End != nil:
			code = e.End.ExitCode
			if !e.End.Exited && code == 0 {
				// Ended by a signal: envd reports -1 and no exit.
				code = -1
			}
			return
		}
	}
}

// killWait bounds how long Close waits for a killed process's end.
const killWait = 30 * time.Second

// Close kills the process if it still runs and reports whether it is
// gone: nil once its stream has ended, an error when that can't be told.
func (p *process) Close() error {
	p.closeOnce.Do(func() {
		select {
		case <-p.ended:
			return
		default:
		}
		serr := p.e.unary(context.Background(), "SendSignal", map[string]any{"process": p.selector(), "signal": "SIGNAL_SIGKILL"})
		p.mu.Lock()
		reading := p.reading
		p.reading = true
		p.mu.Unlock()
		if !reading {
			go p.read(io.Discard, io.Discard)
		}
		select {
		case <-p.ended:
			if _, err := p.result(); err != nil && serr != nil {
				p.closeErr = fmt.Errorf("e2b: process %d may still run: %w", p.pid, errors.Join(serr, err))
			}
		case <-time.After(killWait):
			_ = p.body.Close()
			p.closeErr = fmt.Errorf("e2b: process %d did not end within %s of its kill: %w", p.pid, killWait, errors.Join(serr, machine.ErrUnreachable))
		}
	})
	return p.closeErr
}
