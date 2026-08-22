package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestStreamingRequestBlocksIdleDeletionUntilResponseEnds(t *testing.T) {
	firstChunk := make(chan struct{})
	release := make(chan struct{})
	backend := http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(writer, "data: first\n\n")
		writer.(http.Flusher).Flush()
		close(firstChunk)
		<-release
		_, _ = io.WriteString(writer, "data: second\n\n")
	})
	server, state := readySupervisor(t, backend)

	deleted := make(chan struct{}, 1)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go monitorIdle(ctx, runtimeConfig{
		idleTimeout:       40 * time.Millisecond,
		idleCheckInterval: 5 * time.Millisecond,
		podID:             "ab12cd987654",
	}, state, log.New(io.Discard, "", 0), func(context.Context, string) error {
		deleted <- struct{}{}
		return nil
	})

	response, err := http.Get(server.URL + "/v1/chat/completions")
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	reader := bufio.NewReader(response.Body)
	if _, err := reader.ReadString('\n'); err != nil {
		t.Fatal(err)
	}
	<-firstChunk
	select {
	case <-deleted:
		t.Fatal("idle deletion occurred while a streaming response was active")
	case <-time.After(100 * time.Millisecond):
	}

	close(release)
	if _, err := io.Copy(io.Discard, reader); err != nil {
		t.Fatal(err)
	}
	select {
	case <-deleted:
	case <-time.After(time.Second):
		t.Fatal("idle deletion did not occur after the streaming response ended")
	}
}

func TestProbePollingDoesNotExtendIdleTimeout(t *testing.T) {
	server, state := readySupervisor(t, http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.WriteHeader(http.StatusOK)
	}))
	deleted := make(chan struct{}, 1)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go monitorIdle(ctx, runtimeConfig{
		idleTimeout:       60 * time.Millisecond,
		idleCheckInterval: 5 * time.Millisecond,
		podID:             "ab12cd987654",
	}, state, log.New(io.Discard, "", 0), func(context.Context, string) error {
		deleted <- struct{}{}
		return nil
	})

	paths := []string{"/health", "/status", "/metrics", "/v1/models"}
	deadline := time.After(time.Second)
	for {
		select {
		case <-deleted:
			if snapshot := state.snapshot(time.Now()); snapshot.TotalRequests != 0 {
				t.Fatalf("probe polling counted as activity: %+v", snapshot)
			}
			return
		case <-deadline:
			t.Fatal("probe polling extended the idle timeout")
		default:
			for _, path := range paths {
				response, err := http.Get(server.URL + path)
				if err != nil {
					t.Fatal(err)
				}
				_, _ = io.Copy(io.Discard, response.Body)
				_ = response.Body.Close()
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
}

func TestOnlyReadOnlyProbeMethodsAreExcludedFromActivity(t *testing.T) {
	for _, test := range []struct {
		method  string
		path    string
		bearing bool
	}{
		{http.MethodGet, "/health", false},
		{http.MethodHead, "/metrics", false},
		{http.MethodGet, "/v1/models", false},
		{http.MethodPost, "/v1/models", true},
		{http.MethodGet, "/v1/chat/completions", true},
	} {
		request, err := http.NewRequest(test.method, "http://example.test"+test.path, nil)
		if err != nil {
			t.Fatal(err)
		}
		if got := isActivityBearingRequest(request); got != test.bearing {
			t.Fatalf("%s %s activity-bearing = %v, want %v", test.method, test.path, got, test.bearing)
		}
	}
}

func TestIdleDeletionFailureDoesNotRetryOrLeaveServingBlocked(t *testing.T) {
	state := newRuntimeState(time.Now().Add(-time.Second))
	state.markChildRunning(time.Now().Add(-time.Second))
	state.setModelReady(true, time.Now().Add(-time.Second))
	var attempts atomic.Int32
	logs := &bytes.Buffer{}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	done := make(chan struct{})
	go func() {
		defer close(done)
		monitorIdle(ctx, runtimeConfig{
			idleTimeout:       10 * time.Millisecond,
			idleCheckInterval: time.Millisecond,
			podID:             "ab12cd987654",
		}, state, log.New(logs, "", 0), func(context.Context, string) error {
			attempts.Add(1)
			return errors.New("credential-marker-4af87b")
		})
	}()

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("idle monitor did not return after deletion failure")
	}
	if attempts.Load() != 1 {
		t.Fatalf("deletion attempts = %d, want 1", attempts.Load())
	}
	if !state.canProxy() {
		t.Fatal("serving remained blocked after the one deletion attempt failed")
	}
	if strings.Contains(logs.String(), "credential-marker-4af87b") {
		t.Fatal("deletion error escaped through lifecycle logs")
	}
}

func TestDeleteCurrentPodUsesWorkingLegacySelfCommand(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell helper is Unix-specific")
	}
	directory := t.TempDir()
	record := filepath.Join(directory, "args")
	binary := filepath.Join(directory, "runpodctl")
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > '" + record + "'\n"
	if err := os.WriteFile(binary, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", directory+string(os.PathListSeparator)+os.Getenv("PATH"))

	if err := deleteCurrentPod(context.Background(), "ab12cd987654"); err != nil {
		t.Fatal(err)
	}
	arguments, err := os.ReadFile(record)
	if err != nil {
		t.Fatal(err)
	}
	if string(arguments) != "remove\npod\nab12cd987654\n" {
		t.Fatalf("runpodctl arguments = %q", arguments)
	}
}

func TestIdleConfigurationRequiresPodScopedCredential(t *testing.T) {
	t.Setenv("RENTGPU_TAILSCALE_HOSTNAME", "rentgpu-test-ab12cd")
	t.Setenv("RENTGPU_TAILSCALE_AUTH_KEY", "tskey-auth-test-marker")
	t.Setenv("RENTGPU_IDLE_TIMEOUT", "15m")
	t.Setenv("RUNPOD_POD_ID", "Ab12Cd987654")
	t.Setenv("RUNPOD_API_KEY", "credential-marker-4af87b")

	config, err := configFromEnvironment(nil)
	if err != nil {
		t.Fatal(err)
	}
	if config.idleTimeout != 15*time.Minute || config.podID != "ab12cd987654" {
		t.Fatalf("idle configuration = %+v", config)
	}

	t.Setenv("RUNPOD_API_KEY", "")
	if _, err := configFromEnvironment(nil); err == nil || strings.Contains(err.Error(), "credential-marker-4af87b") {
		t.Fatal("missing pod-scoped credential was not rejected safely")
	}
}
