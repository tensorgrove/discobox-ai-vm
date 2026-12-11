package e2b

import (
	"encoding/json"
	"fmt"
	"net/url"

	"github.com/discobox-ai/vm/pkg/machine"
)

const (
	// APIKeyEnv is the key the command line calls E2B with.
	APIKeyEnv = "E2B_API_KEY" //nolint:gosec // G101: an environment variable's name, not a credential
	// BaseURLEnv is where the command line reads Config.BaseURL from.
	BaseURLEnv = "E2B_BASE_URL"
	// DomainEnv is where the command line reads Config.Domain from.
	DomainEnv = "E2B_DOMAIN"
	// defaultBaseURL is E2B's API, below which every path is.
	defaultBaseURL = "https://api.e2b.app"
	// apiHost is defaultBaseURL's HOST:PORT, the one host the key is sent
	// to where no baseUrl is configured.
	apiHost = "api.e2b.app:443"
	// defaultDomain is where a sandbox's own hosts are, when E2B names none
	// for it: envd at 49983-<id>.<domain>.
	defaultDomain = "e2b.app"
	// defaultTemplate is E2B's template a fresh VM runs where no base is
	// configured: Debian 12, systemd as PID 1.
	defaultTemplate = "base"
)

// Config is the e2b driver's configuration (machine.Config.DriverConfig,
// ADR 26-11-11-215).
type Config struct {
	// BaseURL is an API in place of E2B's, for a test. It is sent the key.
	BaseURL string `json:"baseUrl,omitempty"`
	// Domain is where sandboxes' hosts are when E2B names none, for a
	// test: e2b.app by default.
	Domain string `json:"domain,omitempty"`
}

// Definition describes the e2b driver and its configuration.
func Definition() machine.Definition {
	return machine.Definition{
		Description: "Linux VMs as E2B's Firecracker sandboxes, in the cloud, from any host.",
		Base: &machine.ConfigField{Label: "Base", Type: machine.ConfigString, Env: machine.BaseEnv, Placeholder: defaultTemplate,
			Description: "The E2B template a fresh VM runs, by ID or alias; empty is E2B's base template."},
		ConfigFields: []machine.ConfigField{
			{Key: "baseUrl", Label: "Base URL", Type: machine.ConfigString, Env: BaseURLEnv, Advanced: true, Privileged: true,
				Description: "An API's URL in place of E2B's, for a test; it is sent the key."},
			{Key: "domain", Label: "Domain", Type: machine.ConfigString, Env: DomainEnv, Advanced: true, Privileged: true,
				Description: "Where sandboxes' own hosts are when E2B names none, for a test; e2b.app by default."},
		},
		Secrets: []machine.SecretField{{
			Key: "apiKey", Label: "API Key", Type: machine.ConfigSecret, Env: []string{APIKeyEnv}, Placeholder: "e2b_...",
			Description: "An E2B API key, from the E2B dashboard.",
			Sends: []machine.SecretSend{
				// Every API call's X-API-Key (api.call), at baseUrl, or else
				// E2B's API. A sandbox's envd is called with the access token
				// E2B gives that sandbox alone, never with the key.
				{Endpoint: "baseUrl", Hosts: []string{apiHost}, Protocol: machine.SendHTTPS, Path: "/",
					Header: "X-API-Key"},
			},
		}},
	}
}

func decode(config json.RawMessage) (Config, error) {
	cfg, err := machine.DecodeConfig[Config]("e2b", config)
	if err != nil {
		return cfg, err
	}
	if cfg.BaseURL != "" {
		if err := machine.CheckKeyURL("e2b", "baseUrl", cfg.BaseURL); err != nil {
			return cfg, err
		}
	}
	if cfg.Domain != "" {
		if u, err := url.Parse("https://x." + cfg.Domain); err != nil || u.Host != "x."+cfg.Domain {
			return cfg, fmt.Errorf("e2b: configuration: domain %q is not a hostname", cfg.Domain)
		}
	}
	return cfg, nil
}

// Validate checks the e2b driver's configuration.
func Validate(config json.RawMessage) error {
	_, err := decode(config)
	return err
}
