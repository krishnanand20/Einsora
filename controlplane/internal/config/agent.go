package config

import (
	"errors"
	"strings"

	"github.com/krishnanand20/einsora/controlplane/internal/domain"
)

// AgentFromEnv reads only host driver and logging settings. A remote agent never opens a
// business database, serves the public API, or chooses its own owner/region.
func AgentFromEnv(getenv func(string) string) (Config, error) {
	c, err := FromEnv(func(k string) string {
		switch k {
		case "EINSORA_CLUSTER_BACKEND":
			return "agent"
		case "EINSORA_AGENT_DRIVERS", "EINSORA_AGENT_STATE_DIR", "EINSORA_AGENT_RUN_DIR", "EINSORA_DOCKER_SOCKET", "EINSORA_LIBVIRT_SOCKET", "EINSORA_LOG_LEVEL", "EINSORA_LOG_FILE":
			return getenv(k)
		default:
			return ""
		}
	})
	if err != nil {
		return c, err
	}
	c.Env = strings.TrimSpace(getenv("EINSORA_ENV"))
	if c.Env == "" {
		c.Env = "production"
	}
	if c.Env != "dev" && c.Env != "staging" && c.Env != "production" {
		return c, errors.New("EINSORA_ENV must be dev, staging, or production")
	}
	for _, d := range c.AgentDrivers {
		if d == domain.DriverSim && c.Env != "dev" {
			return c, errors.New("EINSORA_AGENT_DRIVERS=sim is allowed only in dev")
		}
	}
	return c, nil
}
