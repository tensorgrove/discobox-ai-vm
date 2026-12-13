package vercel

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/discobox-ai/vm/internal/fsutil"
	"github.com/discobox-ai/vm/pkg/guest"
	"github.com/discobox-ai/vm/pkg/machine"
	"github.com/discobox-ai/vm/pkg/machine/copyin"
)

// What the fake's account is called with.
const (
	fakeKey     = "vcp_fake"
	fakeTeam    = "team_fake"
	fakeProject = "prj_fake"
)

// fakeDefaultImage is what Vercel runs when a create names no image, and
// fakeNoSystemd images the fake has no systemd in and no apt-get to install
// it with.
const fakeDefaultImage = "vercel/sandbox/universal"

var fakeNoSystemd = []string{"alpine"}

// fakeAPI is Vercel's sandbox API with no cloud behind it, as the driver
// calls it, and as it answered on Dec 13, 2026. A sandbox's disk is a
// directory, which a stop copies into its snapshot and a start copies out of
// it. A command runs on this host, in the sandbox's directory, and the
// driver's own scripts are played instead.
type fakeAPI struct {
	dir string
	srv *httptest.Server

	mu        sync.Mutex
	sandboxes map[string]*fakeSandbox
	snapshots map[string]*fakeSnapshot
	sessions  map[string]*fakeSession
	seq       int
	lastMS    int64
	requests  []fakeRequest

	// pageSize is the most sandboxes a page lists, whatever is asked.
	pageSize int
	// listLag is how many listings after a create do not show it, and
	// missOnce how many listings leave the first sandbox out.
	listLag, missOnce int
	// pendingReads is how many reads of a session just started say pending,
	// and stoppingReads how many of one just stopped say stopping.
	pendingReads, stoppingReads int
	// cutEvery cuts the stream of every cutEvery-th command, at its first
	// output or after cutAfter, as Vercel cuts one that lasts. The command
	// runs on. cutLogs cuts each command's logs once too.
	cutEvery int
	cutAfter time.Duration
	cutLogs  bool
	// slowStdin answers the first write to each command a 504, as Vercel
	// does after 30 s of a command that does not read, and takes the next.
	slowStdin bool
	// fail answers a request in the API's place where it returns true. It
	// is called without mu held, before the request is done; failAfter once
	// it is. Set them with failing.
	fail, failAfter fakeHook
	// silent is asked of each request once it is done: one it picks gets no
	// answer, as one of Vercel's did not.
	silent func(*http.Request) bool
}

// fakeHook answers a request in the API's place, or returns false.
type fakeHook = func(http.ResponseWriter, *http.Request) bool

// failing sets what fails requests before they are done, and once they are.
func (f *fakeAPI) failing(before, after fakeHook) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fail, f.failAfter = before, after
}

type fakeRequest struct{ host, method, path, auth string }

type fakeSandbox struct {
	name       string
	tags       map[string]string
	region     string
	image      string
	vcpus      int
	memory     uint64
	timeout    int64
	expiration int64
	keep       int
	network    networkPolicy
	ports      []uint32
	routes     []route
	createdMS  int64
	current    *fakeSession
	snapshot   string
	// listedIn is the listings left that do not show the sandbox.
	listedIn int
}

type fakeSnapshot struct {
	id, root, region string
	deleted          bool
}

type fakeSession struct {
	id, sandbox, status string
	network             networkPolicy
	root                string
	// lag is how many reads still say pending or stopping.
	lag   int
	next  string
	procs []*fakeProc
	// systemd is the fake's systemd, and systemdRuns how often it was
	// started.
	systemd     bool
	systemdRuns int
}

// fakeProc is a command the fake runs.
type fakeProc struct {
	id      string
	session *fakeSession
	body    command

	mu     sync.Mutex
	cond   *sync.Cond
	frames [][]byte
	// taken is how much stdin it was given.
	taken    int64
	stdin    *io.PipeWriter
	slow     bool
	cancel   context.CancelFunc
	done     bool
	code     int
	waited   bool
	logsWere bool
}

