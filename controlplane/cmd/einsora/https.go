package main

import (
	stdlog "log"
	"log/slog"
	"net/url"
	"strings"

	"github.com/google/uuid"
)

// serverLog is an http.Server's own log (a handler's panic, a failed accept or TLS handshake) in the
// process's log, so it reaches EINSORA_LOG_FILE too. Failed TLS handshakes are at debug: scanners,
// and browsers that don't trust a certificate yet, make many.
func serverLog(log *slog.Logger) *stdlog.Logger {
	return stdlog.New(serverLogWriter{log}, "", 0)
}

type serverLogWriter struct{ log *slog.Logger }

func (w serverLogWriter) Write(p []byte) (int, error) {
	msg := strings.TrimSpace(string(p))
	if strings.Contains(msg, "TLS handshake error") {
		w.log.Debug(msg)
	} else {
		w.log.Warn(msg)
	}
	return len(p), nil
}

// workloadHost is workload id's host name under the access proxy's base (ADR-0036), without a port.
func workloadHost(base url.URL, id uuid.UUID) string {
	return "w-" + id.String() + "." + base.Hostname()
}
