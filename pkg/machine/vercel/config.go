package vercel

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/discobox-ai/vm/pkg/machine"
)

const (
	// APIKeyEnv is the key the command line calls Vercel with.
	APIKeyEnv = "VERCEL_API_KEY" //nolint:gosec // G101: an environment variable's name, not a credential
	// RegionEnv is where the command line reads Config.Region from.
	RegionEnv = "VERCEL_REGION"
	// TeamIDEnv is where the command line reads Config.TeamID from.
	TeamIDEnv = "VERCEL_TEAM_ID"
	// ProjectIDEnv is where the command line reads Config.ProjectID from.
	ProjectIDEnv = "VERCEL_PROJECT_ID"
	// SessionMinutesEnv is where the command line reads
	// Config.SessionMinutes from.
	SessionMinutesEnv = "VERCEL_SESSION_MINUTES"
	// BaseURLEnv is where the command line reads Config.BaseURL from.
	BaseURLEnv = "VERCEL_BASE_URL"

	defaultBaseURL = "https://api.vercel.com"
	// apiHost is defaultBaseURL's HOST:PORT, the one host the key is sent
	// to where no baseUrl is configured.
	apiHost = "api.vercel.com:443"
	// defaultSessionMinutes is the longest session of Vercel's Hobby plan,
	// and so one every plan takes.
	defaultSessionMinutes = 45
	// maxSessionMinutes is the longest session of any plan (a day).
	maxSessionMinutes = 24 * 60
)

// regions are the regions Vercel makes a sandbox in, as its API listed
// them in refusing another (Dec 13, 2026). Vercel may add one, so the
// driver leaves the check of a region to Vercel, and refuses only what
// can't be one.
var regions = []string{"iad1", "sfo1", "cle1", "cdg1", "fra1", "arn1", "sin1", "pdx1", "lhr1", "icn1", "bom1", "cpt1", "dub1", "gru1", "hkg1", "syd1", "yul1", "hnd1", "kix1"}

// Config is the vercel driver's configuration (machine.Config.DriverConfig,
// ADR 26-11-11-215).
type Config struct {
	// Region is the Vercel region a sandbox runs in, such as iad1. It is
	// required, as every remote driver's is, and scopes the pool: it is in
	// each sandbox's name and tag, so a driver sees its own region's VMs
	// alone. A snapshot is its region's, so a copy is made there too.
	Region string `json:"region,omitempty"`
	// TeamID is the team the project is in (team_...): every call names it.
	TeamID string `json:"teamId,omitempty"`
	// ProjectID is the project the sandboxes are in (prj_...).
	ProjectID string `json:"projectId,omitempty"`
	// SessionMinutes is how long a VM runs before Vercel stops it: 0 is
	// defaultSessionMinutes.
	SessionMinutes int `json:"sessionMinutes,omitempty"`
	// BaseURL is an API in place of Vercel's, for a test. It is sent the
	// key.
	BaseURL string `json:"baseUrl,omitempty"`
}

// session is the longest a VM runs before Vercel stops it.
func (c Config) session() time.Duration {
	if c.SessionMinutes == 0 {
		return defaultSessionMinutes * time.Minute
	}
	return time.Duration(c.SessionMinutes) * time.Minute
}

// Definition describes the vercel driver and its configuration.
func Definition() machine.Definition {
	return machine.Definition{
		Description: "Linux VMs as Vercel Sandbox's Firecracker microVMs, in the cloud, from any host.",
		// Create sizes the sandbox (vCPUs, and 2 GiB of memory for each).
		Sizes: true,
		// No Format: Vercel pulls from its own registry alone (VCR), so an
		// embedder's image of another registry is none it can run.
		Base: &machine.ConfigField{Label: "Base", Type: machine.ConfigString, Env: machine.BaseEnv, Placeholder: "vcr.vercel.com/vercel/sandbox/arch:latest",
			Description: "The image a fresh VM runs, from Vercel's container registry; empty is Vercel's default image."},
		ConfigFields: []machine.ConfigField{
			{Key: "region", Label: "Region", Type: machine.ConfigString, Env: RegionEnv, Required: true, Placeholder: regions[0],
				Description: "The Vercel region the driver's sandboxes run in, such as iad1 or fra1."},
			{Key: "teamId", Label: "Team ID", Type: machine.ConfigString, Env: TeamIDEnv, Required: true, Placeholder: "team_...",
				Description: "The Vercel team the project is in, from the team's settings."},
			{Key: "projectId", Label: "Project ID", Type: machine.ConfigString, Env: ProjectIDEnv, Required: true, Placeholder: "prj_...",
				Description: "The Vercel project the driver's sandboxes are in, from the project's settings."},
			{Key: "sessionMinutes", Label: "Session Minutes", Type: machine.ConfigNumber, Env: SessionMinutesEnv, Default: "45",
				Description: "How long a VM runs after a start before Vercel stops it, keeping its disk: at most 45 on the Hobby plan and 1440 on a paid one."},
			{Key: "baseUrl", Label: "Base URL", Type: machine.ConfigString, Env: BaseURLEnv, Advanced: true, Privileged: true,
				Description: "An API's URL in place of Vercel's, for a test; it is sent the key."},
		},
		Secrets: []machine.SecretField{{
			Key: "apiKey", Label: "API Key", Type: machine.ConfigSecret, Env: []string{APIKeyEnv}, Placeholder: "vcp_...",
			Description: "A Vercel access token that reaches the team, from the Vercel account's settings.",
			Sends: []machine.SecretSend{
				{Endpoint: "baseUrl", Hosts: []string{apiHost}, Protocol: machine.SendHTTPS, Path: "/",
					Header: "Authorization", ValuePrefix: "Bearer "},
			},
		}},
	}
}

func decode(config json.RawMessage) (Config, error) {
	cfg, err := machine.DecodeConfig[Config]("vercel", config)
	if err != nil {
		return cfg, err
	}
	for _, f := range []struct{ key, value, what string }{
		{"region", cfg.Region, "the Vercel region the driver's sandboxes run in, such as iad1"},
		{"teamId", cfg.TeamID, "the Vercel team the project is in (team_...)"},
		{"projectId", cfg.ProjectID, "the Vercel project the driver's sandboxes are in (prj_...)"},
	} {
		if f.value == "" {
			return cfg, fmt.Errorf("vercel: configuration: %s is required: %s", f.key, f.what)
		}
	}
	// The region is in every sandbox's name and tag, where a hyphen or a
	// slash would make two regions' pools read as one.
	if strings.IndexFunc(cfg.Region, func(r rune) bool { return (r < 'a' || r > 'z') && (r < '0' || r > '9') }) >= 0 || len(cfg.Region) > 16 {
		return cfg, fmt.Errorf("vercel: configuration: region %q is no Vercel region, which is letters and digits (%s)", cfg.Region, strings.Join(regions, ", "))
	}
	if cfg.SessionMinutes < 0 || cfg.SessionMinutes > maxSessionMinutes {
		return cfg, fmt.Errorf("vercel: configuration: sessionMinutes is %d, and Vercel's longest session is %d", cfg.SessionMinutes, maxSessionMinutes)
	}
	if cfg.BaseURL != "" {
		return cfg, machine.CheckKeyURL("vercel", "baseUrl", cfg.BaseURL)
	}
	return cfg, nil
}

// Validate checks the vercel driver's configuration.
func Validate(config json.RawMessage) error {
	_, err := decode(config)
	return err
}