func newFakeAPI(t *testing.T) *fakeAPI {
	t.Helper()
	f := &fakeAPI{dir: t.TempDir(), sandboxes: map[string]*fakeSandbox{}, snapshots: map[string]*fakeSnapshot{}, sessions: map[string]*fakeSession{}, pageSize: 2}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v4/sandboxes", f.createSandbox)
	mux.HandleFunc("GET /v2/sandboxes", f.listSandboxes)
	mux.HandleFunc("GET /v2/sandboxes/{name}", f.getSandbox)
	mux.HandleFunc("PATCH /v2/sandboxes/{name}", f.patchSandbox)
	mux.HandleFunc("DELETE /v2/sandboxes/{name}", f.deleteSandbox)
	mux.HandleFunc("GET /v2/sandboxes/sessions/{sid}", f.getSession)
	mux.HandleFunc("POST /v2/sandboxes/sessions/{sid}/stop", f.stopSession)
	mux.HandleFunc("POST /v2/sandboxes/sessions/{sid}/network-policy", f.setNetwork)
	mux.HandleFunc("POST /v2/sandboxes/sessions/{sid}/cmd", f.startCommand)
	mux.HandleFunc("GET /v2/sandboxes/sessions/{sid}/cmd/{cid}", f.getCommand)
	mux.HandleFunc("GET /v2/sandboxes/sessions/{sid}/cmd/{cid}/logs", f.commandLogs)
	mux.HandleFunc("POST /v2/sandboxes/sessions/{sid}/cmd/{cid}/stdin", f.commandStdin)
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.requests = append(f.requests, fakeRequest{host: r.Host, method: r.Method, path: r.URL.Path, auth: r.Header.Get("Authorization")})
		before, after, silent := f.fail, f.failAfter, f.silent
		f.mu.Unlock()
		project := r.URL.Query().Get("projectId") + r.URL.Query().Get("project")
		switch {
		case r.Header.Get("Authorization") != "Bearer "+fakeKey:
			fail(w, http.StatusForbidden, "forbidden", "The request is missing an authentication token")
			return
		case r.URL.Query().Get("teamId") != fakeTeam, project != "" && project != fakeProject:
			fail(w, http.StatusForbidden, "forbidden", "Not authorized")
			return
		case (r.Method == http.MethodPost || r.Method == http.MethodPatch) && r.Header.Get("Content-Type") != "application/json":
			reply(w, http.StatusUnsupportedMediaType, map[string]any{"error": map[string]string{"message": "Unsupported Media Type"}})
			return
		}
		if before != nil && before(w, r) {
			return
		}
		if silent != nil && silent(r) {
			mux.ServeHTTP(httptest.NewRecorder(), r)
			<-r.Context().Done()
			return
		}
		if after != nil {
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, r)
			if after(w, r) {
				return
			}
			maps.Copy(w.Header(), rec.Header())
			w.WriteHeader(rec.Code)
			_, _ = w.Write(rec.Body.Bytes())
			return
		}
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(func() {
		f.mu.Lock()
		for _, s := range f.sessions {
			s.kill()
		}
		f.mu.Unlock()
		f.srv.CloseClientConnections()
		f.srv.Close()
	})
	return f
}

// config is a configuration that calls the fake.
func (f *fakeAPI) config(region string) json.RawMessage {
	return json.RawMessage(`{"region":"` + region + `","teamId":"` + fakeTeam + `","projectId":"` + fakeProject + `","baseUrl":"` + f.srv.URL + `"}`)
}

// driver is a vercel driver of pool whose fresh VMs run base, calling the
// fake.
func (f *fakeAPI) driver(t *testing.T, pool, base string) *Driver {
	t.Helper()
	return f.regionDriver(t, "iad1", pool, base)
}

func (f *fakeAPI) regionDriver(t *testing.T, region, pool, base string) *Driver {
	t.Helper()
	d, err := New(machine.Config{Pool: pool, Base: base, DriverConfig: f.config(region), Keys: machine.StaticKey(machine.Key{Secret: fakeKey})})
	if err != nil {
		t.Fatal(err)
	}
	d.poll = 5 * time.Millisecond
	return d
}

// quick shortens the driver's waits for a test.
func quick(t *testing.T) {
	t.Helper()
	pause, search := retryPause, createSearch
	retryPause, createSearch = 5*time.Millisecond, 100*time.Millisecond
	t.Cleanup(func() { retryPause, createSearch = pause, search })
}

func reply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v) //nolint:errchkjson // the fake's own answers, which encode
}

func fail(w http.ResponseWriter, status int, code, msg string) {
	reply(w, status, map[string]any{"error": map[string]string{"code": code, "message": msg}})
}

// body decodes a request's body, refusing a field the fake does not know,
// as Vercel refuses a body that is not its schema's.
func body(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		fail(w, http.StatusBadRequest, "bad_request", "Invalid request: "+err.Error())
		return false
	}
	return true
}

// id is a new ID, mu held.
func (f *fakeAPI) id(prefix string) string {
	f.seq++
	return prefix + strconv.Itoa(f.seq) + fsutil.RandomHex(4)
}

