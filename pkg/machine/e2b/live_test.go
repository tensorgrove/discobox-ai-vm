package e2b

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/discobox-ai/vm/internal/fsutil"
	"github.com/discobox-ai/vm/pkg/machine"
)

// The tests here hold what the shared suites don't ask, against E2B itself,
// each in a pool of its own that it leaves empty. They need E2B_API_KEY.

func livePool(t *testing.T) *Driver {
	t.Helper()
	d := liveDriver(t, "live-"+fsutil.RandomHex(4))
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), undoLimit)
		defer cancel()
		left, err := d.PoolResources(ctx)
		for _, r := range left {
			err = errors.Join(err, d.Destroy(ctx, machine.Instance{Name: r.Name}))
		}
		if err != nil {
			t.Errorf("pool %s may hold something still: %v", d.pool, err)
		}
	})
	return d
}

// sh runs a script as user and returns its exit code and output.
func sh(t *testing.T, m machine.Machine, user, script string) (int, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	var out bytes.Buffer
	code, err := machine.Run(ctx, m, machine.ExecRequest{Argv: []string{"bash", "-c", script}, User: user}, nil, &out, &out)
	if err != nil {
		t.Fatalf("%s: %v (%s)", script, err, out.String())
	}
	return code, strings.TrimSpace(out.String())
}

func wantOut(t *testing.T, m machine.Machine, script, want string) {
	t.Helper()
	if code, out := sh(t, m, "", script); out != want {
		t.Errorf("%s: %q (exit %d), want %q", script, out, code, want)
	}
}

// reaches prints ok where curl got any answer from a URL, else no.
func reaches(url string) string {
	return "curl -sS -o /dev/null -m 8 " + url + " 2>/dev/null && echo ok || echo no"
}

// TestLiveFence looks at each fence from inside the guest: E2B's resolver,
// which it opens on every port to a fence that names a host, is closed
// (edge.go), and a fence holds over a stop, a start, and a change.
func TestLiveFence(t *testing.T) {
	d := livePool(t)
	ctx := t.Context()
	allow := &machine.Egress{Allow: []string{"example.com"}}
	inst := create(t, d, machine.InstanceSpec{Name: "a", Egress: allow, Start: &machine.BootOptions{}})
	m, err := d.Attach(ctx, inst)
	if err != nil {
		t.Fatal(err)
	}
	named := func() {
		t.Helper()
		wantOut(t, m, reaches("https://example.com/"), "ok")
		wantOut(t, m, reaches("https://8.8.8.8/"), "no")
		wantOut(t, m, reaches("https://1.1.1.1/"), "no")
		wantOut(t, m, reaches("https://api.e2b.app/"), "no")
	}
	named()
	if err := m.Shutdown(ctx, false); err != nil {
		t.Fatal(err)
	}
	if m, err = d.Start(ctx, inst, machine.BootOptions{}); err != nil {
		t.Fatal(err)
	}
	named()
	if _, err := d.SetEgress(ctx, inst, machine.Egress{Allow: []string{"1.1.1.1"}}); err != nil {
		t.Fatal(err)
	}
	wantOut(t, m, reaches("https://1.1.1.1/"), "ok")
	wantOut(t, m, reaches("https://8.8.8.8/"), "no")
	wantOut(t, m, reaches("--resolve example.com:443:104.18.26.120 https://example.com/"), "no")
	if _, err := d.SetEgress(ctx, inst, machine.Egress{}); err != nil {
		t.Fatal(err)
	}
	wantOut(t, m, reaches("https://1.1.1.1/"), "no")
	wantOut(t, m, reaches("https://8.8.8.8/"), "no")
	// Its URL is not among what a fence replaces.
	if s, err := d.Service(ctx, inst); err != nil || s.IngressURL == "" {
		t.Errorf("the service after a change of fence: %+v, %v", s, err)
	}
}

