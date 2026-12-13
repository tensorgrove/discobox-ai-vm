package vercel

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/discobox-ai/vm/pkg/machine"
)

// TestTheKeyGoesWhereTheDefinitionSays drives the driver through an
// embedder's dialer against the fake at a baseUrl, and checks that every
// request carried the key only as machine.SecretSends says, at its host,
// below its path, in its header after its prefix, that no command's
// arguments hold it, and that the dialer made every connection.
func TestTheKeyGoesWhereTheDefinitionSays(t *testing.T) {
	f := newFakeAPI(t)
	sends, err := machine.SecretSends("vercel", f.config("iad1"))
	if err != nil {
		t.Fatal(err)
	}
	host := strings.TrimPrefix(f.srv.URL, "http://")
	var (
		mu     sync.Mutex
		dialed []string
	)
	dial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		mu.Lock()
		dialed = append(dialed, addr)
		mu.Unlock()
		var d net.Dialer
		return d.DialContext(ctx, network, addr)
	}
	d, err := New(machine.Config{Pool: "p", DriverConfig: f.config("iad1"), Keys: machine.StaticKey(machine.Key{Secret: fakeKey}), Dial: dial})
	if err != nil {
		t.Fatal(err)
	}
	d.poll = 0
	ctx := t.Context()
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "a", Start: &machine.BootOptions{}})
	if err != nil {
		t.Fatal(err)
	}
	m, err := d.Attach(ctx, inst)
	if err != nil {
		t.Fatal(err)
	}
	if code, err := machine.Run(ctx, m, machine.ExecRequest{Argv: []string{"true"}, Env: []string{"SECRET=guests-own"}}, nil, nil, nil); err != nil || code != 0 {
		t.Fatalf("exec: %d, %v", code, err)
	}
	f.mu.Lock()
	for _, p := range f.sandboxes[inst.ID].current.procs {
		if args := strings.Join(p.body.Args, " "); strings.Contains(args, fakeKey) || strings.Contains(args, "guests-own") {
			t.Errorf("a command's arguments, which Vercel keeps, hold a secret: %q", args)
		}
	}
	f.mu.Unlock()
	if err := d.Destroy(ctx, inst); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, req := range f.requests {
		declared := false
		for _, s := range sends["apiKey"] {
			declared = declared || slices.ContainsFunc(s.Hosts, func(h string) bool { return strings.TrimSuffix(h, ":80") == req.host }) &&
				strings.HasPrefix(req.path, s.Path) && req.auth == s.ValuePrefix+fakeKey
		}
		if !declared {
			t.Errorf("a request the definition does not declare: %s %s %q", req.host, req.path, req.auth)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(dialed) == 0 || slices.ContainsFunc(dialed, func(a string) bool { return a != host }) {
		t.Errorf("the embedder's dialer dialed %v, want only %s", dialed, host)
	}
}

const testConfig = `{"region":"iad1","teamId":"team_t","projectId":"prj_p"}`

// TestTheDefaultKeyGoesToVercelAlone checks that, with no baseUrl, the key
// is declared for Vercel's API host alone, and that the driver calls it
// there.
func TestTheDefaultKeyGoesToVercelAlone(t *testing.T) {
	sends, err := machine.SecretSends("vercel", json.RawMessage(testConfig))
	if err != nil {
		t.Fatal(err)
	}
	if len(sends["apiKey"]) != 1 || !slices.Equal(sends["apiKey"][0].Hosts, []string{apiHost}) {
		t.Fatalf("the key is declared for %+v, want %s alone", sends["apiKey"], apiHost)
	}
	cfg, err := decode(json.RawMessage(testConfig))
	if err != nil {
		t.Fatal(err)
	}
	if a := newAPI(cfg, nil, nil); a.base != defaultBaseURL {
		t.Fatalf("the driver calls %s, want %s", a.base, defaultBaseURL)
	}
}

// TestNoKeyMakesNoCall: with no key the error names the variable, and
// nothing is asked of Vercel.
func TestNoKeyMakesNoCall(t *testing.T) {
	f := newFakeAPI(t)
	d, err := New(machine.Config{DriverConfig: f.config("iad1")})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Check(t.Context()); err == nil || !strings.Contains(err.Error(), APIKeyEnv) {
		t.Errorf("check with no key: %v", err)
	}
	if len(f.requests) != 0 {
		t.Errorf("it called Vercel: %+v", f.requests)
	}
}

// TestTheClientSpeaksHTTP1 checks the driver's client never speaks HTTP/2,
// over which one undrained output stream would hold up every call sharing
// its connection.
func TestTheClientSpeaksHTTP1(t *testing.T) {
	d, err := New(machine.Config{DriverConfig: json.RawMessage(testConfig)})
	if err != nil {
		t.Fatal(err)
	}
	tr, ok := d.api.http.Transport.(*http.Transport)
	if !ok || tr.ForceAttemptHTTP2 || tr.TLSNextProto == nil || len(tr.TLSNextProto) != 0 || !slices.Equal(tr.TLSClientConfig.NextProtos, []string{"http/1.1"}) {
		t.Fatalf("the client's transport may speak HTTP/2: %+v", tr)
	}
}

// TestNoRedirectCarriesTheKey: an API that answers with a redirect to the
// same hostname at another port, which Go's own policy would follow with
// Authorization, is not followed, and the call fails.
func TestNoRedirectCarriesTheKey(t *testing.T) {
	var (
		mu     sync.Mutex
		caught []string
	)
	trap := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		caught = append(caught, r.URL.Path)
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(trap.Close)
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, trap.URL+r.URL.Path, http.StatusTemporaryRedirect) //nolint:gosec // G710: the test redirects to its own trap on purpose
	}))
	t.Cleanup(redirect.Close)
	config := json.RawMessage(strings.TrimSuffix(testConfig, "}") + `,"baseUrl":"` + redirect.URL + `"}`)
	d, err := New(machine.Config{Pool: "p", DriverConfig: config, Keys: machine.StaticKey(machine.Key{Secret: fakeKey})})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Check(t.Context()); err == nil || !strings.Contains(err.Error(), "refused a redirect") {
		t.Errorf("check through a redirect: %v, want the redirect refused", err)
	}
	m := newMachine(d.api, "sbx_1", "a", 0)
	if _, err := m.Exec(t.Context(), machine.ExecRequest{Argv: []string{"true"}}); err == nil || !strings.Contains(err.Error(), "refused a redirect") {
		t.Errorf("exec through a redirect: %v, want the redirect refused", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(caught) > 0 {
		t.Errorf("a redirect was followed: %q", caught)
	}
}

// TestTheEmbeddersRootsAreTrusted: a driver whose embedder trusts a private
// CA reaches an API with a certificate of it, and one that does not, does
// not.
func TestTheEmbeddersRootsAreTrusted(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		reply(w, http.StatusOK, map[string]any{"sandboxes": []any{}, "pagination": map[string]any{"count": 0, "next": nil}})
	}))
	t.Cleanup(srv.Close)
	config := json.RawMessage(strings.TrimSuffix(testConfig, "}") + `,"baseUrl":"` + srv.URL + `"}`)
	roots := x509.NewCertPool()
	roots.AddCert(srv.Certificate())
	for _, trusted := range []bool{true, false} {
		cfg := machine.Config{Pool: "p", DriverConfig: config, Keys: machine.StaticKey(machine.Key{Secret: fakeKey})}
		if trusted {
			cfg.RootCAs = roots
		}
		d, err := New(cfg)
		if err != nil {
			t.Fatal(err)
		}
		if err := d.Check(t.Context()); (err == nil) != trusted {
			t.Errorf("check, the CA trusted: %t: %v", trusted, err)
		}
	}
}
