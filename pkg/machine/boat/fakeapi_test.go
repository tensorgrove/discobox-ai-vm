package boat

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/discobox-ai/vm/pkg/guest"
	"github.com/discobox-ai/vm/pkg/machine"
	"github.com/discobox-ai/vm/pkg/machine/copyin"
)

// fakeKey is the key the fake takes.
const fakeKey = "boat_synthetic"

// fakeSnapshot is the one saved snapshot the fake has, whose disk holds its
// name in /srv/base. Boat's were never seen: the key can't read them.
const fakeSnapshot = "web-stack"

// fakeAPI is Boat's API with no cloud behind it, as the driver calls it and
// as it answered on Dec 13, 2026. A sandbox is a directory standing in for
// its disk, and a fork a copy of it. Its machine is an SSH server on this
// host's loopback, which runs each command on this host, in the sandbox's
// directory, and plays the driver's own scripts and the core's copies
// instead. A stop leaves the machine and its processes as they are, and a
// resume finds them, as Boat's does for a while; only a reboot, or a cold
// resume, ends them.
//
// Its listing pages two at a time whatever the limit asked, and one by VM
// leaves each sandbox out once in a while, never twice in a row.
type fakeAPI struct {
	t   *testing.T
	dir string
	srv *httptest.Server
	// proxy serves every hosted port, over TLS.
	proxy *httptest.Server

	mu        sync.Mutex
	sandboxes []*fakeSandbox
	// made is what each idempotency key made, and of which body.
	made     map[string]fakeMade
	requests []fakeRequest
	created  time.Time
	// starts counts the creates, forks and resumes served.
	starts int
	// lag is how long a sandbox made is not listed.
	lag time.Duration
	// settle is how many reads answer a state on the way to the next.
	settle int
	// cold has a resume find its machine gone.
	cold bool
	// trial refuses a sandbox that never stops on its own.
	trial bool
	// maxRunning is the most sandboxes that run at once, zero for any.
	maxRunning int
	// noHost is a key without the host action.
	noHost bool
	// fail, if set, answers a request in the API's place where it reports
	// so. f.mu is not held.
	fail func(w http.ResponseWriter, r *http.Request) bool
	// dropAnswer, if set, has a request served and then its connection
	// closed with no answer.
	dropAnswer func(r *http.Request) bool
	// services are the guests' HTTP services, by sandbox ID.
	services map[string]http.Handler
	// holdExit, if set, closes a command's connection once it has run, in
	// place of saying how it exited.
	holdExit func(argv []string) bool
}

type fakeMade struct{ id, body string }

type fakeRequest struct{ method, host, path, auth, body string }

type fakeSandbox struct {
	id, name string
	state    string
	next     string
	reads    int
	labels   map[string]string
	kind     size
	created  time.Time
	// listed counts the listings by VM that held it, by client, so that
	// one leaves it out, and never two of a client's in a row.
	listed     map[string]int
	network    networkWrite
	fenceReads int
	ttl        *int
	noEnv      bool
	visibility string
	stop       *stopOp
	root       string
	public     bool
	vm         *fakeVM
}

// up is a sandbox whose machine runs.
func (s *fakeSandbox) up() bool { return s.state == "idle" || s.next == "idle" }

// fakeVM is a sandbox's machine: an SSH server and what runs behind it.
type fakeVM struct {
	f     *fakeAPI
	root  string
	host  ssh.Signer
	ln    net.Listener
	mu    sync.Mutex
	boot  string
	off   bool
	conns map[net.Conn]bool
	procs map[*exec.Cmd]bool
	execs int
	// maxSessions is the most sessions a connection holds.
	maxSessions int
}

