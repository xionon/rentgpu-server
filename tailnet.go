package main

import (
	"errors"
	"net"
	"os"

	"tailscale.com/tsnet"
)

type tailnetNode interface {
	Listen(network, address string) (net.Listener, error)
	Close() error
}

func newTailnetNode(config runtimeConfig) (tailnetNode, error) {
	if err := os.MkdirAll(config.tailnetStateDir, 0o700); err != nil {
		return nil, err
	}

	// MkdirAll leaves an existing directory's mode alone. The child runs as a
	// different unprivileged user, so tighten it unconditionally: these are the
	// tailnet node keys.
	if err := os.Chmod(config.tailnetStateDir, 0o700); err != nil {
		return nil, errors.New("cannot secure tailnet state directory")
	}

	return &tsnet.Server{
		Dir:       config.tailnetStateDir,
		Hostname:  config.tailnetHostname,
		AuthKey:   config.tailnetAuthKey,
		Ephemeral: true,
		Logf:      nil,
		UserLogf:  discardTailnetLog,
	}, nil
}

// Tailscale's user logger can include enrollment and control-plane details.
// Lifecycle logging stays in main, where every emitted value is controlled.
func discardTailnetLog(string, ...any) {}
