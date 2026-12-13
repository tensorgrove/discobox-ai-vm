package vercel

import (
	"archive/tar"
	"bytes"
	"crypto/rand"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/discobox-ai/vm/pkg/machine"
)

func readFile(t *testing.T, dir, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Error(err)
	}
	return string(b)
}

// gatewayFails answers the first n requests of a method and a path's end
// 502, once the fake has done them (done) or before.
func (f *fakeAPI) gatewayFails(method, suffix string, n int, done bool) {
	var left atomic.Int64
	left.Store(int64(n))
	hook := func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != method || !strings.HasSuffix(r.URL.Path, suffix) || left.Add(-1) < 0 {
			return false
		}
		fail(w, http.StatusBadGateway, "bad_gateway", "502 Bad Gateway")
		return true
	}
	if done {
		f.failing(nil, hook)
	} else {
		f.failing(hook, nil)
	}
}

// TestACreateThatMayHaveHappenedLeavesNothing: a create a gateway failed
// after Vercel made the sandbox is ErrUnavailable, and removes it.
func TestACreateThatMayHaveHappenedLeavesNothing(t *testing.T) {
	quick(t)
	for _, done := range []bool{true, false} {
		f := newFakeAPI(t)
		d := f.driver(t, "p", "")
		f.gatewayFails(http.MethodPost, "/v4/sandboxes", 1, done)
		if _, err := d.Create(t.Context(), machine.InstanceSpec{Name: "a"}); !errors.Is(err, machine.ErrUnavailable) {
			t.Fatalf("create: %v, want ErrUnavailable", err)
		}
		if names := f.names(); len(names) != 0 {
			t.Errorf("the create (done: %t) left %v", done, names)
		}
	}
}

// TestAFailedCreateLeavesNothing: a base that can run no systemd, or an
// image Vercel has none of, fails the create, which removes what it made.
func TestAFailedCreateLeavesNothing(t *testing.T) {
	quick(t)
	f := newFakeAPI(t)
	for base, want := range map[string]string{"alpine": "no /lib/systemd/systemd", "nosuch": "Image not found"} {
		if _, err := f.driver(t, "p", base).Create(t.Context(), machine.InstanceSpec{Name: "a"}); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("a VM of %s: %v, want %q", base, err, want)
		}
	}
	if names := f.names(); len(names) != 0 {
		t.Errorf("the creates left %v", names)
	}
}

// TestTheConcurrencyLimitIsErrCapacity: Vercel's refusal of one more
// running sandbox, for a create and for a start.
func TestTheConcurrencyLimitIsErrCapacity(t *testing.T) {
	quick(t)
	f := newFakeAPI(t)
	d := f.driver(t, "p", "")
	inst := created(t, d, machine.InstanceSpec{Name: "a"})
	f.failing(func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodPost && r.URL.Query().Get("resume") != "true" {
			return false
		}
		fail(w, http.StatusTooManyRequests, "too_many_sandboxes", "The concurrency limit has been exceeded.")
		return true
	}, nil)
	if _, err := d.Create(t.Context(), machine.InstanceSpec{Name: "b"}); !errors.Is(err, machine.ErrCapacity) {
		t.Errorf("create: %v, want ErrCapacity", err)
	}
	if _, err := d.Start(t.Context(), inst, machine.BootOptions{}); !errors.Is(err, machine.ErrCapacity) {
		t.Errorf("start: %v, want ErrCapacity", err)
	}
}

// TestAFailedStartIsTakenBack: a start whose systemd does not launch stops
// the sandbox it started.
func TestAFailedStartIsTakenBack(t *testing.T) {
	quick(t)
	f := newFakeAPI(t)
	d := f.driver(t, "p", "")
	inst := created(t, d, machine.InstanceSpec{Name: "a"})
	f.failing(func(w http.ResponseWriter, r *http.Request) bool {
		if !strings.HasSuffix(r.URL.Path, "/cmd") {
			return false
		}
		fail(w, http.StatusBadRequest, "bad_request", "no commands today")
		return true
	}, nil)
	if _, err := d.Start(t.Context(), inst, machine.BootOptions{}); err == nil || !strings.Contains(err.Error(), "no commands today") {
		t.Fatalf("start: %v", err)
	}
	f.failing(nil, nil)
	if state, err := d.State(t.Context(), inst); err != nil || state != machine.StateStopped {
		t.Errorf("the VM is %s, %v, want stopped", state, err)
	}
}

