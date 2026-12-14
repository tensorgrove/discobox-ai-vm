package daytona

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/discobox-ai/vm/pkg/machine"
)

// TestTheKeyGoesWhereTheDefinitionSays calls Daytona at a baseUrl through an
// embedder's dialer: the key arrives only as machine.SecretSends says, and
// the dialer makes every connection.
func TestTheKeyGoesWhereTheDefinitionSays(t *testing.T) {
	var (
		mu            sync.Mutex
		calls, dialed []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		calls = append(calls, r.Host+" "+r.URL.Path+" "+r.Header.Get("Authorization"))
		_, _ = w.Write([]byte(`{"regions":[{"id":"us"}],"sandboxes":[]}`))
	}))
	t.Cleanup(srv.Close)
	config := json.RawMessage(`{"region":"us","baseUrl":"` + srv.URL + `/v2"}`)
	sends, err := machine.SecretSends("daytona", config)
	if err != nil {
		t.Fatal(err)
	}
	send := sends["apiKey"][0]
	d, err := New(machine.Config{DriverConfig: config, Keys: machine.StaticKey(machine.Key{Secret: "the-real-key"}),
		Dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
			mu.Lock()
			dialed = append(dialed, addr)
			mu.Unlock()
			var nd net.Dialer
			return nd.DialContext(ctx, network, addr)
		}})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Check(t.Context()); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(calls) != 2 {
		t.Errorf("calls %q, want the regions and a search", calls)
	}
	for _, c := range calls {
		if !strings.HasPrefix(c, send.Hosts[0]+" "+send.Path) || !strings.HasSuffix(c, " "+send.ValuePrefix+"the-real-key") {
			t.Errorf("call %q, want %s%s with the key after %q", c, send.Hosts[0], send.Path, send.ValuePrefix)
		}
	}
	for _, a := range dialed {
		if a != send.Hosts[0] {
			t.Errorf("dialed %s, want %s", a, send.Hosts[0])
		}
	}
}