func newFakeAPI(t *testing.T) *fakeAPI {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("the fake Boat's guests run on the host, with its flock, setsid and /proc, and Boat's guests are linux")
	}
	f := &fakeAPI{t: t, dir: t.TempDir(), made: map[string]fakeMade{}, services: map[string]http.Handler{}, settle: 1}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /sandboxes", f.list)
	mux.HandleFunc("POST /sandboxes", f.create)
	mux.HandleFunc("POST /sandboxes/{id}/fork", f.create)
	mux.HandleFunc("GET /sandboxes/{id}", f.with(f.read))
	mux.HandleFunc("PATCH /sandboxes/{id}", f.with(f.patch))
	mux.HandleFunc("DELETE /sandboxes/{id}", f.with(f.remove))
	mux.HandleFunc("POST /sandboxes/{id}/stop", f.with(f.stop))
	mux.HandleFunc("POST /sandboxes/{id}/resume", f.with(f.resume))
	mux.HandleFunc("POST /sandboxes/{id}/recover", f.with(f.recover))
	mux.HandleFunc("PUT /sandboxes/{id}/network", f.with(f.putNetwork))
	mux.HandleFunc("POST /sandboxes/{id}/host", f.with(f.hostPort))
	mux.HandleFunc("POST /sandboxes/{id}/commands", f.command)
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		f.mu.Lock()
		f.requests = append(f.requests, fakeRequest{r.Method, r.Host, r.URL.Path, r.Header.Get("Authorization"), string(body)})
		fail, drop := f.fail, f.dropAnswer
		f.mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer "+fakeKey {
			refuse(w, http.StatusUnauthorized, "unauthorized", "unauthorized")
			return
		}
		if fail != nil && fail(w, r) {
			return
		}
		if drop != nil && drop(r) {
			http.StripPrefix(apiPath, mux).ServeHTTP(httptest.NewRecorder(), r)
			panic(http.ErrAbortHandler)
		}
		http.StripPrefix(apiPath, mux).ServeHTTP(w, r)
	}))
	f.srv.Config.ErrorLog = nil
	f.proxy = httptest.NewTLSServer(http.HandlerFunc(f.serveHosted))
	t.Cleanup(func() {
		f.srv.Close()
		f.proxy.Close()
		f.mu.Lock()
		defer f.mu.Unlock()
		for _, s := range f.sandboxes {
			s.vm.gone()
		}
	})
	return f
}

