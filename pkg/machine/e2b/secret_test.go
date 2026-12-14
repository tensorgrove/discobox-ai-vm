package e2b

import (
	"errors"
	"strings"
	"testing"

	"github.com/discobox-ai/vm/pkg/machine"
)

// TestTheKeyGoesWhereTheDefinitionSays drives the driver against the fake
// and checks that the key went to the API's host alone, below its path, and
// that each sandbox's host was sent that sandbox's token and never the key.
func TestTheKeyGoesWhereTheDefinitionSays(t *testing.T) {
	f, d, inst, m := startedVM(t)
	ctx := t.Context()
	if code, err := machine.Run(ctx, m, machine.ExecRequest{Argv: []string{"cat"}}, strings.NewReader("x"), nil, nil); err != nil || code != 0 {
		t.Fatalf("exec: %d, %v", code, err)
	}
	if err := m.Shutdown(ctx, false); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Commit(ctx, inst); err != nil {
		t.Fatal(err)
	}
	if err := d.Destroy(ctx, inst); err != nil {
		t.Fatal(err)
	}
	sends, err := machine.SecretSends("e2b", f.config("p").DriverConfig)
	if err != nil {
		t.Fatal(err)
	}
	s := sends["apiKey"]
	if len(s) != 1 || len(s[0].Hosts) != 1 || s[0].Hosts[0] != "api."+fakeDomain+":443" || s[0].Header != "X-API-Key" {
		t.Fatalf("the key is declared for %+v", s)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	guest := 0
	for _, r := range f.requests {
		if r.host == "api."+fakeDomain {
			if r.key != fakeKey || r.token != "" || !strings.HasPrefix(r.path, s[0].Path) {
				t.Errorf("%s %s to the API: key %t, token %t", r.method, r.path, r.key == fakeKey, r.token != "")
			}
			continue
		}
		guest++
		if r.host != "49983-"+inst.ID+"."+fakeDomain || r.key != "" || r.token != f.sandboxes[inst.ID].token {
			t.Errorf("%s %s to %s: key %t, its token %t", r.method, r.path, r.host, r.key != "", r.token == f.sandboxes[inst.ID].token)
		}
	}
	if guest == 0 {
		t.Error("no request reached the sandbox")
	}
}

// TestNoKey and a wrong one are told apart from E2B being down.
func TestNoKey(t *testing.T) {
	f := newFakeAPI(t)
	cfg := f.config("p")
	for secret, want := range map[string]error{"": errNoKey, "e2b_wrong": machine.ErrUnauthorized} {
		cfg.Keys = machine.StaticKey(machine.Key{Secret: secret})
		d, err := New(cfg)
		if err != nil {
			t.Fatal(err)
		}
		if err := d.Check(t.Context()); !errors.Is(err, want) || strings.Contains(err.Error(), "e2b_wrong") {
			t.Errorf("a key of %d characters: %v, want %v", len(secret), err, want)
		}
	}
}

// TestConfig refuses a domain that is no name, and a key sent in the clear.
func TestConfig(t *testing.T) {
	for config, ok := range map[string]bool{
		``: true, `{}`: true, `{"domain":"e2b.example"}`: true,
		`{"domain":"e2b.example/x"}`: false, `{"domain":"a"}`: false, `{"baseUrl":"http://api.example.com"}`: false, `{"region":"us"}`: false,
	} {
		if err := Validate([]byte(config)); (err == nil) != ok {
			t.Errorf("%s: %v", config, err)
		}
	}
}