// TestLiveGuest: users, the process group a kill ends, every byte through
// stdin and back, and a reader slower than the driver's own limit on silence.
func TestLiveGuest(t *testing.T) {
	d := livePool(t)
	ctx := t.Context()
	inst := create(t, d, machine.InstanceSpec{Name: "a", Start: &machine.BootOptions{}})
	m, err := d.Attach(ctx, inst)
	if err != nil {
		t.Fatal(err)
	}
	for user, want := range map[string]string{"": "root /root root", "user": "user /home/user user"} {
		if _, out := sh(t, m, user, `echo "$(id -un) $HOME $USER"`); out != want {
			t.Errorf("as %q: %q, want %q", user, out, want)
		}
	}
	if _, err := m.Exec(ctx, machine.ExecRequest{Argv: []string{"true"}, User: "nobody-here"}); err == nil {
		t.Error("ran as a user the guest does not have")
	}

	p, err := m.Exec(ctx, machine.ExecRequest{Argv: []string{"sh", "-c", "sleep 4242 & echo up; wait"}})
	if err != nil {
		t.Fatal(err)
	}
	r, w := io.Pipe()
	go func() { _, _ = p.Wait(w, nil) }()
	if _, err := r.Read(make([]byte, 8)); err != nil {
		t.Fatal(err)
	}
	wantOut(t, m, "pgrep -fc '^sleep 4242'", "1")
	if err := p.Close(); err != nil {
		t.Error(err)
	}
	wantOut(t, m, "pgrep -fc '^sleep 4242'", "0")

	in := make([]byte, stdinChunk+1000)
	_, _ = rand.Read(in)
	for i := range 256 {
		in[i] = byte(i)
	}
	var out bytes.Buffer
	if code, err := machine.Run(ctx, m, machine.ExecRequest{Argv: []string{"cat"}}, bytes.NewReader(in), &out, nil); err != nil || code != 0 || !bytes.Equal(out.Bytes(), in) {
		t.Errorf("cat of %d bytes: %d back, exit %d, %v", len(in), out.Len(), code, err)
	}

	n, slept := 0, false
	slow := writerFunc(func(b []byte) (int, error) {
		if !slept {
			time.Sleep(streamIdle + 10*time.Second)
			slept = true
		}
		n += len(b)
		return len(b), nil
	})
	code, err := machine.Run(ctx, m, machine.ExecRequest{Argv: []string{"head", "-c", "3000000", "/dev/zero"}}, nil, slow, nil)
	if err != nil || code != 0 || n != 3000000 {
		t.Errorf("a slow reader got %d bytes, exit %d, %v", n, code, err)
	}
}

