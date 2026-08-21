package main

import (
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