// now is the time in milliseconds, past the last one given, mu held.
func (f *fakeAPI) now() int64 {
	f.lastMS = max(time.Now().UnixMilli(), f.lastMS+1)
	return f.lastMS
}

func (f *fakeAPI) newRoot(from string) (string, error) {
	root, err := os.MkdirTemp(f.dir, "root")
	if err == nil && from != "" {
		err = os.CopyFS(root, os.DirFS(from))
	}
	return root, err
}

// kill ends every command of the session, and its systemd.
func (s *fakeSession) kill() {
	for _, p := range s.procs {
		p.kill()
	}
	s.systemd = false
}

func (p *fakeProc) kill() {
	p.cancel()
	_ = p.stdin.CloseWithError(errors.New("killed"))
}

// checkPolicy refuses a firewall as Vercel does: a range written with no
// prefix, or with host bits.
func checkPolicy(w http.ResponseWriter, p networkPolicy) bool {
	if !slices.Contains([]string{modeAllowAll, modeDenyAll, modeCustom}, p.Mode) {
		fail(w, http.StatusBadRequest, "bad_request", "Invalid request: `mode`")
		return false
	}
	for _, c := range p.AllowedCIDRs {
		if !strings.Contains(c, "/") || checkFence(&machine.Egress{Allow: []string{c}}) != nil {
			fail(w, http.StatusBadRequest, "bad_request", `Invalid CIDR "`+c+`".`)
			return false
		}
	}
	return true
}

