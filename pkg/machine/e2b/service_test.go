package e2b

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"runtime"
	"testing"
	"time"

	"github.com/discobox-ai/vm/pkg/machine"
)

// TestServiceURLIsPublic holds that a VM's URL answers a request with no
// traffic token, on a team whose sandboxes are private by default, as the
// team the driver was checked on was (Dec 11, 2026), and through an egress
// change, and that a stopped VM has none.
func TestServiceURLIsPublic(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the fake E2B's guests run on the host")
	}
	f := newFakeE2B(t)
	d := f.driver(t, "svc")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "vm", Start: &machine.BootOptions{}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Destroy(context.Background(), inst) })
	if _, err := d.SetEgress(ctx, inst, machine.Egress{Allow: []string{"example.com"}}); err != nil {
		t.Fatal(err)
	}
	svc, err := d.Service(ctx, inst)
	if err != nil {
		t.Fatal(err)
	}
	if svc.IngressURL == "" || svc.PoolURL != svc.IngressURL || svc.Credential != nil {
		t.Fatalf("service %+v: want one URL, the ingress and the pool's, with no credential", svc)
	}
	client := &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, f.srv.Listener.Addr().String())
		},
		TLSClientConfig: &tls.Config{RootCAs: f.roots(t), MinVersion: tls.VersionTLS12},
	}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, svc.IngressURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	// 502: E2B's edge let the request through, and nothing listens.
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("GET %s with no token: %d, want 502 from a port nothing listens on", svc.IngressURL, resp.StatusCode)
	}
	m, err := d.Attach(ctx, inst)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Shutdown(ctx, false); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Service(ctx, inst); !errors.Is(err, machine.ErrNotRunning) {
		t.Fatalf("service of a stopped VM: %v, want ErrNotRunning", err)
	}
}
