package vercel

import (
	"bytes"
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/discobox-ai/vm/pkg/machine"
)

// reportWait bounds a report's command, so a guest that does not answer
// holds no caller.
var reportWait = 30 * time.Second

// systemdName names the component: the script that runs systemd.
const systemdName = "disco-vm-systemd"

// Report is, while the sandbox runs, a machine.ComponentGuestInit for
// systemd (ADR 26-12-10-732): whether it runs, its console since it
// started, and the last one's, which says why that ended. They are read by a
// command outside systemd's namespaces (reportScript), so they answer once
// systemd has exited. A stopped sandbox's report is empty: it runs nothing.
func (d *Driver) Report(ctx context.Context, inst machine.Instance) (machine.Report, error) {
	v, err := d.sandboxOf(ctx, inst)
	if err != nil {
		return machine.Report{}, err
	}
	if v.Sandbox.Status != statusRunning {
		return machine.Report{}, nil
	}
	component := d.api.systemdComponent(ctx, v.Session.ID)
	// A caller that gave up has no report: its own cancellation is not the
	// guest's health.
	if err := ctx.Err(); err != nil {
		return machine.Report{}, err
	}
	return machine.Report{Components: []machine.Component{component}}, nil
}

func (a *api) systemdComponent(ctx context.Context, session string) machine.Component {
	ctx, cancel := context.WithTimeout(ctx, reportWait)
	defer cancel()
	c := machine.Component{Kind: machine.ComponentGuestInit, Name: systemdName}
	state := machine.Detail{Name: "process", Source: "a command in the guest, outside systemd's namespaces"}
	// One byte past the bound, so tail sees that a log was cut.
	code, out, stderr, err := a.run(ctx, session, reportScript, strconv.Itoa(machine.ReportDetailLimit+1))
	parts := bytes.SplitN(out, []byte{0}, 3)
	if err == nil && (code != 0 || len(parts) != 3) {
		err = fmt.Errorf("exit %d: %s", code, bytes.TrimSpace(stderr))
	}
	if err != nil {
		state.Error = err.Error()
		c.Health, c.Summary = machine.HealthUnknown, "the guest could not be asked whether systemd runs: "+err.Error()
		c.Details = []machine.Detail{state}
		return c
	}
	state.MediaType, state.Text = "text/plain", string(bytes.TrimSpace(parts[0]))
	log := func(name, file string, b []byte) machine.Detail {
		// The logs hold systemd's console, which may hold anything.
		b = bytes.ReplaceAll(b, []byte{0}, nil)
		return machine.Detail{Name: name, Source: file, MediaType: "text/plain", Text: string(tail(b))}
	}
	c.Details = []machine.Detail{state, log("logs", systemdLog, parts[1])}
	if len(parts[2]) > 0 {
		c.Details = append(c.Details, log("previous-logs", systemdLog+".1", parts[2]))
	}
	if state.Text == "running" {
		c.Health, c.Summary = machine.HealthOK, "systemd runs in the guest"
	} else {
		c.Health, c.Summary = machine.HealthDown, "systemd does not run in the guest, so no guest operation does"
	}
	return c
}

// tail is b's last machine.ReportDetailLimit bytes: b cut there starts
// after its first newline, so every line it has is whole, and is valid
// UTF-8.
func tail(b []byte) []byte {
	if len(b) <= machine.ReportDetailLimit {
		return bytes.ToValidUTF8(b, nil)
	}
	b = b[len(b)-machine.ReportDetailLimit:]
	if i := bytes.IndexByte(b, '\n'); i >= 0 {
		b = b[i+1:]
	}
	return bytes.ToValidUTF8(b, nil)
}
