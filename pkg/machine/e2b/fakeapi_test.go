package e2b

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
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
	"testing"
	"time"

	"github.com/discobox-ai/vm/pkg/guest"
	"github.com/discobox-ai/vm/pkg/machine"
	"github.com/discobox-ai/vm/pkg/machine/copyin"
)

// The fake E2B answers as E2B was seen to (Dec 11, 2026): its API at
// api.<fakeDomain>, and each sandbox's envd at 49983-<id>.<fakeDomain>,
// both over TLS on one server every connection of the driver is dialed to.
// A sandbox's guest is a directory on this host, and its processes are the
// host's, run in it (guest.RootEnv), so the fake runs on Linux alone.
const (
	fakeDomain = "e2b.test"
	fakeKey    = "e2b_fake_key"
	fakeTeam   = "fake-team"
)

type fakeE2B struct {
	t   *testing.T
	dir string
	srv *httptest.Server

	mu        sync.Mutex
	sandboxes map[string]*fakeSandbox
	// snapshots are by alias; templates by ID.
	snapshots map[string]*fakeSnapshot
	// idempotent maps a create's key to the sandbox it made.
	idempotent map[string]string
	procs      map[string]*fakeProc
	seq        int
	// pageSize is how many a listing answers at a time.
	pageSize int
	// seen is every request the fake answered: host, path, and the
	// X-API-Key and X-Access-Token it carried.
	seen []seenRequest
	// hideNew is how many listings miss a sandbox after its create, as
	// E2B's once did; flap misses it once more right after it is first
	// listed, as E2B's also did (Dec 11, 2026).
	hideNew int
	flap    bool
}

type fakeSandbox struct {
	id, template, token string
	root                string
	state, pauseMode    string
	metadata            map[string]string
	network             *networkConfig
	started             time.Time
	hidden              int
	// flapped is whether the sandbox was missed after it was first listed.
	listed, flapped bool
	// public is whether its URLs answer without its traffic token: the
	// fake's team defaults to false, as the team it was checked on did.
	public bool
}

type fakeSnapshot struct {
	id, alias, root string
}

