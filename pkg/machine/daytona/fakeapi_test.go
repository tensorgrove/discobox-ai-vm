package daytona

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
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

	"github.com/discobox-ai/vm/internal/fsutil"
	"github.com/discobox-ai/vm/pkg/guest"
	"github.com/discobox-ai/vm/pkg/machine"
	"github.com/discobox-ai/vm/pkg/machine/copyin"
)

// fakeAPI is Daytona's control plane, its toolbox proxy and the edge its
// signed URLs reach, over a directory, answering as Daytona was seen to on
// Dec 13, 2026 (DESIGN.md). A sandbox is a directory standing in for its disk,
// and its processes are this host's.
//
// What Daytona does that a driver can get wrong, it does: two sandboxes may
// have one name; a fork has no labels, and keeps its source's rules; every
// change of state is taken first and shown later, over the next reads; a
// search shows the state of the search before; rules are applied after they
// are taken, by a revision, and to a stopped sandbox at its next start; a
// process keeps retain bytes of its output and drops the oldest, whoever is
// still to read them; a name is a live process's alone; a stopped or paused
// sandbox refuses what only a running one does, and nothing wakes it.
type fakeAPI struct {
	t   *testing.T
	dir string
	// srv serves every host: the API, the proxy and *.fake.test.
	srv *httptest.Server

	mu        sync.Mutex
	seq       int
	sandboxes []*fakeSandbox
	images    []*fakeImage
	creates   map[string]*fakeSandbox
	// calls are the control plane's, "METHOD PATH", in order.
	calls []string

	// What a test asks for.

	// retain is how much of a process's output is kept.
	retain int
	// cutEvery ends an output stream after that many frames.
	cutEvery int
	// unlisted hides a new sandbox from searches.
	unlisted bool
	// refuse answers a control plane call, by "METHOD PATH" with the
	// sandbox's ID as {id}, in the API's place, once each.
	refuse map[string][]*apiError
	// lose does a call and drops its answer, by the same key, once each.
	lose map[string]int
	// mutePowerOff has a guest that powers off gone before its toolbox says
	// how the command that asked it ended.
	mutePowerOff bool
	// noSystemd has a launch run nothing.
	noSystemd bool
}

type fakeSandbox struct {
	sandbox
	// next are the states the sandbox goes through, one at each read.
	next []string
	// listed is the state searches show.
	listed   string
	image    string
	user     string
	life     lifecycle
	policy   networkPolicy
	applied  bool
	tokens   []string
	urls     map[string]int
	urlsDead int
	root     string
	boots    int
	systemd  time.Time
	procs    []*fakeProc
}

type fakeImage struct {
	image
	ref, region string
}

// fakeProc is a process and the output the toolbox still keeps of it.
type fakeProc struct {
	id, name string
	cancel   context.CancelFunc
	stdin    *io.PipeWriter

	mu     sync.Mutex
	cond   *sync.Cond
	frames []fakeFrame
	first  int
	kept   int
	retain int
	ended  bool
	code   int
	signal string
	eof    bool
}

type fakeFrame struct {
	channel string
	b       []byte
}

const (
	fakeKey          = "key-fake"
	fakeDefaultImage = "daytona-base"
	fakeRegion       = "us-east-ash-1"
	// fakeUnsystemd is an image with no systemd, and no apt to install it.
	fakeUnsystemd = "alpine:3"
)

