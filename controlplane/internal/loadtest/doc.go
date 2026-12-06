// Package loadtest drives the control plane's busiest paths with many clients at once, against
// SQLite on disk, the Solo and Lab store: model requests through the gateway, the API a dashboard
// polls, and agents syncing with the hub. Its tests run only with EINSORA_LOAD=1 (make load-test).
// Each reports throughput and latency, and fails on errors, usage counts that don't add up, or
// goroutines left behind.
package loadtest
