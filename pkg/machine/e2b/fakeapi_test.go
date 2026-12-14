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
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/discobox-ai/vm/internal/fsutil"
	"github.com/discobox-ai/vm/pkg/guest"
	"github.com/discobox-ai/vm/pkg/machine"
	"github.com/discobox-ai/vm/pkg/machine/copyin"
)

const (
	fakeKey = "e2b_fake"
	// fakeDomain is one httptest's certificate covers, with one label
	// before it.
	fakeDomain  = "example.com"
	fakeProject = "a-project-1/"
	// fakeMachineID is every fresh guest's, as a template's memory gives it.
	fakeMachineID = "00000000000000000000000000000001"
)

// fakeAPI is E2B's control plane, and the proxy its sandboxes' ports are
// reached at, as they were seen to answer on Dec 14, 2026. A guest is a
// directory on this host, and its processes are this host's.
type fakeAPI struct {
	t    *testing.T
	srv  *httptest.Server
	dir  string
	stop chan struct{}

	mu        sync.Mutex
	sandboxes map[string]*fakeSandbox
	snapshots map[string]*fakeSnapshot
	procs     map[uint32]*fakeProc
	replays   map[string]string
	lastPID   uint32
	requests  []fakeRequest

	// lag is how long a listing shows a sandbox that was deleted, and a
	// snapshot is in use by one.
	lag time.Duration
	// pausing is how many reads show a sandbox just paused without a pause
	// mode.
	pausing int
	// cap is the plan's running sandboxes at once.
	cap int
	// hook, where set, is asked before each control plane call is done: a
	// positive status answers it so, not done; gateway does it and answers
	// 502; hang does it and never answers.
	hook func(method, path string) int
	// cutAfter cuts every process's stream after that many output events.
	cutAfter int
	// failStdinAt answers the nth SendInput 502, not done.
	failStdinAt atomic.Int64
	// loosen drops dnsServers from every network set, as an E2B that did
	// not take it would.
	loosen bool
}

const (
	gateway = -1
	hang    = -2
)

type fakeRequest struct{ host, method, path, key, token string }

type fakeSandbox struct {
	id, template, token string
	root                string
	meta                map[string]string
	net                 network
	state, mode         string
	unresponsive        bool
	// halted is a guest that powered itself off.
	halted  bool
	started time.Time
	timeout int64
	// modeIn is how many reads are left before mode shows.
	modeIn int
	// missed is whether a listing has left it out once.
	missed  bool
	deleted time.Time
	stops   int
}

type fakeSnapshot struct{ id, root string }

type fakeProc struct {
	sandbox string
	// os is the host's process, nil for one the fake plays itself.
	os     *os.Process
	cancel context.CancelFunc
	stdin  *io.PipeWriter
}