func newFakeAPI(t *testing.T) *fakeAPI {
	t.Helper()
	f := &fakeAPI{t: t, dir: t.TempDir(), creates: map[string]*fakeSandbox{}, retain: 8 << 20, refuse: map[string][]*apiError{}, lose: map[string]int{}}
	control := http.NewServeMux()
	for pattern, h := range map[string]func(http.ResponseWriter, *http.Request){
		"GET /regions":          f.listRegions,
		"GET /sandboxes/search": f.search,
		"POST /sandboxes":       f.create,
		"POST /images":          f.importImage,
		"GET /images/{id}":      f.getImage,
		"DELETE /images/{id}":   f.deleteImage,
	} {
		control.HandleFunc(pattern, h)
	}
	for pattern, h := range map[string]func(http.ResponseWriter, *http.Request, *fakeSandbox){
		"GET /sandboxes/{id}":                                   f.read,
		"DELETE /sandboxes/{id}":                                f.remove,
		"POST /sandboxes/{id}/fork":                             f.fork,
		"PUT /sandboxes/{id}/labels":                            f.label,
		"PATCH /sandboxes/{id}/lifecycle-policy":                f.lifecycle,
		"GET /sandboxes/{id}/network-policy":                    f.getPolicy,
		"PUT /sandboxes/{id}/network-policy":                    f.putPolicy,
		"POST /sandboxes/{id}/access-token":                     f.accessToken,
		"POST /sandboxes/{id}/ports/{port}/signed-preview-urls": f.signURL,
		"POST /sandboxes/{id}/signed-preview-urls/revoke":       f.revokeURLs,
		"POST /sandboxes/{id}/{action}":                         f.act,
	} {
		control.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			s := f.byID(r.PathValue("id"))
			if s == nil {
				fail(w, 404, "SANDBOX_NOT_FOUND", "sandbox not found")
				return
			}
			if s.Status == "deleted" && r.Method != http.MethodGet && r.Method != http.MethodDelete {
				fail(w, 409, "SANDBOX_DELETED", "the sandbox is deleted")
				return
			}
			h(w, r, s)
		})
	}
	box := http.NewServeMux()
	for pattern, h := range map[string]func(http.ResponseWriter, *http.Request, *fakeSandbox){
		"POST /toolbox/{id}/processes":               f.startProc,
		"GET /toolbox/{id}/processes/{pid}":          f.getProc,
		"GET /toolbox/{id}/processes/{pid}/logs":     f.procLogs,
		"POST /toolbox/{id}/processes/{pid}/stdin":   f.procStdin,
		"POST /toolbox/{id}/processes/{pid}/signals": f.procSignal,
	} {
		box.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			f.mu.Lock()
			s := f.byID(r.PathValue("id"))
			status, held := 0, false
			if s != nil {
				held = slices.Contains(s.tokens, strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
			}
			switch {
			case !held:
				status = 401
			case s.Status != "running":
				status = 409
			}
			f.mu.Unlock()
			switch status {
			case 401:
				fail(w, 401, "UNAUTHORIZED", "no token of this sandbox's")
			case 409:
				fail(w, 409, "SANDBOX_NOT_RUNNING", "the sandbox is not running")
			default:
				h(w, r, s)
			}
		})
	}
	f.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.Host, ".example.com") {
			f.edge(w, r)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/toolbox/") {
			box.ServeHTTP(w, r)
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+fakeKey {
			fail(w, 401, "UNAUTHORIZED", "Invalid credentials")
			return
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		call := r.Method + " " + r.URL.Path
		f.calls = append(f.calls, call)
		key := call
		if parts := strings.Split(r.URL.Path, "/"); len(parts) > 2 && strings.HasPrefix(parts[2], "sbx_") {
			parts[2] = "{id}"
			key = r.Method + " " + strings.Join(parts, "/")
		}
		if refusals := f.refuse[key]; len(refusals) > 0 {
			f.refuse[key] = refusals[1:]
			fail(w, refusals[0].Status, refusals[0].Code, refusals[0].Message)
			return
		}
		if f.lose[key] > 0 {
			f.lose[key]--
			control.ServeHTTP(httptest.NewRecorder(), r)
			panic(http.ErrAbortHandler)
		}
		control.ServeHTTP(w, r)
	}))
	t.Cleanup(func() {
		f.mu.Lock()
		for _, s := range f.sandboxes {
			s.endProcs()
		}
		f.mu.Unlock()
		f.srv.CloseClientConnections()
		f.srv.Close()
	})
	return f
}

// dial reaches the fake whatever the host asked for.
func (f *fakeAPI) dial(ctx context.Context, network, _ string) (net.Conn, error) {
	var d net.Dialer
	return d.DialContext(ctx, network, f.srv.Listener.Addr().String())
}

// client reaches the fake's signed URLs, as a caller of a VM's service does.
func (f *fakeAPI) client() *http.Client {
	tr := f.srv.Client().Transport.(*http.Transport).Clone()
	tr.DialContext = f.dial
	return &http.Client{Transport: tr}
}

// driver is a driver of pool whose fresh VMs run base, calling the fake.
func (f *fakeAPI) driver(t *testing.T, pool, base string) *Driver {
	t.Helper()
	d, err := New(machine.Config{
		Pool: pool, Base: base, Keys: machine.StaticKey(machine.Key{Driver: "daytona", Secret: fakeKey}),
		DriverConfig: json.RawMessage(`{"region":"us","baseUrl":"https://api.example.org"}`), Dial: f.dial,
	})
	if err != nil {
		t.Fatal(err)
	}
	// The fake's certificate is for example.com alone.
	for _, c := range []*http.Client{d.api.http, d.api.guest} {
		c.Transport.(*http.Transport).TLSClientConfig = f.srv.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
		c.Transport.(*http.Transport).TLSClientConfig.ServerName = "example.com"
	}
	return d
}

func reply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		panic(http.ErrAbortHandler)
	}
}

func fail(w http.ResponseWriter, status int, code, msg string) {
	reply(w, status, map[string]any{"code": code, "message": msg, "source": "DAYTONA_API", "trace_id": "0"})
}

// body decodes a request's, refusing a field the API does not have.
func body(w http.ResponseWriter, r *http.Request, into any) bool {
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(into); err != nil {
		fail(w, 400, "BAD_REQUEST", err.Error())
		return false
	}
	return true
}

func (f *fakeAPI) byID(id string) *fakeSandbox {
	for _, s := range f.sandboxes {
		if s.ID == id {
			return s
		}
	}
	return nil
}

// step moves a sandbox one state on, and gives a running guest its rules.
func (f *fakeAPI) step(s *fakeSandbox) {
	if len(s.next) == 0 {
		return
	}
	s.Status, s.next = s.next[0], s.next[1:]
	switch s.Status {
	case "running":
		if s.boots == 0 || s.Started.IsZero() {
			s.Started = time.Now()
		}
	case "stopped", "deleted":
		s.endProcs()
		s.Started = time.Time{}
	}
}

