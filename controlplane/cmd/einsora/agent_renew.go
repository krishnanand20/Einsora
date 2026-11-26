package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/krishnanand20/einsora/controlplane/internal/agent/transport"
	"github.com/krishnanand20/einsora/controlplane/internal/agentidentity"
	"github.com/krishnanand20/einsora/controlplane/internal/redact"
)

// renewCertificate keeps this machine's certificate current (ADR-0028). Two thirds through its
// life, it asks the control plane for the next one over the agent's own connection, and from then
// on uses it. The new key is saved before it's sent, so an answer lost to a crash or the network
// is asked for again with the same key, after a restart too. It retries until the certificate
// runs out; past that, the machine needs renewing by hand: einsora agent -reenroll with a token.
func renewCertificate(ctx context.Context, path string, creds agentidentity.Credentials, conn *transport.Conn, log *slog.Logger, now func() time.Time) error {
	retry := time.Minute
	for {
		leaf, err := creds.Leaf()
		if err != nil {
			return err
		}
		// An unfinished renewal is finished at once; otherwise wait until one is due, waking
		// hourly in case the clock moved.
		if wait := agentidentity.RenewAfter(leaf).Sub(now()); len(creds.PendingKey) == 0 && wait > 0 {
			if !sleep(ctx, min(wait, time.Hour)) {
				return nil
			}
			continue
		}
		// Keep what it returns even when it fails: once a new key is saved, every retry must ask
		// for that key's certificate, which may already have been issued.
		next, err := renewOnce(ctx, path, creds, conn, now)
		creds = next
		if err == nil {
			retry = time.Minute
			if renewed, err := creds.Leaf(); err == nil {
				log.Info("renewed this machine's certificate", "machine_id", creds.MachineID, "valid_until", renewed.NotAfter.UTC())
			}
			continue
		}
		select {
		case <-ctx.Done():
			return nil // stopping
		default:
		}
		var refused *transport.Error
		if errors.As(err, &refused) && refused.Status == http.StatusConflict {
			// Not due yet by the control plane's clock: wait for this machine's schedule.
			if !sleep(ctx, max(agentidentity.RenewAfter(leaf).Sub(now()), time.Hour)) {
				return nil
			}
			continue
		}
		left := leaf.NotAfter.Sub(now())
		attrs := []any{"machine_id", creds.MachineID, "err", redact.Secrets(err.Error()), "expires_in", left.Round(time.Minute), "retry_in", retry}
		if left < 72*time.Hour {
			log.Error("couldn't renew this machine's certificate, and it expires soon; if it does, renew it with a new "+
				"enrollment token: einsora agent -reenroll", attrs...)
		} else {
			log.Warn("couldn't renew this machine's certificate; retrying", attrs...)
		}
		if !sleep(ctx, retry) {
			return nil
		}
		retry = min(2*retry, time.Hour)
	}
}

// renewOnce asks for the next certificate with a saved new key, saves what comes back, and makes
// the connection use it.
func renewOnce(ctx context.Context, path string, creds agentidentity.Credentials, conn *transport.Conn, now func() time.Time) (agentidentity.Credentials, error) {
	pending, err := creds.WithRenewalKey()
	if err != nil {
		return creds, err
	}
	if len(creds.PendingKey) == 0 {
		// Saved beside the working key and certificate, which stay in use until the answer.
		if err := saveRemoteCredentials(path, pending, true); err != nil {
			return creds, err
		}
	}
	req, err := pending.RenewalRequest()
	if err != nil {
		return creds, err
	}
	resp, err := conn.Renew(ctx, req)
	if err != nil {
		return pending, err
	}
	next, err := pending.Renewed(resp, now())
	if err != nil {
		return pending, err
	}
	if err := saveRemoteCredentials(path, next, true); err != nil {
		return pending, err
	}
	cfg, err := next.TLS(now())
	if err != nil {
		return pending, err
	}
	return next, conn.SetCertificate(cfg.Certificates[0])
}

// sleep waits d, and reports false if ctx ended first.
func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
