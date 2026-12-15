// Package seamless lets a new gateway version start serving while the old one
// finishes the streams it already has. A master process owns the listening
// sockets and the workers; a worker is the gateway itself. During an update the
// master starts a second worker on the same sockets, asks the first to let go
// of the data directory, and relays the state the first keeps producing while
// it drains (tails) to the second.
//
// The master and the workers talk JSON lines over a socketpair the master
// creates for every worker. Unix only: on Windows nothing here runs.
package seamless

import "encoding/json"

// Tail is one piece of state the draining worker hands to its successor. The
// master relays tails without looking inside them, in the order they were sent.
type Tail struct {
	Kind string
	Raw  json.RawMessage
}

// MasterConfig describes the master's job: which program to start as a worker
// and which TCP addresses it keeps bound across worker generations.
type MasterConfig struct {
	// Exe is started for every worker, so a replaced file takes effect on the
	// next handoff.
	Exe string
	// Args is the worker's full argument vector, argv[0] included (os.Args).
	Args        []string
	ListenAddrs []string
	Logf        func(format string, args ...any)
}