// listRegions answers Daytona's groups and places, some of them.
func (f *fakeAPI) listRegions(w http.ResponseWriter, _ *http.Request) {
	reply(w, 200, map[string]any{"regions": []map[string]any{
		{"id": "earth", "available": true, "parent_region_ids": []string{}},
		{"id": "us", "available": true, "parent_region_ids": []string{"earth"}},
		{"id": "us-east", "available": true, "parent_region_ids": []string{"earth", "us"}},
		{"id": "us-east-iad-9", "available": false, "parent_region_ids": []string{"earth", "us", "us-east"}},
		{"id": fakeRegion, "available": true, "parent_region_ids": []string{"earth", "us", "us-east"}},
	}})
}

// search lists what a filter matches, two to a page, in the state the search
// before saw. A sandbox deleted since is still listed.
func (f *fakeAPI) search(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	want := map[string]string{}
	if l := q.Get("labels"); l != "" {
		if err := json.Unmarshal([]byte(l), &want); err != nil {
			fail(w, 400, "BAD_REQUEST", "labels: "+err.Error())
			return
		}
	}
	if in := q.Get("region_ids"); !slices.Contains([]string{"earth", "us", "us-east", fakeRegion}, in) {
		reply(w, 200, map[string]any{"sandboxes": []sandbox{}, "next_cursor": nil})
		return
	}
	var all []sandbox
	for _, s := range f.sandboxes {
		shown := s.sandbox
		shown.Status = s.listed
		if f.unlisted || shown.Status == "deleted" || !strings.HasPrefix(s.Name, q.Get("name_prefix")) {
			continue
		}
		match := true
		for k, v := range want {
			match = match && s.Labels[k] == v
		}
		if match {
			all = append(all, shown)
		}
	}
	from, _ := strconv.Atoi(q.Get("cursor"))
	to, next := min(from+2, len(all)), any(nil)
	if to < len(all) {
		next = strconv.Itoa(to)
	} else {
		for _, s := range f.sandboxes {
			s.listed = s.Status
		}
	}
	reply(w, 200, map[string]any{"sandboxes": all[min(from, to):to], "next_cursor": next, "total": len(all), "total_relation": "eq"})
}

func (f *fakeAPI) newSandbox(name string) (*fakeSandbox, error) {
	f.seq++
	s := &fakeSandbox{urls: map[string]int{}, root: filepath.Join(f.dir, "sandbox-"+strconv.Itoa(f.seq))}
	s.ID, s.Name, s.Created = fmt.Sprintf("sbx_%s%d-%s", strings.ToLower(rand.Text()[:8]), f.seq, fakeRegion), name, time.Now()
	s.Toolbox = "https://api.example.org/toolbox"
	return s, os.MkdirAll(filepath.Join(s.root, "var", "lib"), 0o755)
}

func (f *fakeAPI) create(w http.ResponseWriter, r *http.Request) {
	var b createSandbox
	if !body(w, r, &b) {
		return
	}
	if b.IdempotencyKey == "" {
		fail(w, 400, "BAD_REQUEST", "idempotency_key is required")
		return
	}
	if s := f.creates[b.IdempotencyKey]; s != nil {
		reply(w, 202, s.sandbox)
		return
	}
	img := b.Image
	if strings.HasPrefix(img, "img_") {
		i := slices.IndexFunc(f.images, func(i *fakeImage) bool { return i.ID == img })
		if i < 0 {
			fail(w, 404, "IMAGE_NOT_FOUND", "image '"+img+"' not found")
			return
		}
	} else if img != "" {
		fail(w, 404, "IMAGE_NOT_FOUND", "image '"+img+"' not found")
		return
	}
	switch {
	case len(b.Name) == 0 || len(b.Name) > nameLimit:
		fail(w, 400, "BAD_REQUEST", "sandbox name must be 1-128 chars")
		return
	case !b.Persistent || b.User != "root" || b.CPU != b.CoresMax || b.MemoryMiB != b.MemoryMaxMiB || b.CoresMax*2 != float64(int(b.CoresMax*2)):
		fail(w, 400, "BAD_REQUEST", fmt.Sprintf("not what the driver means to ask: %+v", b))
		return
	}
	if err := checkLifecycle(b.Lifecycle); err != nil {
		fail(w, 400, "BAD_REQUEST", err.Error())
		return
	}
	s, err := f.newSandbox(b.Name)
	if err != nil {
		fail(w, 500, "INTERNAL", err.Error())
		return
	}
	s.Labels, s.Cores, s.MemoryMiB, s.image, s.user, s.life = b.Labels, b.CoresMax, b.MemoryMaxMiB, img, b.User, b.Lifecycle
	f.start(s)
	s.listed = s.Status
	f.sandboxes = append(f.sandboxes, s)
	f.creates[b.IdempotencyKey] = s
	reply(w, 202, s.sandbox)
}

func checkLifecycle(l lifecycle) error {
	if l.TimeoutSeconds < 1 || l.TimeoutSeconds > 86400 {
		return errors.New("timeout_seconds must be between 1 and 86400")
	}
	if l.OnTimeout != "pause" || l.IdleExpirySeconds != -1 || l.WakeOnRequest {
		return fmt.Errorf("a lifecycle that may lose the VM or wake it: %+v", l)
	}
	return nil
}

