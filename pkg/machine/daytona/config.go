package daytona

import (
	"encoding/json"
	"errors"
	"fmt"

	"github.com/discobox-ai/vm/pkg/machine"
)

const (
	// APIKeyEnv is the key the command line calls Daytona with.
	APIKeyEnv = "DAYTONA_API_KEY" //nolint:gosec // G101: an environment variable's name, not a credential
	// RegionEnv is where the command line reads Config.Region from.
	RegionEnv = "DAYTONA_REGION"
	// BaseURLEnv is where the command line reads Config.BaseURL from.
	BaseURLEnv = "DAYTONA_BASE_URL"

	// apiHost is Daytona's control plane, for every region.
	apiHost = "api.daytona.com"
)

// Config is the daytona driver's configuration (machine.Config.DriverConfig,
// ADR 26-11-11-215).
type Config struct {
	// Region is where the driver makes sandboxes: a place (us-east-ash-1)
	// or a group Daytona picks one from (us). It is required, as every
	// remote driver's is, so where a VM is billed is never a default that
	// changed. A pool's VMs are listed in it alone: a driver of another
	// region has another set, unless one region is inside the other.
	Region string `json:"region,omitempty"`
	// BaseURL is a control plane in place of Daytona's, for a test. It is
	// sent the key.
	BaseURL string `json:"baseUrl,omitempty"`
}

// Definition describes the daytona driver and its configuration.
func Definition() machine.Definition {
	return machine.Definition{
		Description: "Linux VMs as Daytona's persistent sandboxes, in the cloud, from any host.",
		// Create sizes the sandbox (cores_max, memory_max_mib).
		Sizes: true,
		Base: &machine.ConfigField{Label: "Base", Type: machine.ConfigString, Env: machine.BaseEnv, Format: machine.OCIImage, Placeholder: "debian:sid",
			Description: "The public OCI image a fresh VM runs, or the ID of an image in the project (img_...); empty is Daytona's default image."},
		ConfigFields: []machine.ConfigField{
			{Key: "region", Label: "Region", Type: machine.ConfigString, Env: RegionEnv, Required: true, Placeholder: "us",
				Description: "The Daytona region new VMs are made in: one place, such as us-east-ash-1, or a group Daytona picks one from, such as us, us-east, eu or earth."},
			{Key: "baseUrl", Label: "Base URL", Type: machine.ConfigString, Env: BaseURLEnv, Advanced: true, Privileged: true,
				Description: "A control plane's URL in place of Daytona's, for a test; it is sent the key."},
		},
		Secrets: []machine.SecretField{{
			Key: "apiKey", Label: "API Key", Type: machine.ConfigSecret, Env: []string{APIKeyEnv}, Placeholder: "dtn_...",
			Description: "A Daytona project API key, from the Daytona dashboard.",
			Sends: []machine.SecretSend{
				// Every control plane call's bearer (api.call). The toolbox
				// in a guest is sent a token of that sandbox's, never this.
				{Endpoint: "baseUrl", Hosts: []string{apiHost + ":443"}, Protocol: machine.SendHTTPS, Path: "/",
					Header: "Authorization", ValuePrefix: "Bearer "},
			},
		}},
	}
}

func decode(config json.RawMessage) (Config, error) {
	cfg, err := machine.DecodeConfig[Config]("daytona", config)
	if err != nil {
		return cfg, err
	}
	if cfg.Region == "" {
		return cfg, errors.New("daytona: configuration: region is required: the Daytona region new VMs are made in, such as us or us-east-ash-1")
	}
	for _, r := range cfg.Region {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-' {
			// The value is not quoted: a key pasted here would be shown.
			return cfg, fmt.Errorf("daytona: configuration: region: not a region's ID, which is lowercase letters, digits and hyphens")
		}
	}
	if cfg.BaseURL != "" {
		return cfg, machine.CheckKeyURL("daytona", "baseUrl", cfg.BaseURL)
	}
	return cfg, nil
}

// Validate checks the daytona driver's configuration.
func Validate(config json.RawMessage) error {
	_, err := decode(config)
	return err
}
