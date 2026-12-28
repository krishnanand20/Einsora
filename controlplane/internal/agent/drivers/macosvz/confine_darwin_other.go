//go:build darwin && !arm64

package macosvz

import "errors"

// confine is only for Apple Silicon, as macos-vz is.
func confine() error { return errors.New("macos-vz needs an Apple Silicon Mac") }
