// Package connector defines what the hub needs from any channel: later pieces
// (chat networks, iMessage) implement the same contract as IMAP does here.
package connector

import (
	"context"

	"github.com/switchboard-app/switchboard/hub/internal/store"
)

// Capabilities tells apps what a connector can do, so a screen never offers
// an action the channel cannot perform.
type Capabilities struct {
	ReadOnly bool `json:"read_only"`
	Send     bool `json:"send"`
	Realtime bool `json:"realtime"`
}

type Connector interface {
	// Kind names the channel type, such as "imap".
	Kind() string
	Capabilities() Capabilities
	// Sync copies new messages into the store and reports how many were added.
	// It returns an error, and leaves its position unchanged, when a message
	// could not be stored.
	Sync(ctx context.Context, st *store.Store) (int, error)
}