// start boots a sandbox, over its next reads. Its rules are applied once it
// runs.
func (f *fakeAPI) start(s *fakeSandbox) {
	s.Status, s.next = "pending", []string{"assigned", "booting", "running"}
	s.applied, s.systemd, s.Started = false, time.Time{}, time.Time{}
	s.boots++
	s.Lifecycle.TimeoutAt = time.Now().Add(time.Duration(s.life.TimeoutSeconds) * time.Second)
}

func (f *fakeAPI) read(w http.ResponseWriter, _ *http.Request, s *fakeSandbox) {
	f.step(s)
	reply(w, 200, s.sandbox)
}

func (f *fakeAPI) remove(w http.ResponseWriter, _ *http.Request, s *fakeSandbox) {
	if s.Status != "deleted" && s.Status != "deleting" {
		s.endProcs()
		s.Status, s.next, s.urls, s.tokens = "deleting", []string{"deleting", "deleted"}, map[string]int{}, nil
		_ = os.RemoveAll(s.root)
	}
	reply(w, 202, map[string]any{"id": s.ID, "status": s.Status})
}

// fork copies a disk: the fork is stopped if its source is, has no label, and
// keeps its source's size, lifecycle and rules.
func (f *fakeAPI) fork(w http.ResponseWriter, r *http.Request, src *fakeSandbox) {
	var b struct {
		Name string `json:"name"`
		// Memory must be false: a fork of it is a copy of a running machine.
		Memory         *bool  `json:"memory"`
		IdempotencyKey string `json:"idempotency_key"`
	}
	if !body(w, r, &b) {
		return
	}
	if b.Memory == nil || *b.Memory || b.IdempotencyKey == "" {
		fail(w, 400, "BAD_REQUEST", "a fork with memory, or with no idempotency key")
		return
	}
	if s := f.creates[b.IdempotencyKey]; s != nil {
		reply(w, 202, s.sandbox)
		return
	}
	s, err := f.newSandbox(b.Name)
	if err == nil {
		err = os.RemoveAll(s.root)
	}
	if err == nil {
		err = fsutil.CopyTree(src.root, s.root)
	}
	if err != nil {
		fail(w, 500, "INTERNAL", err.Error())
		return
	}
	s.Cores, s.MemoryMiB, s.image, s.user, s.life = src.Cores, src.MemoryMiB, src.image, src.user, src.life
	if src.policy.Desired != nil {
		rules := *src.policy.Desired
		s.policy = networkPolicy{Desired: &rules, DesiredRevision: 1, Status: "pending"}
	}
	if src.Status == "stopped" {
		s.Status = "stopped"
	} else {
		f.start(s)
	}
	s.listed = s.Status
	f.sandboxes = append(f.sandboxes, s)
	f.creates[b.IdempotencyKey] = s
	reply(w, 202, s.sandbox)
}

func (f *fakeAPI) label(w http.ResponseWriter, r *http.Request, s *fakeSandbox) {
	var b struct {
		Labels map[string]string `json:"labels"`
	}
	if !body(w, r, &b) {
		return
	}
	s.Labels = maps.Clone(b.Labels)
	reply(w, 200, map[string]any{"labels": s.Labels})
}

func (f *fakeAPI) lifecycle(w http.ResponseWriter, r *http.Request, s *fakeSandbox) {
	var b lifecycle
	if !body(w, r, &b) {
		return
	}
	if err := checkLifecycle(b); err != nil {
		fail(w, 400, "BAD_REQUEST", err.Error())
		return
	}
	s.life = b
	s.Lifecycle.TimeoutAt = time.Now().Add(time.Duration(b.TimeoutSeconds) * time.Second)
	reply(w, 200, b)
}

// act takes an action the state allows, and refuses any other as a conflict.
func (f *fakeAPI) act(w http.ResponseWriter, r *http.Request, s *fakeSandbox) {
	conflict := func() { fail(w, 409, "CONFLICT", "sandbox is "+s.Status) }
	switch r.PathValue("action") {
	case "start":
		switch s.Status {
		case "stopped", "paused": // a paused one's memory is dropped
			s.endProcs()
			f.start(s)
		case "stopping":
			s.endProcs()
			f.start(s)
		default:
			conflict()
			return
		}
	case "stop":
		switch s.Status {
		case "running":
			s.Status, s.next = "stopping", []string{"stopping", "stopped"}
		case "stopped", "stopping":
		default:
			conflict()
			return
		}
	case "pause":
		switch s.Status {
		case "running":
			s.Status, s.next = "pausing", []string{"pausing", "paused"}
		case "paused", "pausing":
		default:
			conflict()
			return
		}
	case "resume":
		if s.Status != "paused" {
			conflict()
			return
		}
		s.Status, s.next = "assigned", []string{"assigned", "running"}
	case "restart":
		if s.Status != "running" {
			conflict()
			return
		}
		s.endProcs()
		f.start(s)
	default:
		fail(w, 404, "NOT_FOUND", "no such route")
		return
	}
	reply(w, 202, map[string]any{"id": s.ID, "status": s.Status})
}

