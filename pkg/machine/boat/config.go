package boat

import (
	"encoding/json"

	"github.com/discobox-ai/vm/pkg/machine"
)

const (
	// APIKeyEnv is the key the command line calls Boat with.
	APIKeyEnv = "BOAT_API_KEY" //nolint:gosec // G101: an environment variable's name, not a credential
	// BaseURLEnv is where the command line reads Config.BaseURL from.
	BaseURLEnv = "BOAT_BASE_URL"
	// defaultBaseURL is Boat's API, below which apiPath is.
	defaultBaseURL = "https://boat.dev"
	// apiHost is defaultBaseURL's HOST:PORT, the one host the key is sent
	// to where no baseUrl is configured.
	apiHost = "boat.dev:443"
	// apiPath is where the API is on its host: every call is below it.
	apiPath = "/api/v1"
)

// Config is the boat driver's configuration (machine.Config.DriverConfig).
// Boat has no regions to choose from, so it names none (DESIGN.md).
type Config struct {
	// BaseURL is an API in place of Boat's, for a test. It is sent the
	// key.
	BaseURL string `json:"baseUrl,omitempty"`
}

// Definition describes the boat driver and its configuration.
func Definition() machine.Definition {
	return machine.Definition{
		Description: "Linux VMs as Boat's sandboxes, in the cloud, from any host.",
		// Create picks the sandbox type of the size asked for (sizes).
		Sizes: true,
		Base: &machine.ConfigField{Label: "Base", Type: machine.ConfigString, Env: machine.BaseEnv,
			Description: "The name, or share code, of the saved Boat snapshot a fresh VM is made from; empty is Boat's own image, Ubuntu 24.04."},
		ConfigFields: []machine.ConfigField{
			{Key: "baseUrl", Label: "Base URL", Type: machine.ConfigString, Env: BaseURLEnv, Advanced: true, Privileged: true,
				Description: "An API's URL in place of Boat's, without its /api/v1, for a test; it is sent the key."},
		},
		Secrets: []machine.SecretField{{
			Key: "apiKey", Label: "API Key", Type: machine.ConfigSecret, Env: []string{APIKeyEnv}, Placeholder: "boat_...",
			Description: "A Boat API key that can create, read, stop, resume, fork, delete and command sandboxes, and write their network policy; and host their ports, for a service's URL.",
			Sends: []machine.SecretSend{
				// Every API call's bearer (api.call). A guest is reached
				// over SSH with a key of the driver's own, never this one.
				{Endpoint: "baseUrl", Hosts: []string{apiHost}, Protocol: machine.SendHTTPS, Path: apiPath + "/",
					Header: "Authorization", ValuePrefix: "Bearer "},
			},
		}},
	}
}

func decode(config json.RawMessage) (Config, error) {
	cfg, err := machine.DecodeConfig[Config]("boat", config)
	if err != nil {
		return cfg, err
	}
	if cfg.BaseURL != "" {
		return cfg, machine.CheckKeyURL("boat", "baseUrl", cfg.BaseURL)
	}
	return cfg, nil
}

// Validate checks the boat driver's configuration.
func Validate(config json.RawMessage) error {
	_, err := decode(config)
	return err
}