func newFakeE2B(t *testing.T) *fakeE2B {
	t.Helper()
	f := &fakeE2B{t: t, dir: t.TempDir(), sandboxes: map[string]*fakeSandbox{}, snapshots: map[string]*fakeSnapshot{},
		idempotent: map[string]string{}, procs: map[string]*fakeProc{}, pageSize: 2}
	api := http.NewServeMux()
	api.HandleFunc("POST /v2/sandboxes", f.create)
	api.HandleFunc("GET /v2/sandboxes", f.list)
	api.HandleFunc("GET /sandboxes/{id}", f.get)
	api.HandleFunc("DELETE /sandboxes/{id}", f.kill)
	api.HandleFunc("POST /sandboxes/{id}/pause", f.pause)
	api.HandleFunc("POST /v2/sandboxes/{id}/connect", f.connect)
	api.HandleFunc("POST /sandboxes/{id}/timeout", f.timeout)
	api.HandleFunc("PUT /sandboxes/{id}/network", f.network)
	api.HandleFunc("POST /sandboxes/{id}/snapshots", f.snapshot)
	api.HandleFunc("GET /snapshots", f.listSnapshots)
	api.HandleFunc("DELETE /templates/{alias}", f.deleteTemplate)
	envd := http.NewServeMux()
	envd.HandleFunc("POST /process.Process/Start", f.start)
	envd.HandleFunc("POST /process.Process/SendInput", f.sendInput)
	envd.HandleFunc("POST /process.Process/CloseStdin", f.closeStdin)
	envd.HandleFunc("POST /process.Process/SendSignal", f.sendSignal)
	f.srv = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, _, _ := net.SplitHostPort(r.Host)
		if host == "" {
			host = r.Host
		}
		f.mu.Lock()
		f.seen = append(f.seen, seenRequest{host, r.URL.Path, r.Header.Get("X-API-Key"), r.Header.Get("X-Access-Token")})
		f.mu.Unlock()
		switch {
		case host == "api."+fakeDomain:
			if r.Header.Get("X-API-Key") != fakeKey {
				fail(w, http.StatusUnauthorized, "Invalid API key")
				return
			}
			api.ServeHTTP(w, r)
		case strings.HasPrefix(host, fmt.Sprintf("%d-", envdPort)) && strings.HasSuffix(host, "."+fakeDomain):
			id := strings.TrimSuffix(strings.TrimPrefix(host, fmt.Sprintf("%d-", envdPort)), "."+fakeDomain)
			f.mu.Lock()
			s := f.sandboxes[id]
			f.mu.Unlock()
			switch {
			case s == nil || s.state != stateRunning:
				// E2B's gateway answers a paused sandbox's envd so.
				fail(w, http.StatusBadGateway, "The sandbox was not found")
			case r.Header.Get("X-Access-Token") != s.token:
				fail(w, http.StatusUnauthorized, "invalid access token")
			default:
				envd.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), sandboxKey{}, id)))
			}
		case strings.HasSuffix(host, "."+fakeDomain):
			// Another port of a sandbox: E2B's edge refuses a request
			// without the traffic token unless the sandbox is public, and
			// answers 502 where nothing listens, as nothing does behind
			// the fake.
			_, rest, _ := strings.Cut(strings.TrimSuffix(host, "."+fakeDomain), "-")
			f.mu.Lock()
			s := f.sandboxes[rest]
			public := s != nil && s.public
			f.mu.Unlock()
			if !public {
				fail(w, http.StatusForbidden, "Sandbox is secured with traffic access token. Token header 'e2b-traffic-access-token' is missing")
				return
			}
			http.Error(w, "The sandbox is running but port is not open", http.StatusBadGateway)
		default:
			http.Error(w, "no such host", http.StatusNotFound)
		}
	}))
	f.srv.TLS = &tls.Config{Certificates: []tls.Certificate{fakeCert(t)}, MinVersion: tls.VersionTLS12}
	f.srv.StartTLS()
	t.Cleanup(f.close)
	return f
}

type sandboxKey struct{}

type seenRequest struct{ host, path, key, token string }

// fakeCert is a self-signed certificate for the fake's every host.
func fakeCert(t *testing.T) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "fake e2b"},
		DNSNames:  []string{"api." + fakeDomain, "*." + fakeDomain},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IsCA: true, BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

func (f *fakeE2B) close() {
	f.mu.Lock()
	procs := slices.Collect(func(yield func(*fakeProc) bool) {
		for _, p := range f.procs {
			if !yield(p) {
				return
			}
		}
	})
	f.mu.Unlock()
	for _, p := range procs {
		p.kill()
	}
	f.srv.Close()
}

// driver is a driver of pool that calls the fake: every connection it
// makes is dialed to the fake's server, which it trusts.
func (f *fakeE2B) driver(t *testing.T, pool string) *Driver {
	t.Helper()
	roots := f.roots(t)
	addr := f.srv.Listener.Addr().String()
	dial := func(ctx context.Context, network, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, network, addr)
	}
	config := json.RawMessage(`{"baseUrl":"https://api.` + fakeDomain + `","domain":"` + fakeDomain + `"}`)
	d, err := New(machine.Config{Pool: pool, DriverConfig: config, Dial: dial, RootCAs: roots,
		Keys: machine.StaticKey(machine.Key{Secret: fakeKey})})
	if err != nil {
		t.Fatal(err)
	}
	d.poll = 10 * time.Millisecond
	return d
}

// roots trusts the fake's certificate alone.
func (f *fakeE2B) roots(t *testing.T) *x509.CertPool {
	t.Helper()
	leaf, err := x509.ParseCertificate(f.srv.TLS.Certificates[0].Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(leaf)
	return roots
}

func reply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if v != nil {
		_ = json.NewEncoder(w).Encode(v) //nolint:errchkjson // the fake's own answers, which encode
	}
}