// settlePolicy gives a running guest the rules it is meant to have, one read
// after they were taken.
func (s *fakeSandbox) settlePolicy() {
	p := &s.policy
	if p.DesiredRevision == 0 {
		return
	}
	if s.Status != "running" {
		p.Status, p.Error = "pending", "waiting for running state (current status "+s.Status+")"
		return
	}
	if !s.applied {
		s.applied = true
		return
	}
	rev := p.DesiredRevision
	p.AppliedRevision, p.Status, p.Error = &rev, "applied", ""
}

func (f *fakeAPI) getPolicy(w http.ResponseWriter, _ *http.Request, s *fakeSandbox) {
	if s.Status == "deleted" {
		fail(w, 404, "SANDBOX_NOT_FOUND", "sandbox not found")
		return
	}
	shown := s.policy
	s.settlePolicy()
	reply(w, 200, shown)
}

func (f *fakeAPI) putPolicy(w http.ResponseWriter, r *http.Request, s *fakeSandbox) {
	switch match := r.Header.Get("If-Match"); match {
	case "":
		fail(w, 428, "PRECONDITION_REQUIRED", "If-Match is required")
		return
	case strconv.Quote("np-" + strconv.Itoa(s.policy.DesiredRevision)):
	default:
		fail(w, 412, "PRECONDITION_FAILED", "the policy is at another revision than "+match)
		return
	}
	var rules networkRules
	if !body(w, r, &rules) {
		return
	}
	if len(rules.AllowCIDRs) > 0 && !rules.BlockAll {
		fail(w, 400, "BAD_REQUEST", "allow_cidrs without block_all")
		return
	}
	for _, c := range rules.AllowCIDRs {
		addr, err := netip.ParseAddr(c)
		if p, perr := netip.ParsePrefix(c); perr == nil && p.Masked() == p {
			addr, err = p.Addr(), nil
		}
		if err != nil || addr.IsPrivate() || !addr.Is4() {
			fail(w, 400, "BAD_REQUEST", "an address that is none, is private, or has host bits set: "+c)
			return
		}
	}
	for i, h := range rules.AllowDomains {
		if !strings.Contains(strings.TrimPrefix(h, "*."), ".") {
			fail(w, 400, "BAD_REQUEST", "a hostname of one label: "+h)
			return
		}
		rules.AllowDomains[i] = strings.ToLower(h)
	}
	s.policy.Desired, s.policy.Status, s.applied = &rules, "pending", false
	s.policy.DesiredRevision++
	reply(w, 202, s.policy)
}

func (f *fakeAPI) accessToken(w http.ResponseWriter, r *http.Request, s *fakeSandbox) {
	var b struct {
		TTL        int      `json:"ttl_seconds"`
		Operations []string `json:"operations"`
		Ports      []int    `json:"ports"`
	}
	if !body(w, r, &b) {
		return
	}
	tok := "tok-" + rand.Text()
	s.tokens = append(s.tokens, tok)
	reply(w, 200, map[string]any{"access_token": tok, "expires_at": time.Now().Add(time.Duration(b.TTL) * time.Second)})
}

func (f *fakeAPI) signURL(w http.ResponseWriter, r *http.Request, s *fakeSandbox) {
	var b struct {
		Expires int `json:"expires_in_seconds"`
	}
	if !body(w, r, &b) {
		return
	}
	port, err := strconv.Atoi(r.PathValue("port"))
	if err != nil || b.Expires < 1 || b.Expires > 604800 {
		fail(w, 400, "BAD_REQUEST", "no port, or a lifetime out of range")
		return
	}
	tok := strings.ToLower(rand.Text())
	s.urls[tok] = port
	reply(w, 200, map[string]any{"url": fmt.Sprintf("https://%d-%s.example.com/", port, tok), "token": tok, "expires_at": time.Now().Add(time.Duration(b.Expires) * time.Second)})
}

func (f *fakeAPI) revokeURLs(w http.ResponseWriter, _ *http.Request, s *fakeSandbox) {
	s.urlsDead += len(s.urls)
	s.urls = map[string]int{}
	w.WriteHeader(http.StatusNoContent)
}

// honored are the signed URLs' tokens of a sandbox that still open it.
func (f *fakeAPI) honored(id string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	s := f.byID(id)
	if s == nil {
		return nil
	}
	return slices.Sorted(maps.Keys(s.urls))
}

// edge answers a signed URL: 404 for a token it does not honor, 409 for a
// sandbox that does not run, which it does not wake, and 502 where nothing
// listens, as nothing does behind the fake.
func (f *fakeAPI) edge(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, tok, _ := strings.Cut(strings.TrimSuffix(r.Host, ".example.com"), "-")
	for _, s := range f.sandboxes {
		if _, ok := s.urls[tok]; !ok {
			continue
		}
		if s.Status != "running" {
			fail(w, 409, "SANDBOX_NOT_RUNNING", "the sandbox is not running")
			return
		}
		fail(w, 502, "BAD_GATEWAY", "nothing listens on the port")
		return
	}
	fail(w, 404, "NOT_FOUND", "not found")
}

