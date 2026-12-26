package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"unicode"

	"github.com/krishnanand20/einsora/controlplane/internal/client"
)

// SSH into VMs from any computer (ADR-0046): einsora ssh runs the user's own ssh, whose connection is
// einsora ssh -proxy, through the access proxy to the VM's sshd.

const sshUsage = "einsora ssh [-l user] <vm> [ssh arguments] | einsora ssh -config [-l user] <vm>"

var (
	// sshUserName is a user ssh can't take for an option, and vmName a workload's name: both can come
	// from the API, and end up in ssh's arguments or its configuration.
	sshUserName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9._-]{0,63}$`)
	vmName      = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,38}[a-z0-9])?$`)
)

func runSSH(ctx context.Context, c *client.Client, args []string, term cli) error {
	fs := flag.NewFlagSet("ssh", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	user := fs.String("l", "", "the user to log in as (default: the image's)")
	config := fs.Bool("config", false, "print an ssh_config entry instead of connecting")
	proxy := fs.Bool("proxy", false, "join stdin and stdout to the VM's sshd (what ssh itself runs)")
	if err := fs.Parse(args); err != nil {
		return fmt.Errorf("%w\nusage: %s", err, sshUsage)
	}
	if fs.NArg() == 0 {
		return errors.New("which VM? give its name or ID\nusage: " + sshUsage)
	}
	ref, rest := fs.Arg(0), fs.Args()[1:] // what follows the VM is ssh's
	if (*config || *proxy) && len(rest) > 0 {
		return fmt.Errorf("unexpected argument %q\nusage: %s", printable(rest[0]), sshUsage)
	}
	if u, vm, ok := strings.Cut(ref, "@"); ok { // as ssh takes it: -l wins
		ref = vm
		if *user == "" {
			*user = u
		}
	}
	id, err := c.WorkloadID(ctx, ref, false)
	if err != nil {
		return err
	}
	if *proxy {
		return proxySSH(ctx, c, id, term)
	}
	w, err := c.GetWorkload(ctx, id)
	switch {
	case err != nil:
		return err
	case w.Kind != "vm":
		return fmt.Errorf("%s is a %s: only VMs have SSH", printable(w.Name), printable(w.Kind))
	case w.State != "running" && !*config:
		return fmt.Errorf("%s isn't running, it's %s", printable(w.Name), printable(w.State))
	}
	if *user == "" {
		if *user, err = imageUser(ctx, c, w.ImageID); err != nil {
			return err
		}
		if *user == "" && term.errOut != nil {
			_, _ = fmt.Fprintf(term.errOut, "The catalog doesn't say which user %s logs in as, so ssh decides; -l gives another.\n", printable(w.ImageID))
		}
	}
	if *user != "" && !sshUserName.MatchString(*user) {
		return fmt.Errorf("%q isn't a user name", printable(*user))
	}
	self, err := installedPath()
	if err != nil {
		return fmt.Errorf("find einsora itself, which ssh runs to connect: %w", err)
	}
	command, err := proxyCommand(self, id)
	if err != nil {
		return err
	}
	host := "einsora-" + id // never used for another VM, so its host key is remembered under it
	if *config {
		name := id
		if vmName.MatchString(w.Name) {
			name = w.Name
		}
		login := ""
		if *user != "" {
			login = "  User " + *user + "\n"
		}
		_, err := fmt.Fprintf(term.out, "Host %s.einsora\n  HostName %s\n%s  ProxyCommand %s\n  StrictHostKeyChecking accept-new\n", name, host, login, command)
		return err
	}
	argv := []string{"ssh", "-o", "ProxyCommand=" + command, "-o", "StrictHostKeyChecking=accept-new"}
	if *user != "" {
		argv = append(argv, "-l", *user)
	}
	argv = append(append(argv, host), rest...)
	path, err := exec.LookPath("ssh")
	if err != nil {
		return errors.New("ssh isn't installed on this computer: install OpenSSH's client")
	}
	run := term.exec
	if run == nil {
		run = syscall.Exec // ssh takes this process's place: its terminal, signals, and exit status
	}
	if err := run(path, argv, os.Environ()); err != nil {
		return fmt.Errorf("run ssh: %w", err)
	}
	return nil
}

// imageUser is the user the VM's image logs in as, or empty if the catalog doesn't say: ssh decides.
func imageUser(ctx context.Context, c *client.Client, image string) (string, error) {
	cat, err := c.Catalog(ctx)
	if err != nil {
		return "", err
	}
	for _, img := range cat.Images {
		if img.ID == image {
			return img.SSHUser, nil
		}
	}
	return "", nil
}

// installedPath is where einsora is: as the PATH finds it, if that's this program. Linux names the file a
// link leads to, such as Homebrew's for this version, which the next upgrade removes; an ssh_config
// entry should outlive it.
func installedPath() (string, error) {
	self, err := os.Executable()
	if err != nil {
		return "", err
	}
	running, err := os.Stat(self)
	if err != nil {
		return "", err
	}
	if found, err := exec.LookPath("einsora"); err == nil && filepath.IsAbs(found) {
		if there, err := os.Stat(found); err == nil && os.SameFile(running, there) {
			return found, nil
		}
	}
	return self, nil
}

// proxyCommand is what ssh runs, through the user's shell, to connect to VM id. In a ProxyCommand %
// starts a token of ssh's, and the shell sees nothing special in single quotes but their end.
func proxyCommand(self, id string) (string, error) {
	if strings.ContainsFunc(self, unicode.IsControl) {
		return "", errors.New("einsora is installed at a path with control characters, which ssh can't run")
	}
	quoted := "'" + strings.ReplaceAll(strings.ReplaceAll(self, "%", "%%"), "'", `'\''`) + "'"
	return quoted + " ssh -proxy " + id, nil
}

// proxySSH joins ssh, at the other end of stdin and stdout, to the VM's sshd until either ends.
func proxySSH(ctx context.Context, c *client.Client, id string, term cli) error {
	conn, err := c.SSH(ctx, id)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	go func() {
		_, _ = io.Copy(conn, term.in)
		_ = conn.Close() // ssh is done
	}()
	_, _ = io.Copy(term.out, conn) // ssh says why, if the VM ended it
	return nil
}