// TestADeleteAndAStopThatAGatewayFailed: each is done though a gateway failed it,
// after it was done or before.
func TestADeleteAndAStopThatAGatewayFailed(t *testing.T) {
	for _, done := range []bool{true, false} {
		f, d, inst := startedVM(t)
		ctx := t.Context()
		m, err := d.Attach(ctx, inst)
		if err != nil {
			t.Fatal(err)
		}
		f.gatewayFails(http.MethodPost, "/stop", 1, done)
		if err := m.Shutdown(ctx, false); err != nil {
			t.Errorf("stop (done: %t): %v", done, err)
		}
		if state, err := d.State(ctx, inst); err != nil || state != machine.StateStopped {
			t.Errorf("the VM is %s, %v, want stopped", state, err)
		}
		f.failing(nil, nil)
		f.gatewayFails(http.MethodDelete, "", 1, done)
		if err := d.Destroy(ctx, inst); err != nil {
			t.Errorf("destroy (done: %t): %v", done, err)
		}
		if names := f.names(); len(names) != 0 {
			t.Errorf("the destroy left %v", names)
		}
	}
}

// TestASessionThatEndedWrongFailsTheStop: Vercel did not keep the disk, and
// the stop says so.
func TestASessionThatEndedWrongFailsTheStop(t *testing.T) {
	f, d, inst := startedVM(t)
	m, err := d.Attach(t.Context(), inst)
	if err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	err = f.end(f.sandboxes[inst.ID], statusFailed)
	f.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Kill(t.Context()); err == nil || !strings.Contains(err.Error(), "failed") {
		t.Errorf("kill: %v, want the session's end named", err)
	}
	select {
	case <-m.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("the machine was never done")
	}
}

// TestACutStreamIsPickedUp: a command whose stream Vercel cuts, and whose
// logs it cuts once more, gives its output whole and once, and its exit
// code.
func TestACutStreamIsPickedUp(t *testing.T) {
	f, d, inst := startedVM(t)
	f.mu.Lock()
	f.cutEvery, f.cutAfter, f.cutLogs = 1, 10*time.Millisecond, true
	f.mu.Unlock()
	m, err := d.Attach(t.Context(), inst)
	if err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	code, err := machine.Run(t.Context(), m, machine.ExecRequest{Argv: []string{"sh", "-c", `for i in 1 2 3 4 5 6; do echo "out $i"; echo "err $i" >&2; sleep 0.02; done; exit 7`}}, nil, &out, &errOut)
	if err != nil || code != 7 {
		t.Fatalf("exit %d, %v", code, err)
	}
	for name, c := range map[string]string{"out": out.String(), "err": errOut.String()} {
		want := ""
		for _, i := range "123456" {
			want += name + " " + string(i) + "\n"
		}
		if c != want {
			t.Errorf("std%s is %q, want %q", name, c, want)
		}
	}
}

// TestACommandWhoseEndIsUnknownIsUnavailable: one whose stream broke, and
// whose logs a gateway fails for good, or whose VM stopped under it, did
// not fail: how it ended is not known.
func TestACommandWhoseEndIsUnknownIsUnavailable(t *testing.T) {
	for name, after := range map[string]func(*fakeAPI, string){
		"the logs are gone": func(f *fakeAPI, _ string) { f.gatewayFails(http.MethodGet, "/logs", 1000, false) },
		"the VM stopped": func(f *fakeAPI, id string) {
			f.mu.Lock()
			defer f.mu.Unlock()
			_ = f.end(f.sandboxes[id], statusStopped)
		},
	} {
		f, d, inst := startedVM(t)
		f.mu.Lock()
		f.cutEvery, f.cutAfter = 1, 200*time.Millisecond
		f.mu.Unlock()
		m, err := d.Attach(t.Context(), inst)
		if err != nil {
			t.Fatal(err)
		}
		p, err := m.Exec(t.Context(), machine.ExecRequest{Argv: []string{"sleep", "30"}})
		if err != nil {
			t.Fatal(err)
		}
		after(f, inst.ID)
		if _, err := p.Wait(nil, nil); !errors.Is(err, machine.ErrUnavailable) {
			t.Errorf("%s: %v, want ErrUnavailable", name, err)
		}
		f.failing(nil, nil)
		if err := p.Close(); err != nil {
			t.Errorf("%s: close: %v", name, err)
		}
	}
}

// TestStdinIsWrittenOnce: a chunk whose call was not answered, or was
// answered late, goes again at its offset and is read once.
func TestStdinIsWrittenOnce(t *testing.T) {
	f, d, inst := startedVM(t)
	f.mu.Lock()
	f.slowStdin = true
	f.mu.Unlock()
	f.gatewayFails(http.MethodPost, "/stdin", 2, false)
	m, err := d.Attach(t.Context(), inst)
	if err != nil {
		t.Fatal(err)
	}
	in := make([]byte, 3*stdinChunk+5)
	_, _ = rand.Read(in)
	var out bytes.Buffer
	if code, err := machine.Run(t.Context(), m, machine.ExecRequest{Argv: []string{"cat"}}, bytes.NewReader(in), &out, nil); err != nil || code != 0 {
		t.Fatalf("exit %d, %v", code, err)
	}
	if !bytes.Equal(out.Bytes(), in) {
		t.Errorf("%d bytes came back of %d, or others", out.Len(), len(in))
	}
}

