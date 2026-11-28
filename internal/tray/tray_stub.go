//go:build !windows

package tray

import (
	"os"
	"os/signal"
	"syscall"
)

type noopController struct{}

func (noopController) Update(State) {}
func (noopController) Stop()      {}

// AcquireSingleInstance always succeeds on non-Windows targets.
func AcquireSingleInstance(_ string) bool {
	return true
}

// Run blocks on SIGINT/SIGTERM for headless platforms (e.g. K3C OpenWrt).
func Run(cb Callbacks, onReady func(Controller)) error {
	if onReady != nil {
		onReady(noopController{})
	}
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	<-sigCh
	if cb.OnQuit != nil {
		cb.OnQuit()
	}
	return nil
}
