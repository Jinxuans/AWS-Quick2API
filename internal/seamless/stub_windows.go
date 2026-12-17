//go:build windows

package seamless

import (
	"context"
	"errors"
	"log"
	"net"
)

var errUnsupported = errors.New("seamless update is not supported on Windows")

// Worker exists so callers build; Inherited never returns one.
type Worker struct{}

func Inherited() (*Worker, bool) { return nil, false }

func (w *Worker) Listener(string) (net.Listener, bool)     { return nil, false }
func (w *Worker) Ready() error                             { return errUnsupported }
func (w *Worker) WaitTake(context.Context) ([]Tail, error) { return nil, errUnsupported }
func (w *Worker) Serving() error                           { return errUnsupported }
func (w *Worker) Handoff() <-chan struct{}                 { return nil }
func (w *Worker) Send(string, any) error                   { return errUnsupported }
func (w *Worker) Released() error                          { return errUnsupported }
func (w *Worker) Tails() <-chan Tail                       { return nil }
func (w *Worker) RequestUpgrade() error                    { return errUnsupported }
func (w *Worker) OnUpgradeFailed(func(string))             {}
func (w *Worker) Close() error                             { return nil }

// Supported reports whether this platform can run a master.
func Supported() bool { return false }

// RunMaster only reports that there is no master on Windows.
func RunMaster(cfg MasterConfig) int {
	logf := cfg.Logf
	if logf == nil {
		logf = log.Printf
	}
	logf("[seamless] %v", errUnsupported)
	return 1
}
