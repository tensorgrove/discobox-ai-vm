package vercel

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestKillScriptEndsTheWholeCommand runs killScript on this host, against a
// command made as enterScript makes one: a leader of a session of its own
// with the token in its arguments, and what it started, one process in the
// background and one whose parent has died.
func TestKillScriptEndsTheWholeCommand(t *testing.T) {
	for _, tool := range []string{"sh", "setsid", "grep", "cat"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("the script needs %s", tool)
		}
	}
	token := newToken()
	half := len(token) / 2
	kill := func() (string, error) {
		out, err := exec.CommandContext(t.Context(), "sh", "-c", killScript, "sh", token[:half], token[half:]).CombinedOutput() //nolint:gosec // G204: the driver's own script
		return string(out), err
	}
	// The command prints the PIDs of what it starts.
	cmd := exec.CommandContext(t.Context(), "setsid", "sh", "-c", `sleep 301 & echo $!; sh -c 'sleep 302 & echo $!'; echo done; wait`, token) //nolint:gosec // G204: as above
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	// A process that is not the command's, named by half the token.
	other := exec.CommandContext(t.Context(), "sleep", "303")
	if err := errors.Join(cmd.Start(), other.Start()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = other.Process.Kill(); _ = other.Wait() })
	var said bytes.Buffer
	buf := make([]byte, 256)
	for !strings.Contains(said.String(), "done") {
		n, err := out.Read(buf)
		said.Write(buf[:n])
		if err != nil {
			t.Fatal(err)
		}
	}
	pids := strings.Fields(strings.TrimSuffix(strings.TrimSpace(said.String()), "done"))
	if len(pids) != 2 {
		t.Fatalf("the command started %q", said.String())
	}
	waited := make(chan error, 1)
	go func() { waited <- cmd.Wait() }()
	if out, err := kill(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	select {
	case <-waited:
	case <-time.After(10 * time.Second):
		t.Fatal("the command still runs, or its output is still held")
	}
	for _, pid := range pids {
		n, err := strconv.Atoi(pid)
		if err != nil {
			t.Fatal(err)
		}
		stat, rerr := os.ReadFile("/proc/" + pid + "/stat")
		if err := syscall.Kill(n, 0); err == nil && rerr == nil && !strings.Contains(string(stat), ") Z ") {
			t.Errorf("process %s of the command still runs: %s", pid, stat)
		}
	}
	if err := other.Process.Signal(syscall.Signal(0)); err != nil {
		t.Errorf("another process was killed: %v", err)
	}
	// One that has ended is no error.
	if out, err := kill(); err != nil {
		t.Errorf("a kill of nothing: %v: %s", err, out)
	}
}

// TestScriptsParse: sh reads every script the driver sends.
func TestScriptsParse(t *testing.T) {
	for name, text := range map[string]string{
		"systemd": systemdScript, "halt": haltScript, "prepare": prepareScript, "enter": enterScript, "kill": killScript, "report": reportScript,
	} {
		if out, err := exec.CommandContext(t.Context(), "sh", "-n", "-c", text).CombinedOutput(); err != nil { //nolint:gosec // G204: the driver's own scripts
			t.Errorf("%s: %v: %s", name, err, out)
		}
	}
}
