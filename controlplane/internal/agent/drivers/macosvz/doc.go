// Package macosvz runs Linux VMs on Apple Silicon Macs (ADR-0047), with Apple's Virtualization
// framework. Each VM has two processes, each in a macOS sandbox of its own: a small Swift helper, which
// has macOS run the VM, and a supervisor, of this same binary, which carries the guest's network in user
// space (vmnet), serves its sshd, and shuts it down. The supervisor reads what the guest sends, so it can
// open nothing itself: the driver gives it what it needs already open. The driver looks after disks,
// processes, and lifecycle.
package macosvz

// Command is the einsora subcommand that is a VM's supervisor. The driver gives it the workload's ID,
// for whoever looks at the process list, the guest's Ethernet address, and how long the guest gets to
// shut down.
const Command = "vm-supervisor"