func (f *fakeAPI) importImage(w http.ResponseWriter, r *http.Request) {
	var b struct {
		Source struct {
			Type string `json:"type"`
			Ref  string `json:"ref"`
		} `json:"source"`
		Region string `json:"region_id"`
		Idle   int    `json:"idle_expiry_seconds"`
	}
	if !body(w, r, &b) {
		return
	}
	if b.Region != fakeRegion || b.Idle < 60 || b.Source.Type != "registry" {
		fail(w, 400, "BAD_REQUEST", "region '"+b.Region+"' is too broad for an image; name a narrower region")
		return
	}
	f.seq++
	i := &fakeImage{ref: b.Source.Ref, region: b.Region}
	i.ID, i.Status = "img_"+strconv.Itoa(f.seq), "pending"
	f.images = append(f.images, i)
	reply(w, 202, i.image)
}

func (f *fakeAPI) getImage(w http.ResponseWriter, r *http.Request) {
	for _, i := range f.images {
		if i.ID == r.PathValue("id") {
			switch {
			case i.Status == "pending":
				i.Status = "building"
			case strings.HasPrefix(i.ref, "missing"):
				i.Status, i.Error = "failed", "the image build could not be prepared"
			default:
				i.Status = "ready"
			}
			reply(w, 200, i.image)
			return
		}
	}
	fail(w, 404, "IMAGE_NOT_FOUND", "image not found")
}