func newFakeAPI(t *testing.T) *fakeAPI {
	t.Helper()
	f := &fakeAPI{t: t, dir: t.TempDir(), stop: make(chan struct{}), cap: 10, pausing: 1, lag: 30 * time.Millisecond,
		sandboxes: map[string]*fakeSandbox{}, snapshots: map[string]*fakeSnapshot{}, procs: map[uint32]*fakeProc{}, replays: map[string]string{},
		// Past any of the host's own.
		lastPID: 1 << 23}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v2/sandboxes", f.createSandbox)
	mux.HandleFunc("GET /v2/sandboxes", f.listSandboxes)
	mux.HandleFunc("GET /sandboxes/{id}", f.getSandbox)
	mux.HandleFunc("DELETE /sandboxes/{id}", f.deleteSandbox)
	mux.HandleFunc("POST /sandboxes/{id}/pause", f.pauseSandbox)
	mux.HandleFunc("POST /v2/sandboxes/{id}/connect", f.connectSandbox)
	mux.HandleFunc("PUT /sandboxes/{id}/network", f.putNetwork)
	mux.HandleFunc("POST /sandboxes/{id}/snapshots", f.createSnapshot)
	mux.HandleFunc("GET /snapshots", f.listSnapshots)
	mux.HandleFunc("DELETE /templates/{id}", f.deleteTemplate)
	f.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, _, _ := net.SplitHostPort(r.Host)
		if host == "" {
			host = r.Host
		}
		f.mu.Lock()
		f.requests = append(f.requests, fakeRequest{host, r.Method, r.URL.EscapedPath(), r.Header.Get("X-API-Key"), r.Header.Get("X-Access-Token")})
		hook := f.hook
		f.mu.Unlock()
		if host != "api."+fakeDomain {
			f.serveSandbox(w, r, strings.TrimSuffix(host, "."+fakeDomain))
			return
		}
		if r.Header.Get("X-API-Key") != fakeKey {
			fail(w, http.StatusUnauthorized, "Invalid API key format")
			return
		}
		how := 0
		if hook != nil {
			how = hook(r.Method, r.URL.EscapedPath())
		}
		switch {
		case how == http.StatusTooManyRequests:
			w.Header().Set("Retry-After", "0")
			fail(w, how, "Rate limit exceeded, please try again later")
		case how > 0:
			fail(w, how, "a failure the test asked for")
		case how < 0:
			mux.ServeHTTP(httptest.NewRecorder(), r)
			if how == hang {
				f.hang(r)
				return
			}
			fail(w, http.StatusBadGateway, "bad gateway")
		default:
			mux.ServeHTTP(w, r)
		}
	}))
	t.Cleanup(func() {
		close(f.stop)
		f.mu.Lock()
		for _, s := range f.sandboxes {
			f.killAll(s)
		}
		f.mu.Unlock()
		f.srv.Close()
	})
	return f
}

// hang holds a request until its caller, or the test, ends.
func (f *fakeAPI) hang(r *http.Request) {
	select {
	case <-r.Context().Done():
	case <-f.stop:
	}
}

// driver is a driver of pool that calls the fake, and waits no second.
func (f *fakeAPI) driver(t *testing.T, pool string) *Driver {
	t.Helper()
	d, err := New(f.config(pool))
	if err != nil {
		t.Fatal(err)
	}
	d.api.poll = 5 * time.Millisecond
	return d
}

func (f *fakeAPI) config(pool string) machine.Config {
	return machine.Config{Pool: pool, Keys: machine.StaticKey(machine.Key{Secret: fakeKey}),
		DriverConfig: json.RawMessage(`{"domain":"` + fakeDomain + `","baseUrl":"https://api.` + fakeDomain + `"}`),
		RootCAs:      f.srv.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs,
		Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, network, f.srv.Listener.Addr().String())
		}}
}

func reply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if v != nil {
		raw, err := json.Marshal(v)
		if err != nil {
			panic(err)
		}
		_, _ = w.Write(raw)
	}
}

func fail(w http.ResponseWriter, status int, msg string) {
	reply(w, status, map[string]any{"code": status, "message": msg})
}

// decodeStrict reads a request's body, refusing a field the driver was not
// seen to send on E2B.
func decodeStrict(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		fail(w, http.StatusBadRequest, "body: "+err.Error())
		return false
	}
	return true
}

// tooLong refuses a run longer than the lowest plan's.
func tooLong(w http.ResponseWriter, seconds int64) bool {
	if seconds <= 3600 {
		return false
	}
	fail(w, http.StatusBadRequest, "Timeout cannot be greater than 1 hours")
	return true
}

// full refuses a start past the plan's cap, f.mu held.
func (f *fakeAPI) full(w http.ResponseWriter) bool {
	n := 0
	for _, s := range f.sandboxes {
		if s.state == stateRunning && s.deleted.IsZero() {
			n++
		}
	}
	if n < f.cap {
		return false
	}
	fail(w, http.StatusTooManyRequests, fmt.Sprintf("you have reached the maximum number of concurrent E2B sandboxes (%d)", f.cap))
	return true
}

