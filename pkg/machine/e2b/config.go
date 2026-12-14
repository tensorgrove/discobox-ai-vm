package e2b

import (
	"encoding/json"
	"fmt"
	"regexp"

	"github.com/discobox-ai/vm/pkg/machine"
)

const (
	// APIKeyEnv is the key the command line calls E2B with.
	APIKeyEnv = "E2B_API_KEY" //nolint:gosec // G101: an environment variable's name, not a credential
	// DomainEnv is where the command line reads Config.Domain from.
	DomainEnv = "E2B_DOMAIN"
	// BaseURLEnv is where the command line reads Config.BaseURL from.
	BaseURLEnv = "E2B_API_URL"

	defaultBaseURL = "https://api.e2b.app"
	defaultDomain  = "e2b.app"
	// defaultBase is E2B's public template: Debian 12 with systemd.
	defaultBase = "base"
)

// Config is the e2b driver's configuration (machine.Config.DriverConfig,
// ADR 26-11-11-215). E2B has no region to choose: a project is in one, which
// its key and its domain name.
type Config struct {
	// Domain is the domain below which each sandbox's ports are reached, at
	// <port>-<id>.<domain>. Each sandbox's own access token is sent to it.
	Domain string `json:"domain,omitempty"`
	// BaseURL is E2B's API. It is sent the key.
	BaseURL string `json:"baseUrl,omitempty"`
}

// Definition describes the e2b driver and its configuration.
func Definition() machine.Definition {
	return machine.Definition{
		Description: "Linux VMs as E2B's Firecracker sandboxes, in the cloud, from any host.",
		// A sandbox has its template's size: E2B refuses any other, even the
		// template's own, unless the team has resizable templates.
		Sizes: false,
		Base: &machine.ConfigField{Label: "Base", Type: machine.ConfigString, Env: machine.BaseEnv, Default: defaultBase, Placeholder: "my-template",
			Description: "The E2B template a fresh VM runs, by name or ID, which also sets its size; not an OCI image."},
		ConfigFields: []machine.ConfigField{
			{Key: "domain", Label: "Domain", Type: machine.ConfigString, Env: DomainEnv, Default: defaultDomain, Advanced: true, Privileged: true,
				Description: "The domain E2B serves the project's sandboxes at; it is sent each sandbox's access token."},
			{Key: "baseUrl", Label: "API URL", Type: machine.ConfigString, Env: BaseURLEnv, Default: defaultBaseURL, Advanced: true, Privileged: true,
				Description: "E2B's API, for a project in another region or a test; it is sent the key."},
		},
		Secrets: []machine.SecretField{{
			Key: "apiKey", Label: "API Key", Type: machine.ConfigSecret, Env: []string{APIKeyEnv}, Placeholder: "e2b_...",
			Description: "An E2B project API key, from the E2B dashboard.",
			Sends: []machine.SecretSend{
				// Every control plane call (api.call). A sandbox's envd is
				// called with that sandbox's own token, never the key.
				{Endpoint: "baseUrl", Protocol: machine.SendHTTPS, Path: "/", Header: "X-API-Key"},
			},
		}},
	}
}

var domainForm = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)+$`)

func decode(config json.RawMessage) (Config, error) {
	cfg, err := machine.DecodeConfig[Config]("e2b", config)
	if err != nil {
		return cfg, err
	}
	if cfg.Domain == "" {
		cfg.Domain = defaultDomain
	}
	if cfg.BaseURL == "" {
		cfg.BaseURL = defaultBaseURL
	}
	if !domainForm.MatchString(cfg.Domain) {
		return cfg, fmt.Errorf("e2b: configuration: domain %q is not a domain name", cfg.Domain)
	}
	return cfg, machine.CheckKeyURL("e2b", "baseUrl", cfg.BaseURL)
}

// Validate checks the e2b driver's configuration.
func Validate(config json.RawMessage) error {
	_, err := decode(config)
	return err
}
