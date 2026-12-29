//go:build unix

package pythonruntime

import (
	"encoding/json"
	"io"
	"os"
	"syscall"

	"github.com/krishnanand20/einsora/controlplane/internal/agent/protocol"
)

// workerStatus is what an endpoint's worker (ml/src/einsora_ml/local.py) last wrote about its start.
type workerStatus struct {
	Stage      string        `json:"stage"`
	Code       protocol.Code `json:"code"`
	Downloaded int64         `json:"downloaded"` // bytes of its model so far
}

// WorkerStatus reads an endpoint worker's status file: what it's doing and how much of its model it has,
// or, once it exited, why. Only fixed codes enter a status or timeline. The file is in a directory the
// worker writes to from inside its sandbox, so it's never followed anywhere, waited for, or read whole.
func WorkerStatus(path string, exited bool) (code protocol.Code, downloaded int64) {
	var st workerStatus
	if f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0); err == nil { //nolint:gosec // as above
		defer func() { _ = f.Close() }()
		if fi, err := f.Stat(); err == nil && fi.Mode().IsRegular() {
			if json.NewDecoder(io.LimitReader(f, 4096)).Decode(&st) != nil {
				st = workerStatus{}
			}
		}
	}
	if exited {
		switch st.Code {
		case protocol.CodeModelRejected, protocol.CodeModelNotFound, protocol.CodeImage, protocol.CodeDriverProblem:
			return st.Code, 0
		}
		return protocol.CodeExited, 0
	}
	switch st.Stage {
	case "validating":
		return protocol.CodeValidatingModel, 0
	case "loading":
		return protocol.CodeLoadingModel, 0
	}
	return protocol.CodeFetchingModel, max(st.Downloaded, 0)
}