func (f *fakeAPI) createSandbox(w http.ResponseWriter, r *http.Request) {
	var body newSandbox
	if !decodeStrict(w, r, &body) || tooLong(w, body.Timeout) {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	key := r.Header.Get("Idempotency-Key")
	if id, ok := f.replays[key]; ok && key != "" {
		reply(w, http.StatusCreated, map[string]any{"sandboxID": id})
		return
	}
	if f.full(w) {
		return
	}
	n := len(f.sandboxes) + 1
	s := &fakeSandbox{id: fmt.Sprintf("i%05d%s", n, fsutil.RandomHex(4)), template: body.Template, token: "envd-" + fsutil.RandomHex(8),
		meta: body.Metadata, net: body.Network, state: stateRunning, started: time.Now(), timeout: body.Timeout}
	s.root = filepath.Join(f.dir, s.id)
	if s.net.AllowPublic == nil {
		private := false
		s.net.AllowPublic = &private
	}
	if f.loosen {
		s.net.DNSServers = nil
	}
	if snap, ok := f.snapshots[body.Template]; ok {
		if err := os.CopyFS(s.root, os.DirFS(snap.root)); err != nil {
			fail(w, http.StatusInternalServerError, err.Error())
			return
		}
	} else if body.Template == defaultBase {
		f.must(os.MkdirAll(filepath.Join(s.root, "etc"), 0o755))
		f.must(os.WriteFile(filepath.Join(s.root, "etc/machine-id"), []byte(fakeMachineID+"\n"), 0o644))
		f.must(os.WriteFile(filepath.Join(s.root, "etc/hosts"), []byte("127.0.0.1 localhost\n127.0.1.1 e2b.local\n"), 0o644))
	} else {
		fail(w, http.StatusNotFound, "template '"+body.Template+"' not found")
		return
	}
	f.sandboxes[s.id] = s
	if key != "" {
		f.replays[key] = s.id
	}
	reply(w, http.StatusCreated, map[string]any{"sandboxID": s.id, "envdAccessToken": s.token})
}

func (f *fakeAPI) must(err error) {
	if err != nil {
		f.t.Error(err)
	}
}

// view is a sandbox as a listing has it: no network, pause mode, or token.
func (s *fakeSandbox) view() map[string]any {
	started := s.started
	if s.state == statePaused {
		started = started.Truncate(time.Microsecond)
	}
	return map[string]any{"sandboxID": s.id, "templateID": s.template, "state": s.state, "metadata": s.meta,
		"startedAt": started.UTC().Format(time.RFC3339Nano), "cpuCount": 2, "memoryMB": 512}
}

// live is a sandbox that is there, or a 404, f.mu held.
func (f *fakeAPI) live(w http.ResponseWriter, r *http.Request) *fakeSandbox {
	s := f.sandboxes[r.PathValue("id")]
	if s == nil || !s.deleted.IsZero() {
		fail(w, http.StatusNotFound, fmt.Sprintf("sandbox %q doesn't exist or you don't have access to it", r.PathValue("id")))
		return nil
	}
	return s
}

func (f *fakeAPI) getSandbox(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s := f.live(w, r)
	if s == nil {
		return
	}
	v := s.view()
	v["network"] = s.net
	if s.state == statePaused {
		if s.modeIn > 0 {
			s.modeIn--
		} else {
			v["pauseMode"] = s.mode
			v["envdUnresponsiveAtPause"] = s.unresponsive
		}
	} else {
		v["envdAccessToken"] = s.token
	}
	reply(w, http.StatusOK, v)
}

// listSandboxes pages by two, shows a deleted sandbox for lag, and leaves
// each one out of the first listing that should have it.
func (f *fakeAPI) listSandboxes(w http.ResponseWriter, r *http.Request) {
	want, err := url.ParseQuery(r.URL.Query().Get("metadata"))
	if err != nil {
		fail(w, http.StatusBadRequest, err.Error())
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	var ids []string
	for id, s := range f.sandboxes {
		match := s.deleted.IsZero() || time.Since(s.deleted) < f.lag
		for k := range want {
			match = match && s.meta[k] == want.Get(k)
		}
		if !match {
			continue
		}
		if !s.missed {
			s.missed = true
			continue
		}
		ids = append(ids, id)
	}
	f.page(w, r, ids, func(id string) any { return f.sandboxes[id].view() })
}

func (f *fakeAPI) page(w http.ResponseWriter, r *http.Request, ids []string, view func(string) any) {
	slices.Sort(ids)
	after := r.URL.Query().Get("nextToken")
	out := []any{}
	for i, id := range ids {
		if id <= after {
			continue
		}
		out = append(out, view(id))
		if len(out) == 2 {
			if i < len(ids)-1 {
				w.Header().Set("X-Next-Token", id)
			}
			break
		}
	}
	reply(w, http.StatusOK, out)
}

func (f *fakeAPI) deleteSandbox(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if s := f.live(w, r); s != nil {
		f.killAll(s)
		s.deleted = time.Now()
		reply(w, http.StatusNoContent, nil)
	}
}

// killAll ends a guest's processes, f.mu held.
func (f *fakeAPI) killAll(s *fakeSandbox) {
	for pid, p := range f.procs {
		if p.sandbox == s.id {
			f.killProc(pid)
		}
	}
}

func (f *fakeAPI) killProc(pid uint32) {
	p := f.procs[pid]
	if p == nil {
		return
	}
	if p.os != nil {
		killSession(p.os.Pid)
	}
	p.cancel()
	_ = p.stdin.CloseWithError(errors.New("killed"))
}

func (f *fakeAPI) pauseSandbox(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Memory *bool `json:"memory"`
	}
	if !decodeStrict(w, r, &body) {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	s := f.live(w, r)
	if s == nil {
		return
	}
	disk := body.Memory != nil && !*body.Memory
	switch {
	case s.state == statePaused:
		fail(w, http.StatusConflict, "Sandbox '"+s.id+"' is already paused")
		return
	case disk && s.halted:
		fail(w, http.StatusServiceUnavailable, "Sandbox '"+s.id+"' cannot be paused right now because the sandbox guest agent is not responding")
		return
	case disk:
		f.killAll(s)
		s.mode = "filesystem"
	default:
		s.mode, s.unresponsive = pauseFull, s.halted
	}
	s.state, s.modeIn = statePaused, f.pausing
	s.stops++
	reply(w, http.StatusNoContent, nil)
}

func (f *fakeAPI) connectSandbox(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Timeout int64 `json:"timeout"`
		Memory  *bool `json:"memory"`
	}
	if !decodeStrict(w, r, &body) || tooLong(w, body.Timeout) {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	s := f.live(w, r)
	if s == nil {
		return
	}
	if s.state == statePaused {
		cold := s.mode != pauseFull || body.Memory != nil && !*body.Memory
		if s.unresponsive && !cold {
			fail(w, http.StatusConflict, "sandbox_snapshot_guest_agent_unresponsive")
			return
		}
		if f.full(w) {
			return
		}
		if cold {
			f.killAll(s)
		}
		s.state, s.mode, s.unresponsive, s.halted = stateRunning, "", false, false
		s.started, s.timeout = time.Now(), body.Timeout
	}
	reply(w, http.StatusCreated, map[string]any{"sandboxID": s.id, "envdAccessToken": s.token})
}

func (f *fakeAPI) putNetwork(w http.ResponseWriter, r *http.Request) {
	var body network
	if !decodeStrict(w, r, &body) {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	s := f.live(w, r)
	if s == nil {
		return
	}
	if s.state != stateRunning {
		fail(w, http.StatusNotFound, "sandbox is not running")
		return
	}
	body.AllowPublic, body.ExposeLocalhost = s.net.AllowPublic, s.net.ExposeLocalhost
	if f.loosen {
		body.DNSServers = nil
	}
	s.net = body
	reply(w, http.StatusNoContent, nil)
}

func (f *fakeAPI) createSnapshot(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name   string `json:"name"`
		Memory *bool  `json:"memory"`
	}
	if !decodeStrict(w, r, &body) {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	s := f.live(w, r)
	if s == nil {
		return
	}
	if s.state != stateRunning {
		fail(w, http.StatusNotFound, "sandbox is not running")
		return
	}
	snap := &fakeSnapshot{id: fakeProject + body.Name + ":default", root: filepath.Join(f.dir, "snap-"+fsutil.RandomHex(8))}
	if err := os.CopyFS(snap.root, os.DirFS(s.root)); err != nil {
		fail(w, http.StatusInternalServerError, err.Error())
		return
	}
	f.snapshots[snap.id] = snap
	reply(w, http.StatusCreated, map[string]any{"snapshotID": snap.id, "names": []string{fakeProject + body.Name}})
}

func (f *fakeAPI) listSnapshots(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var ids []string
	for id := range f.snapshots {
		ids = append(ids, id)
	}
	f.page(w, r, ids, func(id string) any { return map[string]any{"snapshotID": id} })
}

func (f *fakeAPI) deleteTemplate(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	id := r.PathValue("id")
	if f.snapshots[id] == nil {
		fail(w, http.StatusNotFound, "template '"+id+"' not found")
		return
	}
	for _, s := range f.sandboxes {
		if s.template == id && (s.deleted.IsZero() || time.Since(s.deleted) < f.lag) {
			fail(w, http.StatusBadRequest, "cannot delete template '"+id+"' because there are "+s.state+" sandboxes using it")
			return
		}
	}
	delete(f.snapshots, id)
	reply(w, http.StatusNoContent, nil)
}

// serveSandbox is E2B's proxy to a sandbox's port, and envd behind its own.
func (f *fakeAPI) serveSandbox(w http.ResponseWriter, r *http.Request, label string) {
	port, id, _ := strings.Cut(label, "-")
	f.mu.Lock()
	s := f.sandboxes[id]
	up := s != nil && s.deleted.IsZero() && s.state == stateRunning
	halted := up && s.halted
	token := ""
	if s != nil {
		token = s.token
	}
	f.mu.Unlock()
	switch {
	case !up:
		fail(w, http.StatusBadGateway, "The sandbox was not found")
		return
	case halted:
		f.hang(r)
		return
	case port != strconv.Itoa(envdPort):
		fail(w, http.StatusBadGateway, "The sandbox is running but port is not open")
		return
	case r.URL.Path == "/health":
		w.WriteHeader(http.StatusNoContent)
		return
	case r.Header.Get("X-Access-Token") != token:
		fail(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	switch r.URL.Path {
	case "/process.Process/Start":
		f.startProcess(w, r, s)
	case "/process.Process/SendInput", "/process.Process/CloseStdin":
		f.stdin(w, r, strings.HasSuffix(r.URL.Path, "CloseStdin"))
	default:
		http.NotFound(w, r)
	}
}

func (f *fakeAPI) stdin(w http.ResponseWriter, r *http.Request, end bool) {
	if !end && f.failStdinAt.Add(-1) == 0 {
		fail(w, http.StatusBadGateway, "bad gateway")
		return
	}
	var body processRequest
	if !decodeStrict(w, r, &body) {
		return
	}
	f.mu.Lock()
	p := f.procs[body.Process.PID]
	f.mu.Unlock()
	if p == nil {
		reply(w, http.StatusNotFound, map[string]any{"code": "not_found", "message": fmt.Sprintf("process with pid %d not found", body.Process.PID)})
		return
	}
	if end {
		_ = p.stdin.Close()
	} else {
		// It blocks until the process reads, as envd's does.
		_, _ = p.stdin.Write(body.Input.Stdin)
	}
	reply(w, http.StatusOK, struct{}{})
}

// stream writes a process's events, and is deaf to a client that left: the
// process lives on.
type stream struct {
	mu  sync.Mutex
	w   http.ResponseWriter
	cut int
	out int
	// started is closed once the start event is sent: envd sends no output
	// before it, and a client may drop what comes first.
	started chan struct{}
}

func (s *stream) send(flag byte, v any) {
	raw, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, _ = s.w.Write(append(binary.BigEndian.AppendUint32([]byte{flag}, uint32(len(raw))), raw...)) //nolint:gosec // G115: a test's message
	if fl, ok := s.w.(http.Flusher); ok {
		fl.Flush()
	}
}

func (s *stream) event(kind string, v any) {
	s.send(0, map[string]any{"event": map[string]any{kind: v}})
}

type output struct {
	s    *stream
	name string
	cut  func()
}

func (o output) Write(b []byte) (int, error) {
	<-o.s.started
	o.s.event("data", map[string][]byte{o.name: b})
	o.s.mu.Lock()
	o.s.out++
	cut := o.s.cut > 0 && o.s.out == o.s.cut
	o.s.mu.Unlock()
	if cut {
		o.cut()
	}
	return len(b), nil
}

func (f *fakeAPI) startProcess(w http.ResponseWriter, r *http.Request, s *fakeSandbox) {
	var req startRequest
	raw, err := io.ReadAll(r.Body)
	if err == nil && len(raw) > 5 {
		err = json.Unmarshal(raw[5:], &req)
	}
	if err != nil {
		fail(w, http.StatusBadRequest, err.Error())
		return
	}
	out := &stream{w: w, cut: f.cutAfter, started: make(chan struct{})}
	w.Header().Set("Content-Type", "application/connect+json")
	auth, _ := base64.StdEncoding.DecodeString(strings.TrimPrefix(r.Header.Get("Authorization"), "Basic "))
	user := strings.TrimSuffix(string(auth), ":")
	if user != "root" && user != "user" {
		out.send(2, map[string]any{"error": map[string]string{"code": "unauthenticated", "message": "invalid username: '" + user + "'"}})
		return
	}
	argv := append([]string{req.Process.Cmd}, req.Process.Args...)
	if len(argv) < 4 || !slices.Equal(argv[:3], []string{"setsid", "--wait", "--"}) {
		f.t.Errorf("a process that leads no session of its own: %q", argv)
	}
	argv = argv[3:]
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	gone, cut := context.WithCancel(context.Background())
	defer cut()
	stdin, in := io.Pipe()
	defer stdin.Close()
	p := &fakeProc{sandbox: s.id, cancel: cancel, stdin: in}
	stdout, stderr := output{out, "stdout", cut}, output{out, "stderr", cut}
	ended := make(chan map[string]any, 1)
	f.mu.Lock()
	f.lastPID++
	pid := f.lastPID
	cmd := f.command(s, user, req.Process, argv)
	play := f.play(s, argv)
	if play == nil {
		cmd.Stdout, cmd.Stderr = stdout, stderr
		// An orphan may hold them open.
		cmd.WaitDelay = time.Second
		pipe, perr := cmd.StdinPipe()
		if err = errors.Join(perr, cmd.Start()); err != nil {
			f.mu.Unlock()
			out.event("start", map[string]any{"pid": pid})
			out.event("data", map[string][]byte{"stderr": []byte("/usr/bin/nice: " + err.Error())})
			out.event("end", map[string]any{"exitCode": 127, "exited": true, "status": "exit status 127"})
			out.send(2, struct{}{})
			return
		}
		p.os, pid = cmd.Process, uint32(cmd.Process.Pid) //nolint:gosec // G115: a PID
		go func() {
			_, _ = io.Copy(pipe, stdin)
			_ = pipe.Close()
			_, _ = io.Copy(io.Discard, stdin)
		}()
	}
	f.procs[pid] = p
	f.mu.Unlock()
	out.event("start", map[string]any{"pid": pid})
	close(out.started)
	go func() {
		defer func() {
			f.mu.Lock()
			delete(f.procs, pid)
			f.mu.Unlock()
		}()
		var code int
		if play != nil {
			code = play(stdin, stdout, stderr)
		} else {
			_ = cmd.Wait()
			code = cmd.ProcessState.ExitCode()
		}
		end := map[string]any{"status": fmt.Sprintf("exit status %d", code)}
		if code < 0 || ctx.Err() != nil {
			end = map[string]any{"exitCode": -1, "status": "signal: killed"}
		} else {
			end["exited"] = true
			if code != 0 {
				end["exitCode"] = code
			}
		}
		ended <- end
	}()
	select {
	case end := <-ended:
		out.event("end", end)
		out.send(2, struct{}{})
	case <-gone.Done():
		// The stream is cut, and the process runs on.
		panic(http.ErrAbortHandler)
	}
}

func (f *fakeAPI) command(s *fakeSandbox, user string, req processConfig, argv []string) *exec.Cmd {
	cmd := exec.CommandContext(context.Background(), argv[0], argv[1:]...) //nolint:gosec // G204: the test's own commands
	cmd.Dir = guest.Resolve(s.root, req.Cwd)
	home := map[string]string{"root": "/root", "user": "/home/user"}[user]
	cmd.Env = append(os.Environ(), guest.RootEnv+"="+s.root, "USER="+user, "HOME="+home, "E2B_SANDBOX=true")
	for k, v := range req.Envs {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	ownSession(cmd)
	return cmd
}

func isScript(argv []string, script string) bool {
	return len(argv) > 3 && argv[0] == "sh" && argv[1] == "-c" && argv[2] == script
}

// play is what the fake does itself for a command that needs a guest of its
// own, or root; nil is one it runs.
func (f *fakeAPI) play(s *fakeSandbox, argv []string) func(stdin io.Reader, stdout, stderr io.Writer) int {
	switch {
	case isScript(argv, infoScript):
		return func(_ io.Reader, stdout, _ io.Writer) int {
			_, _ = io.WriteString(stdout, map[string]string{"amd64": "x86_64", "arm64": "aarch64"}[runtime.GOARCH]+"\ne2b.local\n")
			return 0
		}
	case isScript(argv, syncScript) || slices.Equal(argv, []string{"sync"}):
		return func(io.Reader, io.Writer, io.Writer) int { return 0 }
	case isScript(argv, killScript):
		return func(io.Reader, io.Writer, io.Writer) int {
			pid, _ := strconv.ParseUint(argv[4], 10, 32)
			f.mu.Lock()
			defer f.mu.Unlock()
			if p := f.procs[uint32(pid)]; p != nil && p.sandbox == s.id {
				f.killProc(uint32(pid))
			}
			return 0
		}
	case isScript(argv, prepareScript):
		// The script itself, on the guest's files.
		at := strings.NewReplacer("/etc/", s.root+"/etc/", "/var/lib/", s.root+"/var/lib/", "\nsync", "").Replace(prepareScript)
		return func(_ io.Reader, _, stderr io.Writer) int {
			cmd := exec.CommandContext(context.Background(), "sh", append([]string{"-c", at, "sh"}, argv[4:]...)...) //nolint:gosec // G204: the driver's own script
			cmd.Stderr = stderr
			if err := cmd.Run(); err != nil {
				return 1
			}
			return 0
		}
	}
	// The core's copy scripts, under the guest's root.
	if len(argv) > 2 && isCopy(argv) {
		return func(stdin io.Reader, stdout, stderr io.Writer) int {
			code, _ := copyin.Play(s.root, argv, stdin, stdout, stderr)
			return code
		}
	}
	return nil
}

// isCopy asks copyin whether it plays argv, in a root of nothing.
func isCopy(argv []string) bool {
	dir, err := os.MkdirTemp("", "e2b-copy")
	if err != nil {
		return false
	}
	defer os.RemoveAll(dir)
	_, ok := copyin.Play(dir, argv, bytes.NewReader(nil), io.Discard, io.Discard)
	return ok
}

// poweroff is the guest powering itself off.
func (f *fakeAPI) poweroff(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s := f.sandboxes[id]
	f.killAll(s)
	s.halted = true
}

// file reads a file of a sandbox's guest.
func (f *fakeAPI) file(t *testing.T, id, path string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(f.dir, id, path))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// left names what is on the fake account.
func (f *fakeAPI) left() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for id, s := range f.sandboxes {
		if s.deleted.IsZero() {
			out = append(out, "sandbox "+id+" of "+s.meta[metaInstance])
		}
	}
	for id := range f.snapshots {
		out = append(out, "snapshot "+id)
	}
	return out
}