// TestStdinThatDoesNotArriveFailsTheProcess: a command that did not get all
// its stdin is killed, not left to take what it got for the whole.
func TestStdinThatDoesNotArriveFailsTheProcess(t *testing.T) {
	f, d, inst := startedVM(t)
	f.gatewayFails(http.MethodPost, "/stdin", 1000, false)
	m, err := d.Attach(t.Context(), inst)
	if err != nil {
		t.Fatal(err)
	}
	p, err := m.Exec(t.Context(), machine.ExecRequest{Argv: []string{"cat"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.Write([]byte("half")); !errors.Is(err, machine.ErrUnavailable) {
		t.Errorf("write: %v, want ErrUnavailable", err)
	}
	if code, err := p.Wait(nil, nil); !errors.Is(err, machine.ErrUnavailable) {
		t.Errorf("wait: %d, %v, want ErrUnavailable", code, err)
	}
}

// TestAStagedCopyOutlivesA502: a copy in of more than two parts, one of
// whose commands' start a gateway failed, comes in whole.
func TestAStagedCopyOutlivesA502(t *testing.T) {
	f, d, inst := startedVM(t)
	m, err := d.Attach(t.Context(), inst)
	if err != nil {
		t.Fatal(err)
	}
	data := make([]byte, 2*machine.CopyPart+100)
	_, _ = rand.Read(data)
	var in bytes.Buffer
	tw := tar.NewWriter(&in)
	if err := tw.WriteHeader(&tar.Header{Name: "big", Mode: 0o644, Size: int64(len(data)), Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	_, _ = tw.Write(data)
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int64
	f.failing(func(w http.ResponseWriter, r *http.Request) bool {
		if !strings.HasSuffix(r.URL.Path, "/cmd") || calls.Add(1) != 3 {
			return false
		}
		fail(w, http.StatusBadGateway, "bad_gateway", "502 Bad Gateway")
		return true
	}, nil)
	if err := machine.CopyTo(t.Context(), d.Capabilities(), m, "/srv/in", &in); err != nil {
		t.Fatal(err)
	}
	if calls.Load() < 4 {
		t.Fatalf("the copy ran %d commands, so the 502 was never met", calls.Load())
	}
	f.mu.Lock()
	root := f.sandboxes[inst.ID].current.root
	f.mu.Unlock()
	if got := readFile(t, root, "srv/in/big"); got != string(data) {
		t.Errorf("the copy in the guest has %d bytes, or others, want the %d sent", len(got), len(data))
	}
}

// TestExecCloseSaysWhetherTheProcessIsGone: nil for one killed and one that
// exited, and the refusal of a kill, the same each time.
func TestExecCloseSaysWhetherTheProcessIsGone(t *testing.T) {
	f, d, inst := startedVM(t)
	m, err := d.Attach(t.Context(), inst)
	if err != nil {
		t.Fatal(err)
	}
	start := func(argv ...string) machine.Process {
		t.Helper()
		p, err := m.Exec(t.Context(), machine.ExecRequest{Argv: argv})
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	if err := start("sleep", "30").Close(); err != nil {
		t.Errorf("close of a running process: %v", err)
	}
	p := start("true")
	if code, err := p.Wait(io.Discard, io.Discard); err != nil || code != 0 {
		t.Fatalf("wait: %d, %v", code, err)
	}
	if err := p.Close(); err != nil {
		t.Errorf("close of one that exited: %v", err)
	}
	p = start("sleep", "30")
	f.failing(func(w http.ResponseWriter, r *http.Request) bool {
		if !strings.HasSuffix(r.URL.Path, "/cmd") {
			return false
		}
		fail(w, http.StatusBadRequest, "bad_request", "no kills today")
		return true
	}, nil)
	for range 2 {
		if err := p.Close(); err == nil || !strings.Contains(err.Error(), "no kills today") {
			t.Errorf("close: %v, want the refusal of the kill", err)
		}
	}
	f.failing(nil, nil)
}

// TestACommandOfAStoppedVMIsErrNotRunning: the session a machine holds has
// ended, whoever started the VM again.
func TestACommandOfAStoppedVMIsErrNotRunning(t *testing.T) {
	_, d, inst := startedVM(t)
	ctx := t.Context()
	m, err := d.Attach(ctx, inst)
	if err != nil {
		t.Fatal(err)
	}
	other, err := d.Attach(ctx, inst)
	if err != nil {
		t.Fatal(err)
	}
	if err := other.Kill(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Start(ctx, inst, machine.BootOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Exec(ctx, machine.ExecRequest{Argv: []string{"true"}}); !errors.Is(err, machine.ErrNotRunning) {
		t.Errorf("exec in the session before: %v, want ErrNotRunning", err)
	}
	if err := m.Shutdown(ctx, false); err != nil {
		t.Errorf("stop of the session before: %v", err)
	}
	if state, err := d.State(ctx, inst); err != nil || state != machine.StateRunning {
		t.Errorf("the VM is %s, %v, want running", state, err)
	}
}

// TestAListingThatDoesNotEndIsAnError: a cursor that comes back is no last
// page.
func TestAListingThatDoesNotEndIsAnError(t *testing.T) {
	f := newFakeAPI(t)
	d := f.driver(t, "p", "")
	f.failing(func(w http.ResponseWriter, _ *http.Request) bool {
		reply(w, http.StatusOK, map[string]any{"sandboxes": []any{}, "pagination": map[string]any{"count": 0, "next": "again"}})
		return true
	}, nil)
	if _, err := d.Instances(t.Context()); err == nil || !strings.Contains(err.Error(), "does not end") {
		t.Errorf("a listing that loops: %v", err)
	}
}

// TestUnavailable: a 502, 503 and 504 are ErrUnavailable, a 500 and a 429
// not, and a 401 and a 403 are ErrUnauthorized, from every read.
func TestUnavailable(t *testing.T) {
	f := newFakeAPI(t)
	d := f.driver(t, "p", "")
	for status, want := range map[int]error{
		http.StatusBadGateway: machine.ErrUnavailable, http.StatusServiceUnavailable: machine.ErrUnavailable, http.StatusGatewayTimeout: machine.ErrUnavailable,
		http.StatusInternalServerError: nil, http.StatusTooManyRequests: nil,
		http.StatusUnauthorized: machine.ErrUnauthorized, http.StatusForbidden: machine.ErrUnauthorized,
	} {
		f.failing(func(w http.ResponseWriter, _ *http.Request) bool {
			fail(w, status, "code", "not now")
			return true
		}, nil)
		_, one := d.Instance(t.Context(), "a")
		_, all := d.Instances(t.Context())
		for _, err := range []error{one, all} {
			if err == nil || errors.Is(err, machine.ErrUnavailable) != errors.Is(want, machine.ErrUnavailable) || errors.Is(err, machine.ErrUnauthorized) != errors.Is(want, machine.ErrUnauthorized) {
				t.Errorf("a %d: %v, want %v", status, err, want)
			}
		}
	}
}

// TestAnAnswerThatNeverComes: a stop, a read, a resume and a delete that
// Vercel does and never answers cost a wait of seconds, not the longest a
// call may take, and the call succeeds.
func TestAnAnswerThatNeverComes(t *testing.T) {
	read, again := readLimit, againLimit
	readLimit, againLimit = 300*time.Millisecond, 300*time.Millisecond
	t.Cleanup(func() { readLimit, againLimit = read, again })
	for name, is := range map[string]func(*http.Request) bool{
		"the stop": func(r *http.Request) bool { return strings.HasSuffix(r.URL.Path, "/stop") },
		"a session's read": func(r *http.Request) bool {
			return r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v2/sandboxes/sessions/")
		},
		"a sandbox's read": func(r *http.Request) bool { return r.URL.Query().Get("resume") == "false" },
		"the resume":       func(r *http.Request) bool { return r.URL.Query().Get("resume") == "true" },
		"the delete":       func(r *http.Request) bool { return r.Method == http.MethodDelete },
		"the listing":      func(r *http.Request) bool { return r.URL.Path == "/v2/sandboxes" },
	} {
		f, d, inst := startedVM(t)
		ctx := t.Context()
		m, err := d.Attach(ctx, inst)
		if err != nil {
			t.Fatal(err)
		}
		var left atomic.Int64
		left.Store(1)
		f.mu.Lock()
		f.silent = func(r *http.Request) bool { return is(r) && left.Add(-1) == 0 }
		f.mu.Unlock()
		began := time.Now()
		if err := m.Shutdown(ctx, false); err != nil {
			t.Errorf("%s: stop: %v", name, err)
		}
		if _, err := d.Start(ctx, inst, machine.BootOptions{}); err != nil {
			t.Errorf("%s: start: %v", name, err)
		}
		if err := d.Destroy(ctx, inst); err != nil {
			t.Errorf("%s: destroy: %v", name, err)
		}
		if left.Load() > 0 {
			t.Errorf("%s: never asked", name)
		}
		if took := time.Since(began); took > 30*time.Second {
			t.Errorf("%s: took %s", name, took)
		}
	}
}
