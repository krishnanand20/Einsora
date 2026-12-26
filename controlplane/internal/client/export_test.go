package client

import (
	"context"
	"time"
)

// DialAddr is where a workload's address is connected to.
var DialAddr = dialAddr

// SetSleep replaces how the client waits between attempts.
func SetSleep(c *Client, sleep func(context.Context, time.Duration) error) { c.sleep = sleep }