func fail(w http.ResponseWriter, status int, msg string) {
	reply(w, status, map[string]any{"code": status, "message": msg})
}

func randomID() string {
	b := make([]byte, 10)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func (s *fakeSandbox) view(detail bool) map[string]any {
	v := map[string]any{
		"sandboxID": s.id, "templateID": s.template, "clientID": "fake", "state": s.state,
		"cpuCount": 2, "memoryMB": 512, "diskSizeMB": 1024, "startedAt": s.started, "envdVersion": "0.12.1",
		"metadata": s.metadata,
	}
	if s.pauseMode != "" {
		v["pauseMode"] = s.pauseMode
	}
	if detail {
		v["envdAccessToken"] = s.token
		v["lifecycle"] = map[string]any{"autoResume": false, "onTimeout": "pause"}
		n := map[string]any{"allowPublicTraffic": s.public}
		if s.network != nil {
			n["allowOut"], n["denyOut"] = s.network.AllowOut, s.network.DenyOut
		}
		v["network"] = n
	}
	return v
}

// sandbox is the request's sandbox, or nil after a 404, f.mu held.
func (f *fakeE2B) sandbox(w http.ResponseWriter, r *http.Request) *fakeSandbox {
	s := f.sandboxes[r.PathValue("id")]
	if s == nil {
		fail(w, http.StatusNotFound, fmt.Sprintf("Sandbox %q doesn't exist or you don't have access to it", r.PathValue("id")))
	}
	return s
}

func (f *fakeE2B) create(w http.ResponseWriter, r *http.Request) {
	var body newSandbox
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		fail(w, http.StatusBadRequest, err.Error())
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if key := r.Header.Get("Idempotency-Key"); key != "" {
		if id, ok := f.idempotent[key]; ok {
			if s := f.sandboxes[id]; s != nil {
				reply(w, http.StatusCreated, s.view(true))
				return
			}
		}
	}
	root := filepath.Join(f.dir, randomID())
	if err := os.MkdirAll(root, 0o755); err != nil {
		fail(w, http.StatusInternalServerError, err.Error())
		return
	}
	template := body.TemplateID
	if snap := f.snapshotByID(body.TemplateID); snap != nil {
		if err := os.CopyFS(root, os.DirFS(snap.root)); err != nil {
			fail(w, http.StatusInternalServerError, err.Error())
			return
		}
		template = snap.id
	} else if body.TemplateID != defaultTemplate {
		fail(w, http.StatusBadRequest, fmt.Sprintf("template %q not found", body.TemplateID))
		return
	}
	s := &fakeSandbox{id: randomID(), template: template, token: randomID(), root: root, state: stateRunning,
		metadata: body.Metadata, network: body.Network, started: time.Now(), hidden: f.hideNew}
	if n := body.Network; n != nil {
		s.public = n.AllowPublicTraffic != nil && *n.AllowPublicTraffic
		if len(n.AllowOut) == 0 && len(n.DenyOut) == 0 {
			s.network = nil
		}
	}
	f.sandboxes[s.id] = s
	if key := r.Header.Get("Idempotency-Key"); key != "" {
		f.idempotent[key] = s.id
	}
	reply(w, http.StatusCreated, s.view(true))
}

// snapshotByID is the snapshot a template ID or full name names, f.mu
// held.
func (f *fakeE2B) snapshotByID(id string) *fakeSnapshot {
	for _, s := range f.snapshots {
		if s.id == id {
			return s
		}
	}
	return nil
}

func (f *fakeE2B) list(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if len(q["state"]) > 1 {
		fail(w, http.StatusBadRequest, "validation error: Invalid format for parameter state: parameter 'state' is not exploded, but is specified multiple times")
		return
	}
	states := strings.Split(q.Get("state"), ",")
	want, err := url.ParseQuery(q.Get("metadata"))
	if err != nil {
		fail(w, http.StatusBadRequest, err.Error())
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	var all []*fakeSandbox
	for _, s := range f.sandboxes {
		if s.hidden > 0 {
			s.hidden--
			continue
		}
		if f.flap && s.listed && !s.flapped {
			s.flapped = true
			continue
		}
		s.listed = true
		if q.Get("state") != "" && !slices.Contains(states, s.state) {
			continue
		}
		match := true
		for k := range want {
			if s.metadata[k] != want.Get(k) {
				match = false
			}
		}
		if match {
			all = append(all, s)
		}
	}
	slices.SortFunc(all, func(a, b *fakeSandbox) int { return strings.Compare(a.id, b.id) })
	start := 0
	if next := q.Get("nextToken"); next != "" {
		start = slices.IndexFunc(all, func(s *fakeSandbox) bool { return s.id > next })
		if start < 0 {
			start = len(all)
		}
	}
	end := min(start+f.pageSize, len(all))
	if end < len(all) {
		w.Header().Set("X-Next-Token", all[end-1].id)
	}
	page := []map[string]any{}
	for _, s := range all[start:end] {
		page = append(page, s.view(false))
	}
	reply(w, http.StatusOK, page)
}

func (f *fakeE2B) get(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if s := f.sandbox(w, r); s != nil {
		reply(w, http.StatusOK, s.view(true))
	}
}

func (f *fakeE2B) kill(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	s := f.sandbox(w, r)
	if s == nil {
		f.mu.Unlock()
		return
	}
	delete(f.sandboxes, s.id)
	f.mu.Unlock()
	f.stopProcs(s.id)
	_ = os.RemoveAll(s.root)
	w.WriteHeader(http.StatusNoContent)
}

// stopProcs kills a sandbox's processes, as a stop or a delete of it does.
func (f *fakeE2B) stopProcs(id string) {
	f.mu.Lock()
	var procs []*fakeProc
	for _, p := range f.procs {
		if p.sandbox == id {
			procs = append(procs, p)
		}
	}
	f.mu.Unlock()
	for _, p := range procs {
		p.kill()
	}
}

func (f *fakeE2B) pause(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Memory *bool `json:"memory"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	f.mu.Lock()
	s := f.sandbox(w, r)
	switch {
	case s == nil:
		f.mu.Unlock()
		return
	case s.state != stateRunning:
		f.mu.Unlock()
		fail(w, http.StatusConflict, "sandbox is already paused")
		return
	}
	s.state = statePaused
	s.pauseMode = pauseFull
	memory := body.Memory == nil || *body.Memory
	if !memory {
		s.pauseMode = pauseFilesystem
	}
	f.mu.Unlock()
	if !memory {
		// Its disk alone is kept: what runs in it is gone.
		f.stopProcs(s.id)
	}
	w.WriteHeader(http.StatusNoContent)
}

func (f *fakeE2B) connect(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s := f.sandbox(w, r)
	if s == nil {
		return
	}
	if s.state != stateRunning {
		s.state, s.pauseMode, s.started = stateRunning, "", time.Now()
		reply(w, http.StatusCreated, s.view(true))
		return
	}
	reply(w, http.StatusOK, s.view(true))
}

func (f *fakeE2B) timeout(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if s := f.sandbox(w, r); s != nil {
		w.WriteHeader(http.StatusNoContent)
	}
}

func (f *fakeE2B) network(w http.ResponseWriter, r *http.Request) {
	var n networkConfig
	if err := json.NewDecoder(r.Body).Decode(&n); err != nil {
		fail(w, http.StatusBadRequest, err.Error())
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	s := f.sandbox(w, r)
	switch {
	case s == nil:
		return
	case s.state != stateRunning:
		fail(w, http.StatusConflict, "sandbox is not running")
		return
	}
	s.network = &n
	if n.AllowPublicTraffic != nil {
		s.public = *n.AllowPublicTraffic
	}
	if len(n.AllowOut) == 0 && len(n.DenyOut) == 0 {
		s.network = nil
	}
	w.WriteHeader(http.StatusNoContent)
}

func (f *fakeE2B) snapshot(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name string `json:"name"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	f.mu.Lock()
	defer f.mu.Unlock()
	s := f.sandboxes[r.PathValue("id")]
	if s == nil || s.state != stateRunning {
		// E2B answers a paused sandbox's snapshot so.
		fail(w, http.StatusNotFound, fmt.Sprintf("Sandbox %q doesn't exist or you don't have access to it", r.PathValue("id")))
		return
	}
	alias := body.Name
	if alias == "" {
		alias = randomID()
	}
	root := filepath.Join(f.dir, "snap-"+randomID())
	if err := os.CopyFS(root, os.DirFS(s.root)); err != nil {
		fail(w, http.StatusInternalServerError, err.Error())
		return
	}
	snap := &fakeSnapshot{id: fakeTeam + "/" + alias + ":default", alias: alias, root: root}
	f.snapshots[alias] = snap
	reply(w, http.StatusCreated, map[string]any{"snapshotID": snap.id, "names": []string{fakeTeam + "/" + alias}})
}

func (f *fakeE2B) listSnapshots(w http.ResponseWriter, r *http.Request) {
	name := r.URL.Query().Get("name")
	f.mu.Lock()
	defer f.mu.Unlock()
	var all []*fakeSnapshot
	for _, s := range f.snapshots {
		if name == "" || s.alias == name || s.id == name {
			all = append(all, s)
		}
	}
	slices.SortFunc(all, func(a, b *fakeSnapshot) int { return strings.Compare(a.alias, b.alias) })
	start := 0
	if next := r.URL.Query().Get("nextToken"); next != "" {
		start = slices.IndexFunc(all, func(s *fakeSnapshot) bool { return s.alias > next })
		if start < 0 {
			start = len(all)
		}
	}
	end := min(start+f.pageSize, len(all))
	if end < len(all) {
		w.Header().Set("X-Next-Token", all[end-1].alias)
	}
	page := []map[string]any{}
	for _, s := range all[start:end] {
		page = append(page, map[string]any{"snapshotID": s.id, "names": []string{fakeTeam + "/" + s.alias}})
	}
	reply(w, http.StatusOK, page)
}

func (f *fakeE2B) deleteTemplate(w http.ResponseWriter, r *http.Request) {
	alias := r.PathValue("alias")
	f.mu.Lock()
	defer f.mu.Unlock()
	snap := f.snapshots[alias]
	if snap == nil {
		fail(w, http.StatusNotFound, "template not found")
		return
	}
	for _, s := range f.sandboxes {
		if s.template == snap.id && s.state == stateRunning {
			fail(w, http.StatusBadRequest, fmt.Sprintf("cannot delete template '%s' because there are running sandboxes using it", alias))
			return
		}
	}
	delete(f.snapshots, alias)
	_ = os.RemoveAll(snap.root)
	w.WriteHeader(http.StatusNoContent)
}

// leftovers is every sandbox and snapshot the fake still holds.
func (f *fakeE2B) leftovers() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var left []string
	for _, s := range f.sandboxes {
		left = append(left, "sandbox "+s.id+" of "+s.metadata[labelInstance])
	}
	for _, s := range f.snapshots {
		left = append(left, "snapshot "+s.alias)
	}
	return left
}

// fakeProc is a process of a sandbox's envd.
type fakeProc struct {
	pid     uint32
	sandbox string
	stdin   *io.PipeWriter
	cancel  context.CancelFunc
	done    chan struct{}
}

func (p *fakeProc) kill() {
	p.cancel()
	_ = p.stdin.Close()
	<-p.done
}

// frame writes one Connect stream message.
func frame(w io.Writer, flags byte, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	hdr := make([]byte, 5)
	hdr[0] = flags
	binary.BigEndian.PutUint32(hdr[1:], uint32(len(raw))) //nolint:gosec // G115: the fake's own small messages
	_, err = w.Write(append(hdr, raw...))
	return err
}

// streamWriter sends what a process writes as data events.
type streamWriter struct {
	mu     *sync.Mutex
	w      http.ResponseWriter
	stdout bool
}

func (s streamWriter) Write(b []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	data := map[string]any{"stderr": b}
	if s.stdout {
		data = map[string]any{"stdout": b}
	}
	if err := frame(s.w, 0, map[string]any{"event": map[string]any{"data": data}}); err != nil {
		return 0, err
	}
	s.w.(http.Flusher).Flush()
	return len(b), nil
}

func (f *fakeE2B) start(w http.ResponseWriter, r *http.Request) {
	id := r.Context().Value(sandboxKey{}).(string)
	var hdr [5]byte
	if _, err := io.ReadFull(r.Body, hdr[:]); err != nil {
		fail(w, http.StatusBadRequest, err.Error())
		return
	}
	raw := make([]byte, binary.BigEndian.Uint32(hdr[1:]))
	if _, err := io.ReadFull(r.Body, raw); err != nil {
		fail(w, http.StatusBadRequest, err.Error())
		return
	}
	var req struct {
		Process struct {
			Cmd  string            `json:"cmd"`
			Args []string          `json:"args"`
			Envs map[string]string `json:"envs"`
			Cwd  string            `json:"cwd"`
		} `json:"process"`
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		fail(w, http.StatusBadRequest, err.Error())
		return
	}
	f.mu.Lock()
	s := f.sandboxes[id]
	f.seq++
	ctx, cancel := context.WithCancel(context.Background())
	stdinR, stdinW := io.Pipe()
	p := &fakeProc{pid: uint32(f.seq), sandbox: id, stdin: stdinW, cancel: cancel, done: make(chan struct{})} //nolint:gosec // G115: a test's few processes
	f.procs[procKey(id, p.pid)] = p
	root := s.root
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		delete(f.procs, procKey(id, p.pid))
		f.mu.Unlock()
		close(p.done)
	}()
	w.Header().Set("Content-Type", "application/connect+json")
	w.WriteHeader(http.StatusOK)
	var mu sync.Mutex
	mu.Lock()
	_ = frame(w, 0, map[string]any{"event": map[string]any{"start": map[string]any{"pid": p.pid}}})
	w.(http.Flusher).Flush()
	mu.Unlock()
	argv := append([]string{req.Process.Cmd}, req.Process.Args...)
	code, err := f.run(ctx, root, argv, req.Process.Cwd, req.Process.Envs, stdinR, streamWriter{&mu, w, true}, streamWriter{&mu, w, false})
	_ = stdinR.Close()
	cancel()
	end := map[string]any{"exited": true, "status": "exit status " + strconv.Itoa(code)}
	switch {
	case ctx.Err() != nil && err == nil && code < 0:
		end = map[string]any{"exitCode": -1, "status": "signal: killed", "error": "signal: killed"}
	case err != nil:
		end = map[string]any{"exitCode": 127, "exited": true, "status": "exit status 127", "error": err.Error()}
	case code != 0:
		end["exitCode"] = code
	}
	mu.Lock()
	_ = frame(w, 0, map[string]any{"event": map[string]any{"end": end}})
	_ = frame(w, 2, map[string]any{})
	mu.Unlock()
}