// driver is a driver of pool against the fake, which waits little.
func (f *fakeAPI) driver(t *testing.T, pool string) *Driver {
	t.Helper()
	config, err := json.Marshal(Config{BaseURL: f.srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	d, err := New(machine.Config{Pool: pool, DriverConfig: config, Keys: machine.StaticKey(machine.Key{Secret: fakeKey})})
	if err != nil {
		t.Fatal(err)
	}
	d.poll, d.api.poll, d.offLimit = 5*time.Millisecond, 5*time.Millisecond, 200*time.Millisecond
	return d
}

// set changes the fake.
func (f *fakeAPI) set(change func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change()
}

// only is the fake's one sandbox.
func (f *fakeAPI) only(t *testing.T) *fakeSandbox {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.sandboxes) != 1 {
		t.Fatalf("the fake holds %d sandboxes, want one", len(f.sandboxes))
	}
	return f.sandboxes[0]
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func reply(w http.ResponseWriter, status int, v map[string]any) {
	w.Header().Set("Content-Type", "application/json;charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v) //nolint:errchkjson // the fake's own answers
}

// refuse answers an error in Boat's envelope.
func refuse(w http.ResponseWriter, status int, code, message string) {
	reply(w, status, map[string]any{"ok": false, "type": "sandbox.error", "status": status, "code": code, "message": message,
		"error": map[string]any{"code": code, "message": message, "status": status}})
}

// decodeStrict reads a request's body, refusing a field the fake has not
// seen Boat take from the driver.
func decodeStrict(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil && !errors.Is(err, io.EOF) {
		refuse(w, http.StatusBadRequest, "invalid_request", err.Error())
		return false
	}
	return true
}

// with gives a handler the sandbox of its path, f.mu held, or answers 404.
func (f *fakeAPI) with(h func(http.ResponseWriter, *http.Request, *fakeSandbox)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		i := slices.IndexFunc(f.sandboxes, func(s *fakeSandbox) bool { return s.id == r.PathValue("id") })
		if i < 0 {
			refuse(w, http.StatusNotFound, "not_found", "not_found")
			return
		}
		h(w, r, f.sandboxes[i])
	}
}

// move has a sandbox read as it is for settle reads more, and then as to.
func (f *fakeAPI) move(s *fakeSandbox, through, to string) {
	s.state, s.next, s.reads = through, to, f.settle
}

// json is a sandbox as Boat reports it.
func (s *fakeSandbox) json() map[string]any {
	health, reason := "ok", any(nil)
	var endpoint any
	if s.up() || s.state == stateArchived || s.state == stateArchiving {
		// A stopped one still reads its last address.
		endpoint = s.vm.ln.Addr().String()
	}
	if s.vm.isOff() && s.up() {
		health, reason = "degraded", "The machine is up but our agent on it is not answering. It keeps running."
	}
	status := "none"
	if s.network.Mode != modeOpen {
		status = "enforced"
		if s.fenceReads > 0 {
			s.fenceReads--
			status = "pending"
		}
	}
	allow := s.network.Allow
	if allow == nil {
		allow = []string{}
	}
	v := map[string]any{
		"id": s.id, "name": s.name, "state": s.state, "error": nil, "labels": s.labels, "health": health, "healthReason": reason,
		"type": s.kind.name, "vcpu": s.kind.cpus, "memoryGB": s.kind.memory >> 30, "createdAt": s.created.UTC().Format(time.RFC3339Nano),
		"sshEndpoint": endpoint, "ip": "2001:db8::1", "ttlSeconds": s.ttl, "archiveAfter": nil, "dataExpiredAt": nil,
		"network": map[string]any{"mode": s.network.Mode, "allow": allow, "inbound": s.network.Inbound, "status": status},
		"stop":    s.stop,
	}
	if s.ttl != nil {
		v["archiveAfter"] = time.Now().Add(time.Duration(*s.ttl) * time.Second).UTC().Format(time.RFC3339Nano)
	}
	return v
}

// listParams are the parameters of a listing the fake knows.
var listParams = []string{"limit", "cursor", "label"}

func (f *fakeAPI) list(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	for k := range q {
		if !slices.Contains(listParams, k) {
			refuse(w, http.StatusBadRequest, "invalid_query", "unknown parameter "+k)
			return
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	byVM := false
	var match []*fakeSandbox
	for _, s := range f.sandboxes {
		ok := time.Since(s.created) >= f.lag
		for _, l := range q["label"] {
			k, v, _ := strings.Cut(l, "=")
			byVM = byVM || k == labelInstance
			ok = ok && s.labels[k] == v
		}
		if !ok {
			continue
		}
		if q.Get("cursor") == "" && byVM {
			if s.listed[r.RemoteAddr]++; s.listed[r.RemoteAddr]%5 == 0 {
				continue
			}
		}
		match = append(match, s)
	}
	// Newest first, as Boat's.
	slices.Reverse(match)
	if c := q.Get("cursor"); c != "" {
		i := slices.IndexFunc(match, func(s *fakeSandbox) bool { return s.id == c })
		match = match[i+1:]
	}
	page := map[string]any{"nextCursor": nil, "hasMore": false, "limit": 2}
	if len(match) > 2 {
		match = match[:2]
		page["hasMore"], page["nextCursor"] = true, match[1].id
	}
	out := []any{}
	for _, s := range match {
		out = append(out, s.json())
	}
	reply(w, http.StatusOK, map[string]any{"ok": true, "type": "sandbox.list", "sandboxes": out, "pageInfo": page})
}

var labelKey = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,62}$`)

// running counts the sandboxes whose machine runs.
func (f *fakeAPI) running() int {
	n := 0
	for _, s := range f.sandboxes {
		if s.up() {
			n++
		}
	}
	return n
}

// create makes a sandbox, or, of a path with an ID, a fork of one. The same
// idempotency key answers the same sandbox, as it is now.
func (f *fakeAPI) create(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	r.Body = io.NopCloser(bytes.NewReader(raw))
	var req createBody
	if !decodeStrict(w, r, &req) {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if made, ok := f.made[r.Header.Get("Idempotency-Key")]; ok {
		i := slices.IndexFunc(f.sandboxes, func(s *fakeSandbox) bool { return s.id == made.id })
		if made.body != string(raw) || i < 0 {
			refuse(w, http.StatusConflict, "idempotency_key_reused", "the key was used for another request")
			return
		}
		reply(w, http.StatusAccepted, map[string]any{"ok": true, "sandbox": f.sandboxes[i].json()})
		return
	}
	var src *fakeSandbox
	if id := r.PathValue("id"); id != "" {
		i := slices.IndexFunc(f.sandboxes, func(s *fakeSandbox) bool { return s.id == id })
		switch {
		case i < 0:
			refuse(w, http.StatusNotFound, "not_found", "not_found")
			return
		case req.Name != "" || req.Visibility != "" || req.Snapshots != nil:
			refuse(w, http.StatusBadRequest, "invalid_request", "a fork takes none of these")
			return
		}
		src = f.sandboxes[i]
	}
	kind := sizes[1]
	if src != nil {
		kind = src.kind
	}
	if i := slices.IndexFunc(sizes, func(s size) bool { return s.name == req.Type }); i >= 0 {
		kind = sizes[i]
	} else if req.Type != "" {
		refuse(w, http.StatusBadRequest, "invalid_type", "no such type")
		return
	}
	switch {
	case f.trial && (req.TTL == nil || *req.TTL > trialTTL):
		refuse(w, http.StatusBadRequest, "trial_auto_stop_required", "A trial sandbox stops on its own.")
		return
	case f.maxRunning > 0 && f.running() >= f.maxRunning:
		refuse(w, http.StatusTooManyRequests, "limit_reached", "Too many sandboxes run.")
		return
	case len(req.Labels) > 20 || slices.ContainsFunc(keys(req.Labels), func(k string) bool { return !labelKey.MatchString(k) || len(req.Labels[k]) > 256 }):
		refuse(w, http.StatusBadRequest, "invalid_labels", "bad labels")
		return
	case req.From != "" && req.From != fakeSnapshot:
		refuse(w, http.StatusNotFound, "snapshot_not_found", "No such saved snapshot.")
		return
	case len(req.Name) > maxSandboxName:
		refuse(w, http.StatusBadRequest, "invalid_name", "bad name")
		return
	case !validNetwork(w, req.Network):
		return
	}
	id := "bx_" + randomHex(4)
	root := filepath.Join(f.dir, id)
	var err error
	if src != nil {
		err = os.CopyFS(root, os.DirFS(src.root))
		// A snapshot leaves these out.
		_ = os.RemoveAll(filepath.Join(root, "tmp"))
	} else {
		err = os.MkdirAll(filepath.Join(root, "srv"), 0o755) //nolint:gosec // G301: a guest's directory
		if req.From != "" {
			err = errors.Join(err, os.WriteFile(filepath.Join(root, "srv", "base"), []byte(req.From), 0o600))
		}
	}
	if err != nil {
		refuse(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	now := time.Now()
	if !now.After(f.created) {
		now = f.created.Add(time.Microsecond)
	}
	f.created = now
	s := &fakeSandbox{id: id, name: req.Name, labels: req.Labels, kind: kind, created: now, network: req.Network, fenceReads: f.settle, listed: map[string]int{},
		ttl: req.TTL, noEnv: req.NoEnv, visibility: req.Visibility, root: root, vm: f.newVM(root)}
	if src != nil {
		s.name = src.name + " fork"
	}
	f.move(s, "provisioned", "idle")
	f.sandboxes = append(f.sandboxes, s)
	f.starts++
	if key := r.Header.Get("Idempotency-Key"); key != "" {
		f.made[key] = fakeMade{id, string(raw)}
	}
	reply(w, http.StatusAccepted, map[string]any{"ok": true, "type": "sandbox.created", "status": "provisioning", "sandbox": s.json()})
}

func keys(m map[string]string) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}

// validNetwork refuses a policy Boat's spec refuses.
func validNetwork(w http.ResponseWriter, n networkWrite) bool {
	ok := n.Inbound == "open" || n.Inbound == "boat-only"
	switch n.Mode {
	case modeAllow:
		ok = ok && len(n.Allow) > 0 && len(n.Allow) <= maxAllow
	case modeOpen, modeDeny:
		ok = ok && len(n.Allow) == 0
	default:
		ok = false
	}
	if !ok {
		refuse(w, http.StatusBadRequest, "invalid_network_policy", "a bad policy")
	}
	return ok
}

func (f *fakeAPI) read(w http.ResponseWriter, _ *http.Request, s *fakeSandbox) {
	if s.next != "" {
		if s.reads > 0 {
			s.reads--
		} else {
			s.state, s.next = s.next, ""
			if s.state == stateArchived {
				s.stop.Status = "completed"
			}
		}
	}
	reply(w, http.StatusOK, map[string]any{"ok": true, "type": "sandbox.info", "sandbox": s.json()})
}

func (f *fakeAPI) patch(w http.ResponseWriter, r *http.Request, s *fakeSandbox) {
	var req change
	if !decodeStrict(w, r, &req) {
		return
	}
	if req.Name != "" {
		s.name = req.Name
	}
	if req.TTL != nil {
		s.ttl = req.TTL
	}
	reply(w, http.StatusOK, map[string]any{"ok": true, "sandbox": s.json()})
}

func (f *fakeAPI) remove(w http.ResponseWriter, r *http.Request, s *fakeSandbox) {
	if r.Header.Get("X-Ascii-Confirm-Delete") != s.id {
		refuse(w, http.StatusConflict, "delete_confirmation_required", "Set X-Ascii-Confirm-Delete to the exact target id: "+s.id)
		return
	}
	s.vm.gone()
	f.sandboxes = slices.DeleteFunc(f.sandboxes, func(o *fakeSandbox) bool { return o == s })
	reply(w, http.StatusAccepted, map[string]any{"ok": true, "type": "sandbox.deleting", "operation": map[string]any{"status": "processing"}})
}

// stop stops a sandbox. One whose guest is off can't be saved, so its stop
// ends failed, its state archiving, unless it is forced.
func (f *fakeAPI) stop(w http.ResponseWriter, r *http.Request, s *fakeSandbox) {
	var req struct {
		Force bool `json:"force"`
		Exact bool `json:"exact"`
	}
	if !decodeStrict(w, r, &req) {
		return
	}
	switch {
	case s.state == stateArchived:
		reply(w, http.StatusOK, map[string]any{"ok": true, "status": stateArchived, "sandbox": s.json()})
		return
	case s.vm.isOff() && !req.Force:
		s.state, s.next = stateArchiving, ""
		s.stop = &stopOp{Status: "failed", Error: "Final snapshot failed; stop aborted to protect unsaved data"}
	case s.state != stateArchiving || req.Force:
		s.stop = &stopOp{Status: "pending"}
		f.move(s, stateArchiving, stateArchived)
		s.vm.disconnect()
	}
	reply(w, http.StatusAccepted, map[string]any{"ok": true, "type": "sandbox.stopping", "status": stateArchiving, "sandbox": s.json()})
}

// resume starts a stopped sandbox: on the machine it stopped on, which
// answers 200 running at once, or, cold, on a new one.
func (f *fakeAPI) resume(w http.ResponseWriter, r *http.Request, s *fakeSandbox) {
	var req struct {
		TTL   *int `json:"ttlSeconds"`
		NoEnv bool `json:"noEnv"`
	}
	if !decodeStrict(w, r, &req) {
		return
	}
	switch {
	case s.up():
		reply(w, http.StatusOK, map[string]any{"ok": true, "status": "running", "sandbox": s.json()})
		return
	case s.state != stateArchived:
		w.Header().Set("Retry-After", "5")
		refuse(w, http.StatusConflict, "sandbox_stopping", "Sandbox is still stopping.")
		return
	case f.trial && (req.TTL == nil || *req.TTL > trialTTL):
		refuse(w, http.StatusBadRequest, "trial_auto_stop_required", "A trial sandbox stops on its own.")
		return
	case f.maxRunning > 0 && f.running() >= f.maxRunning:
		refuse(w, http.StatusTooManyRequests, "limit_reached", "Too many sandboxes run.")
		return
	}
	s.ttl, s.fenceReads = req.TTL, f.settle
	if f.cold || s.vm.isOff() {
		s.vm.gone()
		s.vm = f.newVM(s.root)
		f.starts++
		f.move(s, "provisioning", "idle")
		reply(w, http.StatusAccepted, map[string]any{"ok": true, "status": "resuming", "sandbox": s.json()})
		return
	}
	s.state, s.next = "idle", ""
	reply(w, http.StatusOK, map[string]any{"ok": true, "status": "running", "sandbox": s.json()})
}

func (f *fakeAPI) recover(w http.ResponseWriter, _ *http.Request, s *fakeSandbox) {
	switch {
	case !s.up():
		refuse(w, http.StatusConflict, "sandbox_stopped", "This sandbox is stopped or stopping. Resume it instead.")
		return
	case !s.vm.isOff():
		refuse(w, http.StatusConflict, "sandbox_is_reachable", "The sandbox answers.")
		return
	}
	time.AfterFunc(50*time.Millisecond, s.vm.reboot)
	reply(w, http.StatusOK, map[string]any{"ok": true, "type": "sandbox.recovering", "status": "recovering"})
}

func (f *fakeAPI) putNetwork(w http.ResponseWriter, r *http.Request, s *fakeSandbox) {
	var req networkWrite
	if !decodeStrict(w, r, &req) || !validNetwork(w, req) {
		return
	}
	s.network, s.fenceReads = req, f.settle
	reply(w, http.StatusAccepted, map[string]any{"ok": true, "type": "network.updated"})
}

// hostPort hosts a port, from Boat's spec: the key the driver was written
// with lacks the host action, so this was never seen. A private URL has a
// token in it, the same at every call.
func (f *fakeAPI) hostPort(w http.ResponseWriter, r *http.Request, s *fakeSandbox) {
	var req struct {
		Port   uint32 `json:"port"`
		Public bool   `json:"public"`
	}
	if !decodeStrict(w, r, &req) {
		return
	}
	if f.noHost {
		refuse(w, http.StatusForbidden, "api_key_action_forbidden", "This API key cannot perform host.")
		return
	}
	s.public = req.Public
	u := f.proxy.URL + "/" + s.id
	if !req.Public {
		u += "?_token=synthetic"
	}
	reply(w, http.StatusOK, map[string]any{"ok": true, "type": "port.hosted", "success": true, "port": req.Port, "url": u, "isProtected": !req.Public})
}

// serveHosted is Boat's proxy, for a sandbox named by its path where Boat's
// is by its hostname.
func (f *fakeAPI) serveHosted(w http.ResponseWriter, r *http.Request) {
	id, _, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	f.mu.Lock()
	var h http.Handler
	open := false
	for _, s := range f.sandboxes {
		if s.id == id && s.up() {
			h, open = f.services[id], s.public
		}
	}
	f.mu.Unlock()
	switch {
	case !open && r.URL.Query().Get("_token") == "":
		http.Error(w, "forbidden", http.StatusForbidden)
	case h == nil:
		http.Error(w, "nothing serves the port", http.StatusBadGateway)
	default:
		h.ServeHTTP(w, r)
	}
}

// command runs the driver's key script in the guest with the host's own sh,
// its paths below the sandbox's directory.
func (f *fakeAPI) command(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Command        string `json:"command"`
		User           string `json:"user"`
		TimeoutSeconds int    `json:"timeoutSeconds"`
	}
	if !decodeStrict(w, r, &req) {
		return
	}
	var vm *fakeVM
	found := false
	f.with(func(_ http.ResponseWriter, _ *http.Request, s *fakeSandbox) {
		found = true
		if s.up() {
			vm = s.vm
		}
	})(w, r)
	argv := unquote(req.Command)
	switch {
	case !found:
		return
	case vm == nil:
		refuse(w, http.StatusConflict, "machine_not_running", "The machine is not running.")
		return
	case vm.isOff():
		refuse(w, http.StatusGatewayTimeout, "sandbox_unresponsive", "The sandbox does not answer.")
		return
	case req.User != "root" || len(argv) != 5 || argv[2] != installScript:
		refuse(w, http.StatusBadRequest, "invalid_request", "the fake runs the driver's key script alone")
		return
	}
	argv[2] = strings.NewReplacer("/root/", vm.root+"/root/", "/etc/", vm.root+"/etc/").Replace(argv[2])
	var out, errOut bytes.Buffer
	cmd := exec.CommandContext(r.Context(), argv[0], argv[1:]...) //nolint:gosec // G204: the driver's own script
	cmd.Stdout, cmd.Stderr = &out, &errOut
	_ = cmd.Run()
	reply(w, http.StatusOK, map[string]any{"ok": true, "exitCode": cmd.ProcessState.ExitCode(), "stdout": out.String(), "stderr": errOut.String()})
}

// unquote splits a line of words the driver quoted (quote), or wrote bare.
func unquote(line string) []string {
	var out []string
	var word strings.Builder
	in, quoted := false, false
	for i := 0; i < len(line); i++ {
		switch c := line[i]; {
		case c == '\'':
			in, quoted = !in, true
		case in:
			word.WriteByte(c)
		case c == '\\' && i+1 < len(line):
			i++
			word.WriteByte(line[i])
		case c == ' ':
			if quoted || word.Len() > 0 {
				out = append(out, word.String())
			}
			word.Reset()
			quoted = false
		default:
			word.WriteByte(c)
		}
	}
	if quoted || word.Len() > 0 {
		out = append(out, word.String())
	}
	return out
}

// newVM is a machine booting on the disk at root.
func (f *fakeAPI) newVM(root string) *fakeVM {
	_, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		f.t.Error(err)
	}
	host, err := ssh.NewSignerFromKey(private)
	if err != nil {
		f.t.Error(err)
	}
	ln, err := (&net.ListenConfig{}).Listen(f.t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		f.t.Error(err)
	}
	// Each machine has its own host key.
	dir := filepath.Join(root, "etc/ssh")
	if err := errors.Join(os.MkdirAll(dir, 0o755), //nolint:gosec // G301: a guest's directory
		os.WriteFile(filepath.Join(dir, "ssh_host_ed25519_key.pub"), append(bytes.TrimSpace(ssh.MarshalAuthorizedKey(host.PublicKey())), " root@box\n"...), 0o644)); err != nil { //nolint:gosec // G306: a public key
		f.t.Error(err)
	}
	vm := &fakeVM{f: f, root: root, host: host, ln: ln, boot: randomHex(16), conns: map[net.Conn]bool{}, procs: map[*exec.Cmd]bool{}, maxSessions: 10}
	go vm.serve()
	return vm
}

func (vm *fakeVM) isOff() bool {
	vm.mu.Lock()
	defer vm.mu.Unlock()
	return vm.off
}

// disconnect closes every connection: the machine stopped under them.
func (vm *fakeVM) disconnect() {
	vm.mu.Lock()
	defer vm.mu.Unlock()
	for c := range vm.conns {
		_ = c.Close()
	}
}

// halt ends what the machine runs, and has it off: it takes connections,
// as what forwards to it does, and drops each.
func (vm *fakeVM) halt() {
	vm.mu.Lock()
	vm.off = true
	for cmd := range vm.procs {
		killGroup(cmd)
	}
	vm.mu.Unlock()
	vm.disconnect()
}

// reboot boots the machine again, a moment after it goes down.
func (vm *fakeVM) reboot() {
	vm.halt()
	time.Sleep(30 * time.Millisecond)
	vm.mu.Lock()
	defer vm.mu.Unlock()
	vm.off, vm.boot = false, randomHex(16)
}

// gone ends the machine for good.
func (vm *fakeVM) gone() {
	_ = vm.ln.Close()
	vm.halt()
}

func (vm *fakeVM) serve() {
	for {
		conn, err := vm.ln.Accept()
		if err != nil {
			return
		}
		vm.mu.Lock()
		if vm.off {
			_ = conn.Close()
		} else {
			vm.conns[conn] = true
		}
		vm.mu.Unlock()
		go vm.session(conn)
	}
}

var expiry = regexp.MustCompile(`expiry-time="(\d{12})Z"`)

// authorized reports whether the guest's authorized_keys2 takes key now.
func (vm *fakeVM) authorized(key ssh.PublicKey) bool {
	raw, _ := os.ReadFile(filepath.Join(vm.root, "root/.ssh/authorized_keys2"))
	want := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key)))
	for line := range strings.Lines(string(raw)) {
		m := expiry.FindStringSubmatch(line)
		if m != nil && strings.Contains(line, want) && strings.HasPrefix(line, "restrict,") && m[1] > time.Now().UTC().Format("200601021504") {
			return true
		}
	}
	return false
}

// session serves one connection as the guest's sshd.
func (vm *fakeVM) session(conn net.Conn) {
	defer func() {
		_ = conn.Close()
		vm.mu.Lock()
		delete(vm.conns, conn)
		vm.mu.Unlock()
	}()
	config := &ssh.ServerConfig{PublicKeyCallback: func(c ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
		if c.User() != "root" || !vm.authorized(key) {
			return nil, errors.New("no such key")
		}
		return nil, nil
	}}
	config.AddHostKey(vm.host)
	_, chans, reqs, err := ssh.NewServerConn(conn, config)
	if err != nil {
		return
	}
	go ssh.DiscardRequests(reqs)
	var mu sync.Mutex
	open := 0
	for nc := range chans {
		mu.Lock()
		full := open >= vm.maxSessions
		if !full {
			open++
		}
		mu.Unlock()
		if full || nc.ChannelType() != "session" {
			_ = nc.Reject(ssh.ConnectionFailed, "open failed")
			continue
		}
		ch, reqs, err := nc.Accept()
		if err != nil {
			return
		}
		go func() {
			defer func() { mu.Lock(); open--; mu.Unlock() }()
			for req := range reqs {
				var m struct{ Command string }
				ok := req.Type == "exec" && ssh.Unmarshal(req.Payload, &m) == nil
				_ = req.Reply(ok, nil)
				if ok {
					vm.exec(conn, ch, m.Command)
					return
				}
			}
		}()
	}
}

// exec runs a command the driver made (command), says how it ended as soon
// as it has, as sshd does, and ends its output when nothing holds it.
func (vm *fakeVM) exec(conn net.Conn, ch ssh.Channel, line string) {
	defer ch.Close()
	vm.mu.Lock()
	vm.execs++
	boot := vm.boot
	vm.mu.Unlock()
	_, words, ok := strings.Cut(line, "'env' ")
	argv := unquote("'env' " + words)
	if !ok || len(argv) < 9 || argv[5] != "-C" || argv[7] != "--" {
		_, _ = fmt.Fprintf(ch.Stderr(), "not a command of the driver's: %s", line)
		exit(ch, 127)
		return
	}
	dir, argv := argv[6], argv[8:]
	i := slices.IndexFunc(argv, func(w string) bool { return strings.HasPrefix(w, execVar+"=") })
	if i < 0 || i+1 == len(argv) {
		_, _ = io.WriteString(ch.Stderr(), "no token, or no command")
		exit(ch, 127)
		return
	}
	env, argv := argv[:i+1], argv[i+1:]
	if code, played := vm.play(ch, boot, argv); played {
		exit(ch, code)
		return
	}
	cmd := exec.Command(argv[0], argv[1:]...) //nolint:gosec,noctx // G204: the test's own commands, ended by the machine
	cmd.Dir = guest.Resolve(vm.root, dir)
	cmd.Env = append(append(os.Environ(), guest.RootEnv+"="+vm.root), env...)
	// Its own group, which the machine's end kills.
	ownGroup(cmd)
	stdin, _ := cmd.StdinPipe()
	// Pipes of the fake's own, so a wait ends with the command and not with
	// what it left holding them.
	outR, outW, _ := os.Pipe()
	errR, errW, _ := os.Pipe()
	defer outR.Close()
	defer errR.Close()
	cmd.Stdout, cmd.Stderr = outW, errW
	err := cmd.Start()
	_, _ = outW.Close(), errW.Close()
	if err != nil {
		_, _ = fmt.Fprintf(ch.Stderr(), "env: %v", err)
		exit(ch, 127)
		return
	}
	vm.mu.Lock()
	vm.procs[cmd] = true
	vm.mu.Unlock()
	// The copy of stdin is not waited for, and reads on once the command
	// reads no more, so a writer is never held up.
	go func() {
		_, _ = io.Copy(stdin, ch)
		_ = stdin.Close()
		_, _ = io.Copy(io.Discard, ch)
	}()
	var out sync.WaitGroup
	out.Go(func() { _, _ = io.Copy(ch, outR) })
	out.Go(func() { _, _ = io.Copy(ch.Stderr(), errR) })
	_ = cmd.Wait()
	vm.mu.Lock()
	delete(vm.procs, cmd)
	vm.mu.Unlock()
	vm.f.mu.Lock()
	hold := vm.f.holdExit
	vm.f.mu.Unlock()
	if hold != nil && hold(argv) {
		_ = conn.Close()
		return
	}
	if name := endedBy(cmd); name != "" {
		_, _ = ch.SendRequest("exit-signal", false, ssh.Marshal(struct {
			Signal     string
			CoreDumped bool
			Error      string
			Lang       string
		}{name, false, "", ""}))
	} else {
		status := make([]byte, 4)
		binary.BigEndian.PutUint32(status, uint32(cmd.ProcessState.ExitCode())) //nolint:gosec // G115: an exit code
		_, _ = ch.SendRequest("exit-status", false, status)
	}
	closed := make(chan struct{})
	go func() { out.Wait(); close(closed) }()
	select {
	case <-closed:
	case <-time.After(10 * time.Second):
	}
}

func exit(ch ssh.Channel, code int) {
	status := make([]byte, 4)
	binary.BigEndian.PutUint32(status, uint32(code)) //nolint:gosec // G115: an exit code
	_, _ = ch.SendRequest("exit-status", false, status)
}

// play answers the commands that would read or change this host.
func (vm *fakeVM) play(ch ssh.Channel, boot string, argv []string) (int, bool) {
	isScript := func(text string) bool { return len(argv) >= 3 && argv[0] == "sh" && argv[2] == text }
	switch {
	case isScript(bootScript):
		_, _ = io.WriteString(ch, boot+"\n")
		return 0, true
	case isScript(infoScript):
		arch := map[string]string{"amd64": "x86_64", "arm64": "aarch64"}[runtime.GOARCH]
		_, _ = io.WriteString(ch, arch+"\nbox-node-fake\n")
		return 0, true
	case isScript(rebootScript), isScript(orderlyRebootScript):
		time.AfterFunc(20*time.Millisecond, vm.reboot)
		return 0, true
	case len(argv) == 1 && argv[0] == "sync":
		return 0, true
	case len(argv) > 2 && argv[0] == "date" && argv[2] == "-s":
		return 0, true
	}
	return copyin.Play(vm.root, argv, ch, ch, ch.Stderr())
}

// context is how long a test of the fake's may take in all.
func testContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	t.Cleanup(cancel)
	return ctx
}
