package domain

import "github.com/google/uuid"

// MaxReplicas is how many replicas an endpoint may run, itself included (ADR-0038).
const MaxReplicas = 8

// IsReplica reports whether w is one of an endpoint's other replicas, not the endpoint itself.
func (w Workload) IsReplica() bool { return w.ReplicaOf != uuid.Nil }

// EndpointID is the endpoint w serves: the one it's a replica of, or itself.
func (w Workload) EndpointID() uuid.UUID {
	if w.IsReplica() {
		return w.ReplicaOf
	}
	return w.ID
}

// KeepsDownload reports whether w, an endpoint's replica that failed and restarts on its own (ADR-0040),
// keeps what it has downloaded on its machine meanwhile, so it needn't fetch its model again
// (ADR-0049): until its restart is due, and then until there's room for it. Any other endpoint that
// isn't running keeps nothing, also one that stopped only to move back from a fallback (ADR-0039).
func (w Workload) KeepsDownload() bool {
	if w.Kind != KindEndpoint || w.MachineID == uuid.Nil || w.Restarting {
		return false
	}
	switch w.State {
	case StateFailed:
		return !w.RestartAt.IsZero()
	case StatePending, StateQueued:
		return w.Restarts > 0
	}
	return false
}

// OnFallback reports whether w was placed on a class other than the one it asked for (ADR-0037).
func (w Workload) OnFallback() bool { return w.PlacedClass != "" && w.PlacedClass != w.GPUClass }

// TakingPlace reports whether w is a replica added to take another's place on the class its
// endpoint asked for, and the move isn't done yet (ADR-0039). It isn't counted among its endpoint's
// replicas until then, so scaling means what it says.
func (w Workload) TakingPlace() bool { return w.Replaces != uuid.Nil }