func procKey(sandbox string, pid uint32) string { return fmt.Sprintf("%s/%d", sandbox, pid) }

// run plays a process in a sandbox's root and returns its exit code, -1
// for one killed. systemd is E2B's PID 1, so it answers running.
func (f *fakeE2B) run(ctx context.Context, root string, argv []string, dir string, env map[string]string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	arg := func() string { return guest.Resolve(root, argv[len(argv)-1]) }
	switch {
	case len(argv) == 2 && argv[0] == "systemctl" && argv[1] == "is-system-running":
		_, _ = io.WriteString(stdout, "running\n")
		return 0, nil
	case len(argv) == 1 && argv[0] == "sync":
		return 0, nil
	case len(argv) == 3 && argv[0] == "/bin/sh" && argv[1] == "-c" && argv[2] == "uname -m; hostname":
		arch := map[string]string{"amd64": "x86_64", "arm64": "aarch64"}[runtime.GOARCH]
		_, _ = io.WriteString(stdout, arch+"\ne2b.local\n")
		return 0, nil
	case isScript(argv, machine.CopyInScript):
		if err := copyin.Unpack(stdin, arg()); err != nil {
			_, _ = io.WriteString(stderr, err.Error())
			return 2, nil
		}
		return 0, nil
	case isScript(argv, machine.CopyOutScript):
		return copyin.Out(arg(), stdin, stdout, stderr), nil
	}
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...) //nolint:gosec // G204: the test's own commands
	cmd.Dir = guest.Resolve(root, dir)
	cmd.Env = append(os.Environ(), guest.RootEnv+"="+root)
	for k, v := range env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	cmd.WaitDelay = 5 * time.Second
	err := runWithStdin(cmd, stdin)
	if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
		code := exitErr.ExitCode()
		if ctx.Err() != nil {
			// Killed by SendSignal: envd reports no exit code.
			code = -1
		}
		return code, nil
	}
	return 0, err
}

