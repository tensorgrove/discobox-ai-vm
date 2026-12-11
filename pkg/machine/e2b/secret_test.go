package e2b

import (
	"bytes"
	"context"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/discobox-ai/vm/pkg/machine"
)

// TestTheKeyGoesWhereTheDefinitionSays drives the driver against the fake
// through a create, an exec, a commit, a copy and a destroy, and checks that
// every request that carried the key did so only as machine.SecretSends
// says (at api.<domain>, in X-API-Key), and that every request to a
// sandbox's envd carried that sandbox's own token, never the key.
func TestTheKeyGoesWhereTheDefinitionSays(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the fake E2B's guests run on the host")
	}
	f := newFakeE2B(t)
	d := f.driver(t, "keys")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "vm", Start: &machine.BootOptions{}})
	if err != nil {
		t.Fatal(err)
	}
	m, err := d.Attach(ctx, inst)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if _, err := machine.Run(ctx, m, machine.ExecRequest{Argv: []string{"true"}}, nil, &out, &out); err != nil {
		t.Fatal(err)
	}
	if err := m.Shutdown(ctx, false); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Commit(ctx, inst); err != nil {
		t.Fatal(err)
	}
	cp, err := d.Create(ctx, machine.InstanceSpec{Name: "cp", From: &inst})
	if err != nil {
		t.Fatal(err)
	}
	for _, i := range []machine.Instance{cp, inst} {
		if err := d.Destroy(ctx, i); err != nil {
			t.Fatal(err)
		}
	}
	f.mu.Lock()
	seen := f.seen
	f.mu.Unlock()
	envd := 0
	for _, r := range seen {
		switch {
		case r.host == "api."+fakeDomain:
			if r.key != fakeKey {
				t.Errorf("%s%s: X-API-Key %q, want the key", r.host, r.path, r.key)
			}
		case r.key != "":
			t.Errorf("%s%s carried the key", r.host, r.path)
		case strings.HasPrefix(r.host, "49983-"):
			envd++
			if r.token == "" || r.token == fakeKey {
				t.Errorf("%s%s: no sandbox token of its own", r.host, r.path)
			}
		}
	}
	if envd == 0 {
		t.Error("no request reached a sandbox's envd")
	}
}
