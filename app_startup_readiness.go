package main

import (
	"fmt"
	"time"
)

// Wails can invoke bindings before OnStartup has even entered. The channel is
// created by NewApp, so it covers that window as well as local initialization.
// Never report an authoritative empty snapshot while that work is pending.
func waitForStartupPublication(ready <-chan struct{}, resource string) error {
	if ready == nil {
		return nil
	}
	timer := time.NewTimer(30 * time.Second)
	defer timer.Stop()
	select {
	case <-ready:
		return nil
	case <-timer.C:
		return fmt.Errorf("timed out waiting for %s initialization", resource)
	}
}
