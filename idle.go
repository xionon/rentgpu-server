package main

import (
	"context"
	"errors"
	"io"
	"log"
	"os/exec"
	"time"
)

type podDeleter func(context.Context, string) error

func deleteCurrentPod(ctx context.Context, podID string) error {
	if !podIDPattern.MatchString(podID) {
		return errors.New("invalid pod identity")
	}
	command := exec.CommandContext(ctx, "runpodctl", "remove", "pod", podID)
	command.Stdin = nil
	command.Stdout = io.Discard
	command.Stderr = io.Discard
	return command.Run()
}

func monitorIdle(
	ctx context.Context,
	config runtimeConfig,
	state *runtimeState,
	logger *log.Logger,
	deletePod podDeleter,
) {
	if config.idleTimeout <= 0 {
		return
	}
	interval := config.idleCheckInterval
	if interval <= 0 {
		interval = defaultIdleCheckInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			if !state.claimIdleShutdown(now, config.idleTimeout) {
				continue
			}
			logger.Print("idle timeout reached; requesting provider deletion")
			deleteCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
			err := deletePod(deleteCtx, config.podID)
			cancel()
			if err != nil {
				state.cancelIdleShutdown()
				logger.Print("idle self-deletion failed; hard deadline remains active")
				return
			}
			logger.Print("idle self-deletion requested")
			return
		}
	}
}
