package boat

import (
	"context"
	"encoding/json"
	"errors"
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
// request carried the key only as machine.SecretSends says: at its host,
// below its path, in its header after its prefix; that no request's body,
// so nothing sent to a guest, held it; and that the dialer made every
// connection, to the API and to the guest's SSH server alone.
func TestTheKeyGoesWhereTheDefinitionSays(t *testing.T) {
	f := newFakeAPI(t)
	config := json.RawMessage(`{"baseUrl":"` + f.srv.URL + `"}`)
	sends, err := machine.SecretSends("boat", config)
	if err != nil {
		t.Fatal(err)
	}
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
	d, err := New(machine.Config{Pool: "p", DriverConfig: config, Keys: machine.StaticKey(machine.Key{Secret: fakeKey}), Dial: dial})
	if err != nil {
		t.Fatal(err)
	}
	d.poll = 0
	ctx := testContext(t)
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "a", Start: &machine.BootOptions{}})
	if err != nil {
		t.Fatal(err)
	}
	if code := run(t, d, inst, "true"); code != 0 {
		t.Fatalf("exec: %d", code)
	}
	if _, err := d.Service(ctx, inst); err != nil {
		t.Fatal(err)
	}
	guest := f.only(t).vm.ln.Addr().String()
	if err := d.Destroy(ctx, inst); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, req := range f.requests {
		declared := false
		for _, s := range sends["apiKey"] {
			declared = declared || slices.Contains(s.Hosts, req.host) && strings.HasPrefix(req.path, s.Path) && req.auth == s.ValuePrefix+fakeKey
		}
		if !declared || strings.Contains(req.body, fakeKey) {
			t.Errorf("a request the definition does not declare: %s %s", req.host, req.path)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	api := strings.TrimPrefix(f.srv.URL, "http://")
	for _, addr := range dialed {
		if addr != api && addr != guest {
			t.Errorf("dialed %s, want only %s and the guest's %s", addr, api, guest)
		}
	}
	if !slices.Contains(dialed, api) || !slices.Contains(dialed, guest) {
		t.Errorf("the embedder's dialer dialed %v, want the API and the guest", dialed)
	}
}

// TestTheDefaultKeyGoesToBoatAlone checks that, with no baseUrl, the key is
// declared for Boat's API host alone, and that the driver calls it there.
func TestTheDefaultKeyGoesToBoatAlone(t *testing.T) {
	sends, err := machine.SecretSends("boat", nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(sends["apiKey"]) != 1 || !slices.Equal(sends["apiKey"][0].Hosts, []string{apiHost}) {
		t.Fatalf("the key is declared for %+v, want %s alone", sends["apiKey"], apiHost)
	}
	if a := newAPI(Config{}, nil, nil, 0); a.base != defaultBaseURL+apiPath {
		t.Fatalf("the driver calls %s, want %s", a.base, defaultBaseURL+apiPath)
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
	trap := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		caught = append(caught, r.URL.Path)
	}))
	t.Cleanup(trap.Close)
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, trap.URL+r.URL.Path, http.StatusTemporaryRedirect) //nolint:gosec // G710: the test redirects to its own trap on purpose
	}))
	t.Cleanup(redirect.Close)
	d, err := New(machine.Config{Pool: "p", DriverConfig: json.RawMessage(`{"baseUrl":"` + redirect.URL + `"}`),
		Keys: machine.StaticKey(machine.Key{Secret: fakeKey})})
	if err != nil {
		t.Fatal(err)
	}
	d.api.poll = 0
	if err := d.Check(testContext(t)); err == nil || !strings.Contains(err.Error(), "refused a redirect") || strings.Contains(err.Error(), fakeKey) {
		t.Fatalf("check through a redirect: %v, want the redirect refused", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(caught) > 0 {
		t.Fatalf("a redirect was followed: %q", caught)
	}
}

// TestNoKeyIsSaidBeforeAnyCall: with no key, or one Boat refuses, the error
// says which variable to set, or that the key was refused.
func TestNoKeyIsSaidBeforeAnyCall(t *testing.T) {
	f := newFakeAPI(t)
	config := json.RawMessage(`{"baseUrl":"` + f.srv.URL + `"}`)
	d, err := New(machine.Config{Pool: "p", DriverConfig: config})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Check(testContext(t)); err == nil || !strings.Contains(err.Error(), APIKeyEnv) {
		t.Fatalf("check with no key: %v, want %s named", err, APIKeyEnv)
	}
	if len(f.requests) > 0 {
		t.Fatalf("a call was made with no key: %v", f.requests[0].path)
	}
	d, err = New(machine.Config{Pool: "p", DriverConfig: config, Keys: machine.StaticKey(machine.Key{Secret: "boat_other"})})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Check(testContext(t)); !errors.Is(err, machine.ErrUnauthorized) || strings.Contains(err.Error(), "boat_other") {
		t.Fatalf("check with a key Boat refuses: %v, want ErrUnauthorized, and not the key", err)
	}
}
