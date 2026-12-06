package agents

import "github.com/google/uuid"

// RelayEnded reports whether h has noted that machine's relay ended, which Relay does as it ends.
func RelayEnded(h *Hub, machine uuid.UUID) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	_, has := h.relayGone[machine]
	return has
}
