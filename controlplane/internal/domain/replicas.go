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
