package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/catalog"
	"github.com/krishnanand20/einsora/controlplane/internal/config"
	"github.com/krishnanand20/einsora/controlplane/internal/domain"
	"github.com/krishnanand20/einsora/controlplane/internal/service"
)

// This command runs on the control-plane host with access to its private database/CA,
// like einsora setup. An API token cannot delegate a new long-lived machine credential.
func runEnrollmentToken(ctx context.Context, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("enroll-token", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	machine := fs.String("machine", "", "renew this existing machine ID")
	name := fs.String("name", "", "new machine name")
	tenant := fs.String("tenant", "home", "machine owner's tenant")
	region := fs.String("region", "", "listener's region")
	revoke := fs.String("revoke", "", "revoke an enrollment ID")
	revokeMachine := fs.String("revoke-machine", "", "revoke a machine certificate ID")
	list := fs.Bool("list", false, "list this tenant's enrollments")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 {
		return errors.New("usage: einsora enroll-token -name machine [-tenant home] [-region local] | -machine id | -list | -revoke id | -revoke-machine id")
	}
	actions := 0
	for _, set := range []bool{*name != "", *machine != "", *list, *revoke != "", *revokeMachine != ""} {
		if set {
			actions++
		}
	}
	if actions != 1 || !domain.ValidSlug(*tenant) {
		return errors.New("choose exactly one enrollment action and a valid tenant slug")
	}
	cfg, err := config.Load()
	if os.Getenv("EINSORA_DATABASE_URL") == "" {
		cfg, _, err = soloConfig(os.Getenv)
	}
	if err != nil {
		return err
	}
	if cfg.AgentListenAddr == "" {
		return errors.New("enable the regional agent listener before managing enrollment")
	}
	log, closeLog, err := newLogger(cfg)
	if err != nil {
		return err
	}
	defer closeLog()
	cat, err := catalog.Load(cfg.CatalogPath)
	if err != nil {
		return err
	}
	st, err := openStore(ctx, cfg, log, false)
	if err != nil {
		return err
	}
	defer st.Close()
	svc, _, err := networkAgentService(cfg, st, cat)
	if err != nil {
		return err
	}
	p := domain.Principal{TenantSlug: *tenant, Subject: "local operator"}
	if *revoke != "" || *revokeMachine != "" {
		raw := *revoke
		if *revokeMachine != "" {
			raw = *revokeMachine
		}
		id, err := uuid.Parse(raw)
		if err != nil {
			return errors.New("revocation needs a UUID")
		}
		if *revokeMachine != "" {
			err = svc.RevokeAgentCertificate(ctx, p, id)
		} else {
			err = svc.RevokeAgentEnrollment(ctx, p, id)
		}
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(out, "Revoked.")
		return err
	}
	if *list {
		es, err := svc.ListAgentEnrollments(ctx, p)
		if err != nil {
			return err
		}
		for _, e := range es {
			status := "pending"
			if !e.UsedAt.IsZero() {
				status = "used"
			}
			if !e.RevokedAt.IsZero() {
				status = "revoked"
			}
			if _, err = fmt.Fprintf(out, "%s  %s  %s  %s  expires %s\n", e.ID, e.Name, e.Region, status, e.ExpiresAt.Format("2006-01-02T15:04:05Z")); err != nil {
				return err
			}
		}
		return nil
	}
	in := service.CreateAgentEnrollmentInput{Name: *name, Region: domain.Region(*region)}
	if *machine != "" {
		id, err := uuid.Parse(*machine)
		if err != nil {
			return errors.New("renewal needs a machine UUID")
		}
		in.MachineID = id
	}
	e, err := svc.CreateAgentEnrollmentLocal(ctx, *tenant, in)
	if err != nil {
		return err
	}
	// JSON is suitable for saving directly to an owner-only destination chosen by the operator.
	return json.NewEncoder(out).Encode(struct {
		ID        uuid.UUID `json:"id"`
		MachineID uuid.UUID `json:"machine_id"`
		Token     string    `json:"token"`
		ServerURL string    `json:"server_url"`
		CASHA256  string    `json:"ca_sha256"`
		ExpiresAt string    `json:"expires_at"`
	}{e.Enrollment.ID, e.Enrollment.MachineID, e.Token, e.ServerURL, e.CASHA256, e.Enrollment.ExpiresAt.Format("2006-01-02T15:04:05Z")})
}
