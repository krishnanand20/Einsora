//go:build !darwin

package macosvz

import (
	"errors"
	"log/slog"

	"github.com/krishnanand20/einsora/controlplane/internal/agent"
)

// Options configure the driver.
type Options struct {
	Root string
	Runs string
	Log  *slog.Logger
}

// New reports that macos-vz runs only on macOS.
func New(Options) (agent.Driver, error) { return nil, errors.New("macos-vz runs only on macOS") }

// Supervise reports that macos-vz runs only on macOS.
func Supervise([]string) error { return errors.New("macos-vz runs only on macOS") }