func (f *fakeAPI) createSandbox(w http.ResponseWriter, r *http.Request) {
	var req createSandbox
	if !body(w, r, &req) {
		return
	}
	res := resources{VCPUs: 2, MemoryMiB: 4096}
	if req.Resources != nil {
		res = *req.Resources
	}
	bad := func(msg string) { fail(w, http.StatusBadRequest, "bad_request", msg) }
	switch {
	case req.ProjectID != fakeProject:
		fail(w, http.StatusForbidden, "forbidden", "Not authorized")
		return
	case len(req.Name) > maxSandboxName || len(req.Tags) > 5 || !req.Persistent:
		bad("Invalid request")
		return
	case !slices.Contains(regions, req.Region):
		bad("Invalid request: `region` should be equal to one of the allowed values")
		return
	case res.MemoryMiB != uint64(res.VCPUs)*2048: //nolint:gosec // G115: a test's small count
		bad("`resources.memory` should equal `resources.vcpus` * 2048")
		return
	case res.VCPUs > 4:
		bad("`resources.vcpus` should be <= 4")
		return
	case req.TimeoutMS > (45 * time.Minute).Milliseconds():
		bad("`timeout` restricted to <= 45m on Hobby plans.")
		return
	case req.Image == "nosuch":
		fail(w, http.StatusNotFound, "not_found", "Image not found.")
		return
	case !checkPolicy(w, req.Network):
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.sandboxes[req.Name] != nil {
		bad("A sandbox with the name '" + req.Name + "' already exists for this project.")
		return
	}
	image, from := req.Image, ""
	if image == "" {
		image = fakeDefaultImage
	}
	if req.Source != nil {
		snap := f.snapshots[req.Source.SnapshotID]
		switch {
		case snap == nil || snap.deleted || req.Source.Type != "snapshot":
			fail(w, http.StatusNotFound, "not_found", "Snapshot not found.")
			return
		case snap.region != req.Region:
			fail(w, http.StatusBadRequest, "snapshot_region_mismatch", "The snapshot is available in `"+snap.region+"`.")
			return
		}
		from = snap.root
	}
	root, err := f.newRoot(from)
	if err != nil {
		fail(w, http.StatusInternalServerError, "internal_server_error", err.Error())
		return
	}
	s := &fakeSandbox{
		name: req.Name, tags: req.Tags, region: req.Region, image: image, vcpus: res.VCPUs, memory: res.MemoryMiB, timeout: req.TimeoutMS,
		expiration: req.SnapshotExpirationMS, keep: req.KeepLast.Count, network: req.Network, ports: req.Ports, createdMS: f.now(), listedIn: f.listLag,
	}
	for _, p := range req.Ports {
		s.routes = append(s.routes, route{URL: "https://sb-" + fsutil.RandomHex(6) + ".vercel.run", Port: p})
	}
	f.sandboxes[s.name] = s
	f.begin(s, root)
	reply(w, http.StatusOK, f.view(s, false))
}

// begin starts a session of the sandbox on root, mu held.
func (f *fakeAPI) begin(s *fakeSandbox, root string) {
	ses := &fakeSession{id: f.id("sbx_"), sandbox: s.name, status: statusRunning, network: s.network, root: root}
	if f.pendingReads > 0 {
		ses.status, ses.next, ses.lag = statusPending, statusRunning, f.pendingReads
	}
	f.sessions[ses.id] = ses
	s.current = ses
}

// read moves a session a read on to the status it lags, mu held.
func (s *fakeSession) read() {
	if s.next == "" {
		return
	}
	if s.lag--; s.lag < 0 {
		s.status, s.next = s.next, ""
	}
}

// status is the sandbox's, which has fewer than its session, mu held.
func (s *fakeSandbox) status() string {
	switch s.current.status {
	case statusPending:
		return statusRunning
	case statusFailed, statusAborted:
		return statusStopped
	case statusSnapshotting:
		return statusStopping
	}
	return s.current.status
}

func (s *fakeSandbox) record() map[string]any {
	rec := map[string]any{
		"name": s.name, "status": s.status(), "currentSessionId": s.current.id, "persistent": true, "region": s.region, "vcpus": s.vcpus, "memory": s.memory,
		"image": s.image, "timeout": s.timeout, "networkPolicy": s.network, "tags": s.tags, "createdAt": s.createdMS, "updatedAt": s.createdMS,
	}
	if s.snapshot != "" {
		rec["currentSnapshotId"] = s.snapshot
	}
	return rec
}

func (s *fakeSession) record() map[string]any {
	return map[string]any{"id": s.id, "status": s.status, "networkPolicy": s.network, "sourceSandboxName": s.sandbox}
}

// view is a sandbox as a create or a read answers it, mu held. A resume's
// answer lists the system's route beside the sandbox's own.
func (f *fakeAPI) view(s *fakeSandbox, resumed bool) map[string]any {
	routes := []map[string]any{}
	for _, r := range s.routes {
		routes = append(routes, map[string]any{"url": r.URL, "port": r.Port})
	}
	if resumed {
		routes = append(routes, map[string]any{"url": "https://sb-" + fsutil.RandomHex(6) + ".vercel.run", "port": 26661, "system": true})
	}
	return map[string]any{"sandbox": s.record(), "session": s.current.record(), "routes": routes, "resumed": resumed}
}

// find is the sandbox of r's name, or nil after answering 404, mu held.
func (f *fakeAPI) find(w http.ResponseWriter, r *http.Request) *fakeSandbox {
	s := f.sandboxes[r.PathValue("name")]
	if s == nil || r.URL.Query().Get("projectId") != fakeProject {
		fail(w, http.StatusNotFound, "not_found", "Named sandbox '"+r.PathValue("name")+"' not found for this project.")
		return nil
	}
	return s
}

func (f *fakeAPI) listSandboxes(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	q := r.URL.Query()
	key, value, _ := strings.Cut(q.Get("tags"), ":")
	var all []*fakeSandbox
	for _, s := range f.sandboxes {
		if s.tags[key] == value {
			all = append(all, s)
		}
	}
	sort.Slice(all, func(i, j int) bool { return all[i].createdMS > all[j].createdMS })
	at := 0
	if c := q.Get("cursor"); c != "" {
		before, err := strconv.ParseInt(c, 10, 64)
		if err != nil {
			fail(w, http.StatusBadRequest, "bad_request", "Invalid cursor")
			return
		}
		for at < len(all) && all[at].createdMS >= before {
			at++
		}
	}
	out := []map[string]any{}
	next := any(nil)
	for i, s := range all[at:] {
		if len(out) == f.pageSize {
			next = strconv.FormatInt(all[at+i-1].createdMS, 10)
			break
		}
		if s.listedIn > 0 {
			s.listedIn--
			continue
		}
		if f.missOnce > 0 {
			f.missOnce--
			continue
		}
		out = append(out, s.record())
	}
	reply(w, http.StatusOK, map[string]any{"sandboxes": out, "pagination": map[string]any{"count": len(out), "next": next}})
}

func (f *fakeAPI) getSandbox(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s := f.find(w, r)
	if s == nil {
		return
	}
	s.current.read()
	resumed := r.URL.Query().Get("resume") == "true" && s.status() != statusRunning
	if resumed {
		if s.status() != statusStopped {
			fail(w, http.StatusConflict, "conflict", "the sandbox is "+s.status())
			return
		}
		snap := f.snapshots[s.snapshot]
		if snap == nil || snap.deleted {
			fail(w, http.StatusNotFound, "not_found", "Snapshot not found.")
			return
		}
		root, err := f.newRoot(snap.root)
		if err != nil {
			fail(w, http.StatusInternalServerError, "internal_server_error", err.Error())
			return
		}
		f.begin(s, root)
	}
	reply(w, http.StatusOK, f.view(s, resumed))
}

func (f *fakeAPI) patchSandbox(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Timeout int64 `json:"timeout"`
	}
	if !body(w, r, &req) {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if s := f.find(w, r); s != nil {
		s.timeout = req.Timeout
		reply(w, http.StatusOK, map[string]any{"sandbox": s.record(), "routes": []any{}})
	}
}

func (f *fakeAPI) deleteSandbox(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s := f.find(w, r)
	if s == nil {
		return
	}
	rec := s.record()
	s.current.kill()
	s.current.status, s.current.next = statusStopped, ""
	delete(f.sandboxes, s.name)
	if snap := f.snapshots[s.snapshot]; snap != nil && r.URL.Query().Get("deleteOrphanSnapshots") == "true" {
		snap.deleted = true
	}
	reply(w, http.StatusOK, map[string]any{"sandbox": rec})
}

// ses is the session of r's ID, or nil after answering 404, mu held.
func (f *fakeAPI) ses(w http.ResponseWriter, r *http.Request) *fakeSession {
	s := f.sessions[r.PathValue("sid")]
	if s == nil || f.sandboxes[s.sandbox] == nil {
		fail(w, http.StatusNotFound, "not_found", "Sandbox not found.")
		return nil
	}
	return s
}

func (f *fakeAPI) getSession(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if s := f.ses(w, r); s != nil {
		s.read()
		reply(w, http.StatusOK, map[string]any{"session": s.record(), "routes": []any{}})
	}
}

func (f *fakeAPI) stopSession(w http.ResponseWriter, r *http.Request) {
	var req struct{}
	if !body(w, r, &req) {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	s := f.ses(w, r)
	if s == nil {
		return
	}
	sb := f.sandboxes[s.sandbox]
	if s.status == statusRunning || s.status == statusPending {
		if err := f.end(sb, statusStopped); err != nil {
			fail(w, http.StatusInternalServerError, "internal_server_error", err.Error())
			return
		}
	}
	reply(w, http.StatusOK, map[string]any{"sandbox": sb.record(), "session": s.record()})
}

// end stops the sandbox's session, whose disk becomes its snapshot, the
// last one's dropped, mu held.
func (f *fakeAPI) end(sb *fakeSandbox, status string) error {
	s := sb.current
	s.kill()
	if status == statusStopped {
		root, err := f.newRoot(s.root)
		if err != nil {
			return err
		}
		snap := &fakeSnapshot{id: f.id("snap_"), root: root, region: sb.region}
		f.snapshots[snap.id] = snap
		if old := f.snapshots[sb.snapshot]; old != nil && sb.keep == 1 {
			old.deleted = true
		}
		sb.snapshot = snap.id
	}
	s.status, s.next = status, ""
	if f.stoppingReads > 0 {
		s.status, s.next, s.lag = statusSnapshotting, status, f.stoppingReads
	}
	return nil
}

func (f *fakeAPI) setNetwork(w http.ResponseWriter, r *http.Request) {
	var req networkPolicy
	if !body(w, r, &req) || !checkPolicy(w, req) {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	s := f.ses(w, r)
	switch {
	case s == nil:
		return
	case s.status != statusRunning:
		fail(w, http.StatusGone, "sandbox_stopped", "Sandbox has stopped execution and is no longer available")
		return
	}
	s.network, f.sandboxes[s.sandbox].network = req, req
	reply(w, http.StatusOK, map[string]any{"session": s.record()})
}

// cbor encodes a frame of a command's stream.
func cbor(v any) []byte {
	head := func(major byte, n uint64) []byte {
		switch {
		case n < 24:
			return []byte{major<<5 | byte(n)}
		case n < 1<<8:
			return []byte{major<<5 | 24, byte(n)}
		case n < 1<<16:
			return binary.BigEndian.AppendUint16([]byte{major<<5 | 25}, uint16(n))
		case n < 1<<32:
			return binary.BigEndian.AppendUint32([]byte{major<<5 | 26}, uint32(n))
		}
		return binary.BigEndian.AppendUint64([]byte{major<<5 | 27}, n)
	}
	switch v := v.(type) {
	case nil:
		return []byte{0xf6}
	case int:
		if v < 0 {
			return head(1, uint64(-1-v))
		}
		return head(0, uint64(v))
	case []byte:
		return append(head(2, uint64(len(v))), v...)
	case string:
		return append(head(3, uint64(len(v))), v...)
	case []any:
		out := head(4, uint64(len(v)))
		for _, e := range v {
			out = append(out, cbor(e)...)
		}
		return out
	case map[string]any:
		out := head(5, uint64(len(v)))
		for k, e := range v {
			out = append(append(out, cbor(k)...), cbor(e)...)
		}
		return out
	}
	panic(fmt.Sprintf("the fake encodes no %T", v))
}

// procWriter writes a command's stdout or stderr as frames.
type procWriter struct {
	p    *fakeProc
	kind int
}

func (w procWriter) Write(b []byte) (int, error) {
	w.p.mu.Lock()
	defer w.p.mu.Unlock()
	for rest := b; len(rest) > 0; {
		n := min(len(rest), 64<<10)
		w.p.frames = append(w.p.frames, cbor([]any{w.kind, bytes.Clone(rest[:n])}))
		rest = rest[n:]
	}
	w.p.cond.Broadcast()
	return len(b), nil
}

// record is the command as Vercel reports it: its exit code is nil until a
// call waited for it. The caller holds p.mu.
func (p *fakeProc) record() map[string]any {
	args := []any{}
	for _, a := range p.body.Args {
		args = append(args, a)
	}
	rec := map[string]any{"id": p.id, "name": p.body.Command, "args": args, "cwd": p.body.Cwd, "sessionId": p.session.id, "startedAt": 1797166415, "exitCode": nil}
	if p.done && p.waited {
		rec["exitCode"] = p.code
	}
	return rec
}

func (f *fakeAPI) startCommand(w http.ResponseWriter, r *http.Request) {
	var req command
	if !body(w, r, &req) {
		return
	}
	f.mu.Lock()
	s := f.ses(w, r)
	switch {
	case s == nil:
		f.mu.Unlock()
		return
	case s.status != statusRunning:
		f.mu.Unlock()
		fail(w, http.StatusGone, "sandbox_stopped", "Sandbox has stopped execution and is no longer available")
		return
	case !req.Sudo:
		f.mu.Unlock()
		fail(w, http.StatusBadRequest, "bad_request", "the fake runs commands as root alone")
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	in, out := io.Pipe()
	p := &fakeProc{id: f.id("cmd_"), session: s, body: req, stdin: out, cancel: cancel, slow: f.slowStdin}
	p.cond = sync.NewCond(&p.mu)
	if !req.AttachStdin {
		_ = out.Close()
	}
	s.procs = append(s.procs, p)
	cut := f.cutEvery > 0 && len(s.procs)%f.cutEvery == 0
	image := f.sandboxes[s.sandbox].image
	f.mu.Unlock()
	go func() {
		defer cancel()
		code, err := f.run(ctx, s, image, req, in, procWriter{p, frameStdout}, procWriter{p, frameStderr})
		_ = in.Close()
		p.mu.Lock()
		defer p.mu.Unlock()
		switch {
		case ctx.Err() != nil:
			code = 137
		case err != nil:
			p.frames = append(p.frames, cbor([]any{frameStderr, []byte("fake vercel: " + err.Error())}))
			code = 127
		}
		p.done, p.code = true, code
		p.cond.Broadcast()
	}()
	if !req.Wait {
		p.mu.Lock()
		rec := p.record()
		p.mu.Unlock()
		reply(w, http.StatusOK, map[string]any{"command": rec})
		return
	}
	p.mu.Lock()
	first := cbor([]any{frameCommand, p.record()})
	p.mu.Unlock()
	f.stream(w, r, p, first, true, cut)
}

// stream answers a command's output from its first byte until it ends, and
// its record with its exit code where it was started by the same call. One
// to cut is cut short of that, its connection dropped.
func (f *fakeAPI) stream(w http.ResponseWriter, r *http.Request, p *fakeProc, first []byte, record, cut bool) {
	if r.Header.Get("Accept") != streamType {
		fail(w, http.StatusNotAcceptable, "not_acceptable", "the fake streams CBOR alone")
		return
	}
	w.Header().Set("Content-Type", streamType)
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	_, _ = w.Write(first)
	flusher.Flush()
	wake := func() { p.mu.Lock(); p.cond.Broadcast(); p.mu.Unlock() }
	stop := context.AfterFunc(r.Context(), wake)
	defer stop()
	over := false
	if cut {
		timer := time.AfterFunc(f.cutAfter, func() { p.mu.Lock(); over = true; p.cond.Broadcast(); p.mu.Unlock() })
		defer timer.Stop()
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for next := 0; ; {
		for ; next < len(p.frames); next++ {
			fr := p.frames[next]
			if cut && next > 0 {
				over = true
				break
			}
			p.mu.Unlock()
			_, _ = w.Write(fr)
			flusher.Flush()
			p.mu.Lock()
		}
		switch {
		case r.Context().Err() != nil:
			return
		case cut && (over || p.done):
			panic(http.ErrAbortHandler)
		case p.done && next == len(p.frames):
			if record {
				p.waited = true
				_, _ = w.Write(cbor([]any{frameCommand, p.record()}))
			}
			return
		}
		p.cond.Wait()
	}
}

// proc is the command of r's ID, or nil after answering that there is none,
// or that its session stopped.
func (f *fakeAPI) proc(w http.ResponseWriter, r *http.Request) *fakeProc {
	f.mu.Lock()
	defer f.mu.Unlock()
	s := f.ses(w, r)
	if s == nil {
		return nil
	}
	if s.status != statusRunning {
		fail(w, http.StatusGone, "sandbox_stopped", "Sandbox has stopped execution and is no longer available")
		return nil
	}
	for _, p := range s.procs {
		if p.id == r.PathValue("cid") {
			return p
		}
	}
	fail(w, http.StatusNotFound, "not_found", "Command not found.")
	return nil
}

func (f *fakeAPI) commandLogs(w http.ResponseWriter, r *http.Request) {
	p := f.proc(w, r)
	if p == nil {
		return
	}
	p.mu.Lock()
	cut := f.cutLogs && !p.logsWere
	p.logsWere = true
	p.mu.Unlock()
	f.stream(w, r, p, nil, false, cut)
}

func (f *fakeAPI) getCommand(w http.ResponseWriter, r *http.Request) {
	p := f.proc(w, r)
	if p == nil {
		return
	}
	p.mu.Lock()
	if r.URL.Query().Get("wait") == "true" {
		stop := context.AfterFunc(r.Context(), func() { p.mu.Lock(); p.cond.Broadcast(); p.mu.Unlock() })
		defer stop()
		for !p.done && r.Context().Err() == nil {
			p.cond.Wait()
		}
		p.waited = true
	}
	rec := p.record()
	p.mu.Unlock()
	reply(w, http.StatusOK, map[string]any{"command": rec})
}

func (f *fakeAPI) commandStdin(w http.ResponseWriter, r *http.Request) {
	var req stdinRequest
	if !body(w, r, &req) {
		return
	}
	p := f.proc(w, r)
	if p == nil {
		return
	}
	data, err := base64.StdEncoding.DecodeString(req.Data)
	if err != nil {
		fail(w, http.StatusBadRequest, "bad_request", "Invalid request: `data`")
		return
	}
	p.mu.Lock()
	done, taken, slow := p.done, p.taken, p.slow
	p.slow = false
	p.mu.Unlock()
	switch {
	case done || !p.body.AttachStdin:
		fail(w, http.StatusNotFound, "command_not_found_or_exited", "Command not found or exited.")
		return
	case req.Offset > taken:
		fail(w, http.StatusConflict, "command_stdin_offset_mismatch", "The offset is past the end.")
		return
	}
	if slow {
		// It took the bytes, and did not say so.
		defer fail(w, http.StatusGatewayTimeout, "gateway_timeout", "The command did not read its stdin.")
	}
	if skip := taken - req.Offset; skip < int64(len(data)) {
		n, err := p.stdin.Write(data[skip:])
		p.mu.Lock()
		p.taken += int64(n)
		p.mu.Unlock()
		if err != nil && !slow {
			fail(w, http.StatusNotFound, "command_not_found_or_exited", "Command not found or exited.")
			return
		}
	}
	if req.Close {
		_ = p.stdin.Close()
	}
	if !slow {
		reply(w, http.StatusOK, map[string]any{"bytesWritten": len(data)})
	}
}

// isScript reports whether a command runs the driver's script text.
func isScript(argv []string, text string) bool {
	return len(argv) >= 3 && argv[0] == "sh" && argv[1] == "-c" && argv[2] == text
}

// run plays a command in a session and returns its exit code. The driver's
// scripts are acted out; an entered command fails while the session's
// systemd does not run, and otherwise writes enteredMarker first, as
// enterScript does, and runs on this host.
func (f *fakeAPI) run(ctx context.Context, s *fakeSession, image string, req command, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	argv, root := append([]string{req.Command}, req.Args...), s.root
	state := filepath.Join(root, "var/lib/disco-vm")
	switch {
	case isScript(argv, prepareScript):
		if err := os.MkdirAll(filepath.Join(root, "etc"), 0o755); err != nil {
			return 1, err
		}
		if err := os.WriteFile(filepath.Join(root, "etc/machine-id"), []byte(fsutil.RandomHex(16)+"\n"), 0o600); err != nil {
			return 1, err
		}
		_ = os.RemoveAll(state)
		systemd := filepath.Join(root, "lib/systemd/systemd")
		if _, err := os.Stat(systemd); err == nil {
			return 0, nil
		}
		if slices.Contains(fakeNoSystemd, image) {
			_, _ = io.WriteString(stderr, "the base has no /lib/systemd/systemd, and no apt-get to install it")
			return 3, nil
		}
		return 0, errors.Join(os.MkdirAll(filepath.Dir(systemd), 0o755), os.WriteFile(systemd, nil, 0o600))
	case isScript(argv, systemdScript):
		f.mu.Lock()
		if s.systemd {
			f.mu.Unlock()
			return 0, nil
		}
		s.systemd, s.systemdRuns = true, s.systemdRuns+1
		f.mu.Unlock()
		log := filepath.Join(state, "systemd.log")
		_ = os.MkdirAll(state, 0o755)
		_ = os.Rename(log, log+".1")
		if err := os.WriteFile(log, []byte("systemd started\n"), 0o600); err != nil {
			return 1, err
		}
		for ctx.Err() == nil {
			f.mu.Lock()
			up := s.systemd
			f.mu.Unlock()
			if !up {
				return 137, nil
			}
			select {
			case <-ctx.Done():
			case <-time.After(5 * time.Millisecond):
			}
		}
		return 137, nil
	case isScript(argv, haltScript):
		f.mu.Lock()
		s.systemd = false
		f.mu.Unlock()
		return 0, nil
	case isScript(argv, killScript):
		token := argv[4] + argv[5]
		f.mu.Lock()
		for _, p := range s.procs {
			if slices.ContainsFunc(p.body.Args, func(a string) bool { return strings.Contains(a, token) }) {
				p.kill()
			}
		}
		f.mu.Unlock()
		return 0, nil
	case isScript(argv, reportScript):
		f.mu.Lock()
		up := s.systemd
		f.mu.Unlock()
		now, _ := os.ReadFile(filepath.Join(state, "systemd.log"))
		before, _ := os.ReadFile(filepath.Join(state, "systemd.log.1"))
		word := map[bool]string{true: "running", false: "down"}[up]
		_, err := fmt.Fprintf(stdout, "%s\n\x00%s\x00%s", word, now, before)
		return 0, err
	case !isScript(argv, enterScript):
		return 0, fmt.Errorf("a command that enters no namespace: %q", argv)
	case len(argv) < 8:
		return 0, fmt.Errorf("an entered command with no argv: %q", argv)
	}
	dir, argv := argv[5], argv[7:]
	f.mu.Lock()
	up := s.systemd
	f.mu.Unlock()
	if !up {
		_, _ = io.WriteString(stderr, "systemd is not running in the guest")
		return 125, nil
	}
	_, _ = io.WriteString(stdout, enteredMarker)
	switch {
	case len(argv) == 1 && argv[0] == "true":
		return 0, nil
	case isScript(argv, infoScript):
		arch := map[string]string{"amd64": "x86_64", "arm64": "aarch64"}[runtime.GOARCH]
		_, _ = io.WriteString(stdout, arch+"\n"+s.id+"\n")
		return 0, nil
	case len(argv) == 2 && argv[0] == "systemctl" && argv[1] == "is-system-running":
		_, _ = io.WriteString(stdout, "starting\n")
		return 1, nil
	}
	if code, ok := copyin.Play(root, argv, stdin, stdout, stderr); ok {
		return code, nil
	}
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...) //nolint:gosec // G204: the test's own commands
	cmd.Dir = guest.Resolve(root, dir)
	cmd.Env = append(os.Environ(), guest.RootEnv+"="+root)
	for k, v := range req.Env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	// WaitDelay bounds the output that an orphan of the command holds open.
	cmd.WaitDelay = 5 * time.Second
	err := runWithStdin(cmd, stdin)
	if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
		return exitErr.ExitCode(), nil
	}
	return 0, err
}

// runWithStdin runs cmd with stdin as its input, copied by a goroutine of
// its own: with cmd.Stdin, Wait would wait for the caller to end stdin
// before it said that a command exited. The goroutine drains stdin once the
// command reads no more, so a writer never blocks, and ends when stdin is
// closed, which the caller does when this returns.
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