// TestTheToolboxNeverGetsTheKey: every call of a guest's toolbox carries a
// token of that sandbox's. The fake refuses the key there, and any other
// sandbox's token.
func TestTheToolboxNeverGetsTheKey(t *testing.T) {
	f := newFakeAPI(t)
	d := f.driver(t, "keys", "")
	m := startedVM(t, d, "vm")
	if code, err := machine.Run(t.Context(), m, machine.ExecRequest{Argv: []string{"true"}}, nil, nil, nil); err != nil || code != 0 {
		t.Fatalf("exec: %d %v", code, err)
	}
	// A token Daytona stopped taking is replaced, once.
	f.mu.Lock()
	s := f.sandboxes[0]
	s.tokens = nil
	f.mu.Unlock()
	if code, err := machine.Run(t.Context(), m, machine.ExecRequest{Argv: []string{"true"}}, nil, nil, nil); err != nil || code != 0 {
		t.Fatalf("exec with a token that ended: %d %v", code, err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(s.tokens) != 1 || s.tokens[0] == fakeKey {
		t.Errorf("%d tokens minted, want one more", len(s.tokens))
	}
}

// TestTheDialerCanRefuse: an embedder's dialer that refuses the control plane
// refuses the driver's call there.
func TestTheDialerCanRefuse(t *testing.T) {
	refused := errors.New("not a host this embedder lets the driver reach")
	d, err := New(machine.Config{Keys: machine.StaticKey(machine.Key{Secret: "k"}), DriverConfig: json.RawMessage(`{"region":"us"}`),
		Dial: func(context.Context, string, string) (net.Conn, error) { return nil, refused }})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Check(t.Context()); err == nil || !strings.Contains(err.Error(), refused.Error()) {
		t.Fatalf("Check through a refusing dialer: %v", err)
	}
}

// TestTheEmbeddersRootsAreTrusted: with a private CA in Config.RootCAs the
// driver reaches a server of it, and with none the system's roots refuse it.
func TestTheEmbeddersRootsAreTrusted(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"regions":[{"id":"us"}],"sandboxes":[]}`))
	}))
	t.Cleanup(srv.Close)
	roots := x509.NewCertPool()
	roots.AddCert(srv.Certificate())
	check := func(trusted *x509.CertPool) error {
		d, err := New(machine.Config{DriverConfig: json.RawMessage(`{"region":"us","baseUrl":"` + srv.URL + `"}`),
			Keys: machine.StaticKey(machine.Key{Secret: "k"}), RootCAs: trusted})
		if err != nil {
			t.Fatal(err)
		}
		return d.Check(t.Context())
	}
	if err := check(roots); err != nil {
		t.Fatalf("with the CA in RootCAs: %v", err)
	}
	if err := check(nil); err == nil || !strings.Contains(err.Error(), "tls: failed to verify certificate") {
		t.Fatalf("with no RootCAs: %v, want the system's roots to refuse the private CA", err)
	}
}

// TestRegion: a driver with none, or one that is no region's ID, is refused
// with no value quoted, since a key may be pasted there; and Check names the
// regions there are where Daytona has not the one asked for.
func TestRegion(t *testing.T) {
	for config, want := range map[string]string{``: "region is required", `{"region":"dtn_PASTED"}`: "not a region's ID"} { //nolint:gosec // G101: no credential
		if err := Validate(json.RawMessage(config)); err == nil || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "PASTED") {
			t.Errorf("%s: %v, want %q", config, err, want)
		}
	}
	f := newFakeAPI(t)
	d := f.driver(t, "regions", "")
	d.api.region = "mars"
	if err := d.Check(t.Context()); err == nil || !strings.Contains(err.Error(), "us-east-ash-1") {
		t.Errorf("Check of no region of Daytona's: %v", err)
	}
}

// TestErrors: what Daytona answers is the seam's error for it, and only what
// it could not serve is asked again.
func TestErrors(t *testing.T) {
	for _, c := range []struct {
		status int
		code   string
		want   error
		again  bool
	}{
		{401, "UNAUTHORIZED", machine.ErrUnauthorized, false},
		{403, "FORBIDDEN", machine.ErrUnauthorized, false},
		{429, "LIMIT_EXCEEDED", machine.ErrCapacity, false},
		{429, "RATE_LIMITED", nil, true},
		{502, "", machine.ErrUnavailable, true},
		{503, "SERVICE_UNAVAILABLE", machine.ErrUnavailable, true},
		{504, "", machine.ErrUnavailable, true},
		{500, "INTERNAL", nil, false},
		{409, "CONFLICT", nil, false},
	} {
		rec := httptest.NewRecorder()
		fail(rec, c.status, c.code, "said")
		err := answered(rec.Result())
		is := map[string]bool{}
		for _, e := range []error{machine.ErrUnauthorized, machine.ErrCapacity, machine.ErrUnavailable} {
			is[e.Error()] = errors.Is(err, e)
		}
		for e, got := range is {
			if want := c.want != nil && c.want.Error() == e; got != want {
				t.Errorf("%d %s is %v, want %v", c.status, c.code, err, c.want)
			}
		}
		if again(err) != c.again {
			t.Errorf("%d %s: asked again %v, want %v", c.status, c.code, again(err), c.again)
		}
	}
}

// TestNoKeyIsSaidOnce: a listing makes two calls at once, and both fail alike.
func TestNoKeyIsSaidOnce(t *testing.T) {
	t.Setenv(APIKeyEnv, "")
	d, err := New(machine.Config{DriverConfig: []byte(`{"region":"us"}`), Keys: machine.KeyFromEnv("daytona")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Instances(t.Context()); err == nil || strings.Count(err.Error(), APIKeyEnv) != 1 {
		t.Errorf("a listing without a key: %v, want %s named once", err, APIKeyEnv)
	}
}
