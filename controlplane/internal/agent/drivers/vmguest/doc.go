// Package vmguest is what the drivers that run VMs share (libvirt on Linux, ADR-0045; macos-vz on
// Macs, ADR-0047): the pinned images, the guest's first-boot setup, the networks no guest may reach,
// and the private socket its sshd is served on.
package vmguest