func isScript(argv []string, text string) bool {
	return len(argv) >= 3 && argv[0] == "sh" && argv[1] == "-c" && argv[2] == text
}

// runWithStdin runs cmd with stdin as its input, copied by a goroutine of
// the fake's own, which Wait does not wait for: Run would wait for exec's
// copy of stdin, so a command that exits with its stdin open would never
// be reported (vm#327).
func runWithStdin(cmd *exec.Cmd, stdin io.Reader) error {
	in, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() {
		_, _ = io.Copy(in, stdin)
		_ = in.Close()
		_, _ = io.Copy(io.Discard, stdin)
	}()
	return cmd.Wait()
}

func (f *fakeE2B) proc(w http.ResponseWriter, r *http.Request) (*fakeProc, map[string]json.RawMessage) {
	var body map[string]json.RawMessage
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		fail(w, http.StatusBadRequest, err.Error())
		return nil, nil
	}
	var sel struct {
		PID uint32 `json:"pid"`
	}
	_ = json.Unmarshal(body["process"], &sel)
	id := r.Context().Value(sandboxKey{}).(string)
	f.mu.Lock()
	p := f.procs[procKey(id, sel.PID)]
	f.mu.Unlock()
	if p == nil {
		reply(w, http.StatusNotFound, map[string]string{"code": "not_found", "message": fmt.Sprintf("process with pid %d not found", sel.PID)})
		return nil, nil
	}
	return p, body
}

func (f *fakeE2B) sendInput(w http.ResponseWriter, r *http.Request) {
	p, body := f.proc(w, r)
	if p == nil {
		return
	}
	var in struct {
		Stdin []byte `json:"stdin"`
	}
	_ = json.Unmarshal(body["input"], &in)
	if _, err := p.stdin.Write(in.Stdin); err != nil {
		reply(w, http.StatusBadRequest, map[string]string{"code": "failed_precondition", "message": err.Error()})
		return
	}
	reply(w, http.StatusOK, map[string]any{})
}

func (f *fakeE2B) closeStdin(w http.ResponseWriter, r *http.Request) {
	if p, _ := f.proc(w, r); p != nil {
		_ = p.stdin.Close()
		reply(w, http.StatusOK, map[string]any{})
	}
}

func (f *fakeE2B) sendSignal(w http.ResponseWriter, r *http.Request) {
	if p, _ := f.proc(w, r); p != nil {
		p.cancel()
		_ = p.stdin.Close()
		reply(w, http.StatusOK, map[string]any{})
	}
}
