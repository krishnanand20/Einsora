package macosvz

import (
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/krishnanand20/einsora/controlplane/internal/agent/drivers/vmguest"
)

//go:embed all:embedded
var embedded embed.FS

// builtIn is the Swift helper built into this binary (make vz-helper), or nil.
func builtIn() []byte {
	b, err := embedded.ReadFile("embedded/einsora-vz")
	if err != nil {
		return nil
	}
	return b
}

var errNoHelper = errors.New("this einsora was built without its VM helper, which needs a Mac with Apple's command line tools (make vz-helper)")

// install writes the helper into dir under its own hash, unless it's there already and unchanged. A
// new version is a new file, so a running VM keeps the one it was started with.
func install(helper []byte, dir string) (string, error) {
	if len(helper) == 0 {
		return "", errNoHelper
	}
	if _, err := vmguest.PrivateDirectory(dir); err != nil {
		return "", err
	}
	sum := sha256.Sum256(helper)
	path := filepath.Join(dir, "einsora-vz-"+hex.EncodeToString(sum[:8]))
	switch have, err := os.ReadFile(path); { //nolint:gosec // the driver's own file
	case err == nil && sha256.Sum256(have) == sum:
		return path, nil
	case err != nil && !errors.Is(err, fs.ErrNotExist):
		return "", err
	}
	f, err := os.CreateTemp(dir, ".helper-*")
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close(); _ = os.Remove(f.Name()) }() // nothing is left there after the rename
	if _, err := f.Write(helper); err != nil {
		return "", err
	}
	if err := errors.Join(f.Chmod(0o500), f.Close()); err != nil {
		return "", err
	}
	return path, os.Rename(f.Name(), path)
}

// check reports why this Mac can't run VMs, if it can't: it asks the helper and a supervisor, each in the
// sandbox it would have.
func check(einsora, helper, dir string) error {
	version, err := unix.Sysctl("kern.osproductversion")
	if err != nil {
		return err
	}
	var major int
	if _, err := fmt.Sscanf(version, "%d", &major); err != nil || major < 14 {
		return fmt.Errorf("macos-vz needs macOS 14 or later, and this is %s", version)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	for name, cmd := range map[string]*exec.Cmd{
		"the VM helper":     exec.CommandContext(ctx, sandboxExec, helperArgs(helper, dir, "check")...), //nolint:gosec // the helper just written
		"a VM's supervisor": exec.CommandContext(ctx, einsora, Command, "check"),                        //nolint:gosec // this program
	} {
		cmd.Dir, cmd.Env = "/", []string{}
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("%s says: %s (%w)", name, strings.TrimSpace(string(out)), err)
		}
	}
	return nil
}