// TestLiveStagedCopy copies in more than one part (machine.CopyPart), and
// leaves no stage.
func TestLiveStagedCopy(t *testing.T) {
	d := livePool(t)
	ctx := t.Context()
	inst := create(t, d, machine.InstanceSpec{Name: "a", Start: &machine.BootOptions{}})
	m, err := d.Attach(ctx, inst)
	if err != nil {
		t.Fatal(err)
	}
	data := make([]byte, machine.CopyPart+(1<<20))
	_, _ = rand.Read(data)
	var in bytes.Buffer
	tw := tar.NewWriter(&in)
	if err := tw.WriteHeader(&tar.Header{Name: "big", Mode: 0o644, Size: int64(len(data)), Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := machine.CopyTo(ctx, d.Capabilities(), m, "/srv/in", &in); err != nil {
		t.Fatal(err)
	}
	wantOut(t, m, "sha256sum /srv/in/big | cut -d' ' -f1", fmt.Sprintf("%x", sha256.Sum256(data)))
	wantOut(t, m, "find /var/tmp -name '*disco-vm*' | wc -l", "0")
}

// TestLivePoweroff: a guest that powered itself off, in order or at once,
// reads as stopped, and starts again with its disk.
func TestLivePoweroff(t *testing.T) {
	d := livePool(t)
	ctx := t.Context()
	inst := create(t, d, machine.InstanceSpec{Name: "a", Start: &machine.BootOptions{}})
	m, err := d.Attach(ctx, inst)
	if err != nil {
		t.Fatal(err)
	}
	for _, off := range []string{"systemctl poweroff", "poweroff -ff"} {
		_, boot := sh(t, m, "", "echo '"+off+"' >/srv/kept; sync; cat /proc/sys/kernel/random/boot_id")
		// Its stream may end with no word of the command.
		offCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		_, _ = machine.Run(offCtx, m, machine.ExecRequest{Argv: []string{"sh", "-c", "setsid sh -c 'sleep 1; " + off + "' >/dev/null 2>&1 </dev/null &"}}, nil, nil, nil)
		cancel()
		started := time.Now()
		for s := machine.StateRunning; s != machine.StateStopped; {
			if s, err = d.State(ctx, inst); err != nil {
				t.Fatal(err)
			}
			if time.Since(started) > 3*time.Minute {
				t.Fatalf("%s: still %s", off, s)
			}
		}
		t.Logf("%s: read stopped after %s", off, time.Since(started).Round(time.Second))
		started = time.Now()
		if m, err = d.Start(ctx, inst, machine.BootOptions{}); err != nil {
			t.Fatalf("start after %s: %v", off, err)
		}
		t.Logf("%s: started again in %s", off, time.Since(started).Round(time.Second))
		wantOut(t, m, "cat /srv/kept", off)
		if _, now := sh(t, m, "", "cat /proc/sys/kernel/random/boot_id"); now == boot {
			t.Errorf("%s: the same boot, %s", off, boot)
		}
	}
}

// TestLiveEndOfARun: a VM whose run reached its end is paused by E2B, and
// Start resumes it with what it ran. The run is cut to ten seconds.
func TestLiveEndOfARun(t *testing.T) {
	d := livePool(t)
	ctx := t.Context()
	inst := create(t, d, machine.InstanceSpec{Name: "a", Start: &machine.BootOptions{}})
	m, err := d.Attach(ctx, inst)
	if err != nil {
		t.Fatal(err)
	}
	// A child that holds the command's output, and how long that holds it.
	started := time.Now()
	_, out := sh(t, m, "", "sleep 20 & echo up")
	t.Logf("a command whose child of 20 s holds its output took %s: %q", time.Since(started).Round(time.Second), out)
	sh(t, m, "", "setsid sleep 4242 >/dev/null 2>&1 </dev/null &")
	if _, err := d.api.call(ctx, http.MethodPost, "/sandboxes/"+inst.ID+"/timeout", nil, map[string]int{"timeout": 10}, nil); err != nil {
		t.Fatal(err)
	}
	for started := time.Now(); ; {
		s, err := d.State(ctx, inst)
		if err != nil || s == machine.StateStopped {
			t.Fatalf("state %q, %v", s, err)
		}
		if s == machine.StatePaused {
			break
		}
		if time.Since(started) > 2*time.Minute {
			t.Fatal("still running")
		}
	}
	if m, err = d.Start(ctx, inst, machine.BootOptions{}); err != nil {
		t.Fatal(err)
	}
	wantOut(t, m, "pgrep -fc '^sleep 4242'", "1")
}

// TestLiveCommit: what the pool holds at each step, a machine ID of each
// VM's own, and a committed VM in use.
func TestLiveCommit(t *testing.T) {
	d := livePool(t)
	ctx := t.Context()
	holds := func(want ...string) {
		t.Helper()
		got, err := d.PoolResources(ctx)
		var kinds []string
		for _, r := range got {
			kinds = append(kinds, string(r.Kind)+" "+r.Name)
		}
		if err != nil || strings.Join(kinds, ", ") != strings.Join(want, ", ") {
			t.Errorf("the pool holds %q, %v, want %q", kinds, err, want)
		}
	}
	id := func(inst machine.Instance) string {
		t.Helper()
		m, err := d.Start(ctx, inst, machine.BootOptions{})
		if err != nil {
			t.Fatal(err)
		}
		_, out := sh(t, m, "", "cat /etc/machine-id")
		if err := m.Shutdown(ctx, false); err != nil {
			t.Fatal(err)
		}
		return out
	}
	a := create(t, d, machine.InstanceSpec{Name: "a"})
	first := id(a)
	if _, err := d.Commit(ctx, a); err != nil {
		t.Fatal(err)
	}
	holds("sandbox a", "snapshot a")
	started := time.Now()
	if _, err := d.Commit(ctx, a); err != nil {
		t.Fatal(err)
	}
	t.Logf("a commit asked again took %s", time.Since(started).Round(time.Second))
	holds("sandbox a", "snapshot a")
	b := create(t, d, machine.InstanceSpec{Name: "b", From: &a})
	if second := id(b); first == second || len(second) != 32 {
		t.Errorf("the machine IDs of a VM and its copy are %q and %q", first, second)
	}
	if err := d.Destroy(ctx, a); !errors.Is(err, machine.ErrInUse) {
		t.Errorf("destroy a VM in use: %v", err)
	}
	for _, inst := range []machine.Instance{b, a} {
		if err := d.Destroy(ctx, inst); err != nil {
			t.Fatal(err)
		}
	}
	holds()
}

// TestLiveURL: a URL reaches a service of the guest's addresses and none of
// its loopback's, and one asked off reaches neither.
func TestLiveURL(t *testing.T) {
	d := livePool(t)
	ctx := t.Context()
	serve := func(m machine.Machine) {
		t.Helper()
		sh(t, m, "", `echo served >/srv/index.html; cd /srv
for at in "7302 0.0.0.0" "7303 127.0.0.1"; do set -- $at; setsid python3 -m http.server "$1" --bind "$2" >/dev/null 2>&1 </dev/null & done
for i in $(seq 50); do curl -so /dev/null http://127.0.0.1:7302/ && curl -so /dev/null http://127.0.0.1:7303/ && break; sleep 0.2; done`)
	}
	get := func(url string) int {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	for name, off := range map[string]bool{"on": false, "off": true} {
		spec := machine.InstanceSpec{Name: name, Start: &machine.BootOptions{}}
		if off {
			spec.URLs.Ingress = machine.URLRequest{Mode: machine.URLOff, Strict: true}
		}
		inst := create(t, d, spec)
		m, err := d.Attach(ctx, inst)
		if err != nil {
			t.Fatal(err)
		}
		serve(m)
		s, err := d.Service(ctx, inst)
		if err != nil || (s.IngressURL == "") != off {
			t.Errorf("%s: %+v, %v", name, s, err)
		}
		want := http.StatusOK
		if off {
			want = http.StatusForbidden
		}
		if got := get("https://7302-" + inst.ID + "." + d.api.domain + "/"); got != want {
			t.Errorf("%s: port 7302 answers %d, want %d", name, got, want)
		}
		if got := get("https://7303-" + inst.ID + "." + d.api.domain + "/"); got == http.StatusOK {
			t.Errorf("%s: a service of the loopback alone is reached", name)
		}
	}
}
