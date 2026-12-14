package daytona

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/discobox-ai/vm/pkg/machine"
)

// reportLimit bounds each thing a report reads.
const reportLimit = 30 * time.Second

// Report is, while the sandbox runs, a machine.ComponentGuestInit for
// systemdProcess, the toolbox's process that runs systemd: the toolbox's
// record of it, what it wrote, and systemd's own state. Any other sandbox's
// report is empty.
func (d *Driver) Report(ctx context.Context, inst machine.Instance) (machine.Report, error) {
	sb, err := d.sandboxOf(ctx, inst)
	if err != nil {
		return machine.Report{}, found(inst.Name, err)
	}
	if sb.Status != "running" {
		return machine.Report{}, nil
	}
	m := d.newMachine(sb, inst.Name)
	c := machine.Component{Kind: machine.ComponentGuestInit, Name: systemdProcess}

	path := processPath(systemdProcess)
	record := machine.Detail{Name: "state", Source: "GET " + path, MediaType: "application/json"}
	var raw json.RawMessage
	readCtx, cancel := context.WithTimeout(ctx, reportLimit)
	defer cancel()
	recordErr := m.box.call(readCtx, http.MethodGet, path, nil, &raw)
	if recordErr != nil {
		record.MediaType, record.Error = "text/plain", recordErr.Error()
	} else {
		record.Text = string(raw)
	}
	c.Details = append(c.Details, record)

	// A name is a live process's alone, so a launcher that ended has no
	// record to read.
	if recordErr == nil {
		logs := machine.Detail{Name: "logs", Source: "GET " + path + "/logs", MediaType: "text/plain"}
		var page struct {
			Frames []struct {
				Data string `json:"data"`
			} `json:"frames"`
		}
		if err := m.box.call(readCtx, http.MethodGet, path+"/logs", nil, &page); err != nil {
			logs.Error = err.Error()
		}
		var text strings.Builder
		for _, f := range page.Frames {
			text.WriteString(f.Data)
		}
		logs.Text = tail(text.String())
		c.Details = append(c.Details, logs)
	}

	units := machine.Detail{Name: "systemd", Source: "systemctl", MediaType: "text/plain"}
	var stdout, stderr bytes.Buffer
	_, err = machine.Run(readCtx, m, machine.ExecRequest{Argv: script(systemdStateScript)}, nil, &stdout, &stderr)
	if err != nil {
		units.Error = err.Error()
	}
	units.Text = tail(stdout.String() + stderr.String())
	c.Details = append(c.Details, units)
	if ctx.Err() != nil {
		return machine.Report{}, ctx.Err()
	}

	state, _, _ := strings.Cut(strings.TrimSpace(stdout.String()), "\n")
	switch {
	case recordErr != nil && isNotFound(recordErr):
		c.Health, c.Summary = machine.HealthDown, "the toolbox runs no "+systemdProcess+", so nothing runs systemd"
	case err != nil:
		c.Health, c.Summary = machine.HealthUnknown, "systemd could not be asked: "+err.Error()
	case state == "running":
		c.Health, c.Summary = machine.HealthOK, "systemd is running"
	case state == "":
		c.Health, c.Summary = machine.HealthUnknown, "systemd said nothing of its state"
	default:
		c.Health, c.Summary = machine.HealthDegraded, fmt.Sprintf("systemd is %s", state)
	}
	return machine.Report{Components: []machine.Component{c}}, nil
}

// systemdStateScript says systemd's state, then the units that failed.
const systemdStateScript = `systemctl is-system-running; systemctl --failed --no-legend --plain --no-pager`

// tail is the end of text a detail may hold, from its first whole line.
func tail(text string) string {
	if len(text) <= machine.ReportDetailLimit {
		return strings.ToValidUTF8(text, "")
	}
	text = text[len(text)-machine.ReportDetailLimit:]
	if _, rest, ok := strings.Cut(text, "\n"); ok {
		text = rest
	}
	return strings.ToValidUTF8(text, "")
}