func (f *fakeAPI) deleteImage(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	for _, s := range f.sandboxes {
		if s.image != id {
			continue
		}
		switch s.Status {
		case "deleted":
		case "deleting":
			fail(w, 409, "SANDBOX_TRANSITION_IN_PROGRESS", "a sandbox of it is being deleted")
			return
		default:
			fail(w, 409, "CONFLICT", "a sandbox still uses the image")
			return
		}
	}
	n := len(f.images)
	f.images = slices.DeleteFunc(f.images, func(i *fakeImage) bool { return i.ID == id })
	if len(f.images) == n {
		fail(w, 404, "IMAGE_NOT_FOUND", "image not found")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// endProcs ends every process of a sandbox, as a stop does. The caller holds
// the fake's mu.
func (s *fakeSandbox) endProcs() {
	for _, p := range s.procs {
		p.kill()
	}
	s.procs, s.systemd = nil, time.Time{}
}

func (p *fakeProc) kill() {
	p.cancel()
	_ = p.stdin.CloseWithError(errors.New("killed"))
}

func (p *fakeProc) isEnded() bool { p.mu.Lock(); defer p.mu.Unlock(); return p.ended }

// proc finds a process by its ID, or a live one by its name.
func (f *fakeAPI) proc(s *fakeSandbox, id string) *fakeProc {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, p := range s.procs {
		if p.id == id || p.name != "" && p.name == id && !p.isEnded() {
			return p
		}
	}
	return nil
}

func (f *fakeAPI) startProc(w http.ResponseWriter, r *http.Request, s *fakeSandbox) {
	var b processSpec
	if !body(w, r, &b) {
		return
	}
	if b.Name != "" && f.proc(s, b.Name) != nil {
		fail(w, 409, "NAME_CONFLICT", "a live process is named "+b.Name)
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	stdin, feed := io.Pipe()
	f.mu.Lock()
	f.seq++
	p := &fakeProc{id: "proc-" + strconv.Itoa(f.seq), name: b.Name, cancel: cancel, stdin: feed, retain: f.retain}
	p.cond = sync.NewCond(&p.mu)
	s.procs = append(s.procs, p)
	f.mu.Unlock()
	if b.Stdin != "open" {
		_ = feed.Close()
	}
	go func() {
		code, err := f.runProc(ctx, s, b, stdin, fakeChannel{p, "stdout"}, fakeChannel{p, "stderr"})
		_ = stdin.CloseWithError(io.ErrClosedPipe)
		if err != nil && ctx.Err() == nil {
			_, _ = fakeChannel{p, "stderr"}.Write([]byte("fake daytona: " + err.Error()))
			code = 127
		}
		p.mu.Lock()
		p.ended, p.code = true, code
		if ctx.Err() != nil {
			p.signal = "SIGKILL"
		}
		p.cond.Broadcast()
		p.mu.Unlock()
		cancel()
	}()
	reply(w, 201, p.record())
}

func (p *fakeProc) record() map[string]any {
	p.mu.Lock()
	defer p.mu.Unlock()
	rec := map[string]any{"id": p.id, "name": p.name, "state": "running", "exitCode": nil, "reason": nil, "signal": nil}
	if p.ended {
		rec["state"], rec["reason"] = "terminal", "exited"
		if p.signal != "" {
			rec["reason"], rec["signal"] = "signaled", p.signal
		} else {
			rec["exitCode"] = p.code
		}
	}
	return rec
}

// fakeChannel keeps what a process writes, and drops the oldest past retain,
// never holding up the process.
type fakeChannel struct {
	p    *fakeProc
	name string
}

func (c fakeChannel) Write(b []byte) (int, error) {
	p := c.p
	p.mu.Lock()
	defer p.mu.Unlock()
	p.frames = append(p.frames, fakeFrame{c.name, slices.Clone(b)})
	p.kept += len(b)
	for p.kept > p.retain {
		p.kept -= len(p.frames[0].b)
		p.frames = p.frames[1:]
		p.first++
	}
	p.cond.Broadcast()
	return len(b), nil
}

func (f *fakeAPI) getProc(w http.ResponseWriter, r *http.Request, s *fakeSandbox) {
	p := f.proc(s, r.PathValue("pid"))
	if p == nil {
		fail(w, 404, "PROCESS_NOT_FOUND", "no such process")
		return
	}
	reply(w, 200, p.record())
}

// procLogs answers a process's kept output, or streams it from a cursor until
// the process ends, with a warning where what it would send is gone.
func (f *fakeAPI) procLogs(w http.ResponseWriter, r *http.Request, s *fakeSandbox) {
	p := f.proc(s, r.PathValue("pid"))
	if p == nil {
		fail(w, 404, "PROCESS_NOT_FOUND", "no such process")
		return
	}
	if r.URL.Query().Get("follow") != "true" {
		p.mu.Lock()
		defer p.mu.Unlock()
		frames := []map[string]string{}
		for _, fr := range p.frames {
			frames = append(frames, map[string]string{"channel": fr.channel, "data": string(fr.b)})
		}
		reply(w, 200, map[string]any{"frames": frames})
		return
	}
	f.mu.Lock()
	cut := f.cutEvery
	f.mu.Unlock()
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	out := w.(http.Flusher)
	out.Flush()
	stop := context.AfterFunc(r.Context(), func() { p.mu.Lock(); p.cond.Broadcast(); p.mu.Unlock() })
	defer stop()
	at := 0
	if last := r.Header.Get("Last-Event-ID"); last != "" {
		n, err := strconv.Atoi(last)
		if err != nil {
			return
		}
		at = n + 1
	}
	_, _ = io.WriteString(w, ": keepalive\n\n")
	for sent := 0; ; sent++ {
		p.mu.Lock()
		for at >= p.first+len(p.frames) && !p.ended && r.Context().Err() == nil {
			p.cond.Wait()
		}
		if r.Context().Err() != nil {
			p.mu.Unlock()
			return
		}
		lost := at < p.first
		if lost {
			at = p.first
		}
		var fr *fakeFrame
		if at < p.first+len(p.frames) {
			fr = &p.frames[at-p.first]
		}
		p.mu.Unlock()
		if lost {
			fmt.Fprintf(w, "event: warning\ndata: {\"message\":\"position evicted by log retention; resuming from firstAvailableCursor\"}\n\n")
		}
		if fr == nil {
			rec, err := json.Marshal(p.record())
			if err != nil {
				return
			}
			fmt.Fprintf(w, "event: state\ndata: %s\n\nevent: eof\ndata: {}\n\n", rec)
			return
		}
		fmt.Fprintf(w, "id: %d\nevent: log\ndata: {\"cursor\":\"%d\",\"channel\":%q,\"data\":%q}\n\n", at, at, fr.channel, base64.StdEncoding.EncodeToString(fr.b))
		out.Flush()
		at++
		if cut > 0 && sent+1 == cut {
			panic(http.ErrAbortHandler)
		}
	}
}

func (f *fakeAPI) procStdin(w http.ResponseWriter, r *http.Request, s *fakeSandbox) {
	p := f.proc(s, r.PathValue("pid"))
	if p == nil {
		fail(w, 404, "PROCESS_NOT_FOUND", "no such process")
		return
	}
	var b struct {
		Data     string `json:"data"`
		Encoding string `json:"encoding"`
		EOF      bool   `json:"eof"`
	}
	if !body(w, r, &b) {
		return
	}
	p.mu.Lock()
	ended, closed := p.ended, p.eof
	p.eof = p.eof || b.EOF
	p.mu.Unlock()
	if ended {
		fail(w, 409, "PROCESS_TERMINAL", "the process has ended")
		return
	}
	if closed {
		fail(w, 409, "STDIN_CLOSED", "stdin is closed")
		return
	}
	data := []byte(b.Data)
	if b.Encoding == "base64" {
		var err error
		if data, err = base64.StdEncoding.DecodeString(b.Data); err != nil {
			fail(w, 400, "BAD_REQUEST", err.Error())
			return
		}
	}
	if _, err := p.stdin.Write(data); err != nil && len(data) > 0 {
		fail(w, 409, "PROCESS_TERMINAL", "the process has ended")
		return
	}
	if b.EOF {
		_ = p.stdin.Close()
	}
	reply(w, 200, map[string]any{"written": len(data)})
}

func (f *fakeAPI) procSignal(w http.ResponseWriter, r *http.Request, s *fakeSandbox) {
	p := f.proc(s, r.PathValue("pid"))
	switch {
	case p == nil:
		fail(w, 404, "PROCESS_NOT_FOUND", "no such process")
		return
	case p.isEnded():
		fail(w, 409, "PROCESS_TERMINAL", "the process has ended")
		return
	}
	p.kill()
	reply(w, 200, p.record())
}

func isScript(argv []string, text string) bool {
	return len(argv) >= 4 && argv[0] == "sh" && argv[1] == "-c" && argv[2] == text
}

// systemdLag is how long the fake's systemd takes to run once launched.
const systemdLag = 100 * time.Millisecond

// runProc plays what the driver runs in a guest: its own scripts in Go, since
// they need root and namespaces, and any command that enters systemd's
// namespaces as a process of this host, under the sandbox's root.
func (f *fakeAPI) runProc(ctx context.Context, s *fakeSandbox, b processSpec, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	argv := b.Argv
	switch {
	case isScript(argv, ensureScript):
		f.mu.Lock()
		defer f.mu.Unlock()
		for _, i := range f.images {
			if i.ID == s.image && i.ref == fakeUnsystemd {
				_, _ = io.WriteString(stderr, "the base has no /lib/systemd/systemd, and no apt-get to install it")
				return 3, nil
			}
		}
		if s.policy.Desired != nil && s.policy.Desired.BlockAll {
			_, _ = io.WriteString(stderr, "apt: the mirror is not reachable through the fence")
			return 3, nil
		}
		return 0, os.WriteFile(filepath.Join(s.root, "systemd"), nil, 0o600)
	case isScript(argv, haltScript):
		f.mu.Lock()
		defer f.mu.Unlock()
		for _, p := range s.procs {
			if p.name == systemdProcess {
				p.kill()
			}
		}
		s.systemd = time.Time{}
		return 0, nil
	case isScript(argv, systemdScript):
		return f.runSystemd(ctx, s, argv[4], argv[5], stdout)
	case !isScript(argv, enterScript) || len(argv) < 7:
		return 0, fmt.Errorf("a command that enters no namespace: %q", argv)
	}
	f.mu.Lock()
	up := !s.systemd.IsZero() && time.Now().After(s.systemd)
	root := s.root
	f.mu.Unlock()
	if !up {
		_, _ = io.WriteString(stderr, "systemd is not running in the guest")
		return 125, nil
	}
	_, _ = io.WriteString(stdout, enteredMarker)
	dir, user, argv := argv[4], argv[5], argv[6:]
	if user == "nobody-here" {
		_, _ = io.WriteString(stderr, "runuser: user nobody-here does not exist")
		return 1, nil
	}
	if code, ok := copyin.Play(root, argv, stdin, stdout, stderr); ok {
		return code, nil
	}
	switch {
	case isScript(argv, infoScript):
		hostname, err := os.ReadFile(filepath.Join(root, "hostname"))
		_, _ = fmt.Fprintf(stdout, "%s\n%s\n", map[string]string{"amd64": "x86_64", "arm64": "aarch64"}[runtime.GOARCH], strings.TrimSpace(string(hostname)))
		return 0, err
	case slices.Equal(argv, []string{"systemctl", "poweroff"}):
		// systemdScript resets the machine: Daytona reads it running for a
		// while yet, then stopped.
		f.mu.Lock()
		defer f.mu.Unlock()
		s.next, s.systemd = []string{"running", "stopped"}, time.Time{}
		if f.mutePowerOff {
			// The guest is gone before the command's end is sent.
			f.mu.Unlock()
			<-ctx.Done()
			f.mu.Lock()
		}
		return 0, nil
	case isScript(argv, systemdStateScript):
		_, _ = io.WriteString(stdout, "running\n")
		return 0, nil
	}
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...) //nolint:gosec // G204: the test's own commands
	cmd.Dir = guest.Resolve(root, dir)
	cmd.Env = append(os.Environ(), guest.RootEnv+"="+root)
	for k, v := range b.Env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	cmd.WaitDelay = 2 * time.Second
	in, err := cmd.StdinPipe()
	if err != nil {
		return 0, err
	}
	if err := cmd.Start(); err != nil {
		return 0, err
	}
	go func() {
		_, _ = io.Copy(in, stdin)
		_ = in.Close()
	}()
	err = cmd.Wait()
	if exit, ok := errors.AsType[*exec.ExitError](err); ok {
		return exit.ExitCode(), nil
	}
	return 0, err
}

// runSystemd plays systemdScript: an identity of its own at a sandbox's first
// boot, then systemd until it is killed.
func (f *fakeAPI) runSystemd(ctx context.Context, s *fakeSandbox, id, name string, stdout io.Writer) (int, error) {
	f.mu.Lock()
	if f.noSystemd || !exists(filepath.Join(s.root, "systemd")) {
		f.mu.Unlock()
		return 127, nil
	}
	if own, _ := os.ReadFile(filepath.Join(s.root, "sandbox")); string(own) != id {
		for file, text := range map[string]string{"sandbox": id, "hostname": name, "machine-id": strings.ToLower(rand.Text())} {
			if err := os.WriteFile(filepath.Join(s.root, file), []byte(text), 0o600); err != nil {
				f.mu.Unlock()
				return 1, err
			}
		}
	}
	s.systemd = time.Now().Add(systemdLag)
	f.mu.Unlock()
	_, _ = io.WriteString(stdout, "systemd runs\n")
	<-ctx.Done()
	return 0, nil
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// made are the sandboxes and images the fake still has.
func (f *fakeAPI) made() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var left []string
	for _, s := range f.sandboxes {
		if live(s.sandbox) {
			left = append(left, "sandbox "+s.Name+" ("+s.Status+")")
		}
	}
	for _, i := range f.images {
		left = append(left, "image "+i.ref)
	}
	return left
}
