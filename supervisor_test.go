package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"tailscale.com/tsnet"
)

const sensitiveMarker = "prompt-marker-8d66dfe2"

func readySupervisor(t *testing.T, backend http.Handler) (*httptest.Server, *runtimeState) {
	t.Helper()
	backendServer := httptest.NewServer(backend)
	t.Cleanup(backendServer.Close)
	backendURL, err := url.Parse(backendServer.URL)
	if err != nil {
		t.Fatal(err)
	}

	state := newRuntimeState(time.Now())
	state.markChildRunning(time.Now())
	state.setModelReady(true, time.Now())
	server := httptest.NewServer(newSupervisor(state, backendURL))
	t.Cleanup(server.Close)
	return server, state
}

func TestStreamingProxyAndRequestAccounting(t *testing.T) {
	firstChunkWritten := make(chan struct{})
	releaseSecondChunk := make(chan struct{})
	backend := http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(writer, "data: first\n\n")
		writer.(http.Flusher).Flush()
		close(firstChunkWritten)
		<-releaseSecondChunk
		_, _ = io.WriteString(writer, "data: second\n\n")
		writer.(http.Flusher).Flush()
	})
	server, state := readySupervisor(t, backend)

	response, err := http.Get(server.URL + "/v1/chat/completions")
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()

	reader := bufio.NewReader(response.Body)
	firstLine, err := reader.ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	if firstLine != "data: first\n" {
		t.Fatalf("first streaming chunk = %q", firstLine)
	}
	<-firstChunkWritten
	if snapshot := state.snapshot(time.Now()); snapshot.ActiveRequests != 1 || snapshot.TotalRequests != 1 {
		t.Fatalf("request accounting while active = %+v", snapshot)
	}

	close(releaseSecondChunk)
	body, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(body), "data: second") {
		t.Fatalf("second streaming chunk missing: %q", body)
	}
	waitFor(t, func() bool { return state.snapshot(time.Now()).ActiveRequests == 0 })
}

func TestStatusPollingDoesNotCountAsInferenceActivity(t *testing.T) {
	server, state := readySupervisor(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Fatal("status request reached inference backend")
	}))

	before := state.snapshot(time.Now())
	for range 3 {
		response, err := http.Get(server.URL + "/status")
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, response.Body)
		_ = response.Body.Close()
	}
	after := state.snapshot(time.Now())
	if after.ActiveRequests != before.ActiveRequests || after.TotalRequests != before.TotalRequests ||
		after.LastRequestStartedAt != before.LastRequestStartedAt ||
		after.LastRequestFinishedAt != before.LastRequestFinishedAt {
		t.Fatalf("status polling changed request activity: before=%+v after=%+v", before, after)
	}
}

func TestClientCancellationReachesBackend(t *testing.T) {
	requestArrived := make(chan struct{})
	backendCanceled := make(chan struct{})
	backend := http.HandlerFunc(func(_ http.ResponseWriter, request *http.Request) {
		close(requestArrived)
		select {
		case <-request.Context().Done():
			close(backendCanceled)
		case <-time.After(2 * time.Second):
		}
	})
	server, state := readySupervisor(t, backend)

	frontendURL, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	connection, err := net.Dial("tcp", frontendURL.Host)
	if err != nil {
		t.Fatal(err)
	}
	_, err = fmt.Fprintf(
		connection,
		"POST /v1/chat/completions HTTP/1.1\r\nHost: %s\r\nContent-Length: 0\r\n\r\n",
		frontendURL.Host,
	)
	if err != nil {
		t.Fatal(err)
	}
	<-requestArrived
	_ = connection.Close()
	select {
	case <-backendCanceled:
	case <-time.After(2 * time.Second):
		t.Fatal("backend did not receive client cancellation")
	}
	waitFor(t, func() bool { return state.snapshot(time.Now()).ActiveRequests == 0 })
}

func TestChildExitKeepsStatusAvailableAndInferenceUnavailable(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell helper is Unix-specific")
	}

	state := newRuntimeState(time.Now())
	logs := &bytes.Buffer{}
	config := runtimeConfig{
		childAddr:         "127.0.0.1:1",
		childBinary:       "/bin/sh",
		childArgs:         []string{"-c", "exit 23"},
		readinessInterval: 10 * time.Millisecond,
	}
	done := newChildProcess(config, state, log.New(logs, "", 0)).start(context.Background())
	<-done

	backendURL := &url.URL{Scheme: "http", Host: config.childAddr}
	server := httptest.NewServer(newSupervisor(state, backendURL))
	defer server.Close()

	response, err := http.Get(server.URL + "/status")
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("status endpoint returned %d", response.StatusCode)
	}
	var status statusSnapshot
	if err := json.NewDecoder(response.Body).Decode(&status); err != nil {
		t.Fatal(err)
	}
	if status.ChildState != "exited" || status.ChildExitCode == nil || *status.ChildExitCode != 23 {
		t.Fatalf("unexpected child status: %+v", status)
	}

	response, err = http.Post(server.URL+"/v1/chat/completions", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("inference after child exit returned %d", response.StatusCode)
	}
}

func TestReadinessTracksChildHealth(t *testing.T) {
	var ready atomic.Bool
	backend := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path != "/health" || !ready.Load() {
			http.Error(writer, "not ready", http.StatusServiceUnavailable)
			return
		}
		writer.WriteHeader(http.StatusOK)
	}))
	defer backend.Close()
	backendURL, err := url.Parse(backend.URL)
	if err != nil {
		t.Fatal(err)
	}

	state := newRuntimeState(time.Now())
	state.markChildRunning(time.Now())
	config := runtimeConfig{childAddr: backendURL.Host, readinessInterval: 10 * time.Millisecond}
	child := newChildProcess(config, state, log.New(io.Discard, "", 0))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go child.monitorReadiness(ctx)

	if state.snapshot(time.Now()).ModelReady {
		t.Fatal("model reported ready before healthy response")
	}
	ready.Store(true)
	waitFor(t, func() bool { return state.snapshot(time.Now()).ModelReady })
}

func TestPromptAndResponseBodiesDoNotEscape(t *testing.T) {
	backend := http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		_, _ = io.Copy(io.Discard, request.Body)
		_, _ = io.WriteString(writer, sensitiveMarker)
	})
	server, _ := readySupervisor(t, backend)

	response, err := http.Post(
		server.URL+"/v1/chat/completions?probe="+sensitiveMarker,
		"application/json",
		strings.NewReader(`{"prompt":"`+sensitiveMarker+`"}`),
	)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, response.Body)
	_ = response.Body.Close()

	statusResponse, err := http.Get(server.URL + "/status")
	if err != nil {
		t.Fatal(err)
	}
	statusBody, err := io.ReadAll(statusResponse.Body)
	_ = statusResponse.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(statusBody, []byte(sensitiveMarker)) {
		t.Fatal("sensitive marker escaped through status payload")
	}
}

func TestChildOutputIsDiscarded(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell helper is Unix-specific")
	}

	state := newRuntimeState(time.Now())
	logs := &bytes.Buffer{}
	config := runtimeConfig{
		childAddr:         "127.0.0.1:1",
		childBinary:       "/bin/sh",
		childArgs:         []string{"-c", fmt.Sprintf("printf %s; printf %s >&2", sensitiveMarker, sensitiveMarker)},
		readinessInterval: 10 * time.Millisecond,
	}
	done := newChildProcess(config, state, log.New(logs, "", 0)).start(context.Background())
	<-done
	if strings.Contains(logs.String(), sensitiveMarker) {
		t.Fatal("child output escaped through supervisor logs")
	}
}

func TestAcceleratorPreflightAcceptsCudaDevice(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell helper is Unix-specific")
	}

	binary := filepath.Join(t.TempDir(), "llama-server")
	if err := os.WriteFile(binary, []byte("#!/bin/sh\nprintf 'Available devices:\\n  CUDA0: NVIDIA Test GPU\\n' >&2\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	config := runtimeConfig{childAddr: "127.0.0.1:1", childBinary: binary}
	devices, err := newChildProcess(config, newRuntimeState(time.Now()), log.New(io.Discard, "", 0)).probeAccelerator(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if devices != 1 {
		t.Fatalf("CUDA device count = %d", devices)
	}
}

func TestAcceleratorPreflightFailsClosedWithoutLeakingOutput(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell helper is Unix-specific")
	}

	directory := t.TempDir()
	binary := filepath.Join(directory, "llama-server")
	startedMarker := filepath.Join(directory, "serving-child-started")
	script := "#!/bin/sh\n" +
		"if [ \"$1\" = \"--list-devices\" ]; then printf '%s\\n' '" + sensitiveMarker + "' >&2; exit 0; fi\n" +
		"touch '" + startedMarker + "'\n"
	if err := os.WriteFile(binary, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	state := newRuntimeState(time.Now())
	logs := &bytes.Buffer{}
	config := runtimeConfig{
		childAddr:          "127.0.0.1:1",
		childBinary:        binary,
		requireAccelerator: true,
	}
	<-newChildProcess(config, state, log.New(logs, "", 0)).start(context.Background())

	snapshot := state.snapshot(time.Now())
	if snapshot.AcceleratorState != "unavailable" || snapshot.AcceleratorDeviceCount != 0 ||
		snapshot.ChildState != "exited" {
		t.Fatalf("unexpected failed-preflight state: %+v", snapshot)
	}
	if _, err := os.Stat(startedMarker); !os.IsNotExist(err) {
		t.Fatal("serving child started after accelerator preflight failure")
	}
	if strings.Contains(logs.String(), sensitiveMarker) {
		t.Fatal("accelerator probe output escaped through supervisor logs")
	}
}

func TestAcceleratorProbeOutputIsBounded(t *testing.T) {
	buffer := newCappedBuffer(4)
	input := []byte("abcdefgh")
	written, err := buffer.Write(input)
	if err != nil {
		t.Fatal(err)
	}
	if written != len(input) || buffer.String() != "abcd" {
		t.Fatalf("bounded write = (%d, %q)", written, buffer.String())
	}
}

func TestConfigurationForcesPrivateChildBinding(t *testing.T) {
	t.Setenv("RENTGPU_CHILD_ADDR", "127.0.0.1:9911")
	t.Setenv("RENTGPU_LLAMA_SERVER", "/app/llama-server")
	t.Setenv("RENTGPU_TAILSCALE_HOSTNAME", "rentgpu-test-ab12cd")
	t.Setenv("RENTGPU_TAILSCALE_AUTH_KEY", "tskey-auth-test-marker")
	config, err := configFromEnvironment([]string{"--model", "/models/test.gguf"})
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(config.childArgs[len(config.childArgs)-4:], " "); got != "--host 127.0.0.1 --port 9911" {
		t.Fatalf("forced child binding = %q", got)
	}
	if !config.requireAccelerator {
		t.Fatal("runtime configuration does not require a CUDA accelerator")
	}

	for _, args := range [][]string{{"--host", "0.0.0.0"}, {"--port=8080"}, {"-p", "8080"}} {
		if _, err := configFromEnvironment(args); err == nil {
			t.Fatalf("network override accepted: %v", args)
		}
	}
	t.Setenv("RENTGPU_CHILD_ADDR", "0.0.0.0:9911")
	if _, err := configFromEnvironment(nil); err == nil {
		t.Fatal("non-loopback child address accepted")
	}
}

func TestTailnetHostnameUsesRunPodIdentity(t *testing.T) {
	t.Setenv("RENTGPU_TAILSCALE_HOSTNAME", "")
	t.Setenv("RENTGPU_PROFILE", "test-profile")
	t.Setenv("RUNPOD_POD_ID", "Ab12Cd987654")
	t.Setenv("RENTGPU_TAILSCALE_AUTH_KEY", "tskey-auth-test-marker")

	config, err := configFromEnvironment(nil)
	if err != nil {
		t.Fatal(err)
	}
	if config.tailnetHostname != "rentgpu-test-profile-ab12cd" {
		t.Fatalf("tailnet hostname = %q", config.tailnetHostname)
	}
}

func TestTailnetHostnameUsesExplicitHostnameWithoutProvider(t *testing.T) {
	t.Setenv("RENTGPU_TAILSCALE_HOSTNAME", "rentgpu-inference-1")
	t.Setenv("RENTGPU_PROFILE", "")
	t.Setenv("RUNPOD_POD_ID", "")
	t.Setenv("RENTGPU_TAILSCALE_AUTH_KEY", "tskey-auth-test-marker")

	config, err := configFromEnvironment(nil)
	if err != nil {
		t.Fatal(err)
	}
	if config.tailnetHostname != "rentgpu-inference-1" {
		t.Fatalf("tailnet hostname = %q", config.tailnetHostname)
	}
}

func TestTailnetHostnameRequiresIdentityWithoutProvider(t *testing.T) {
	t.Setenv("RENTGPU_TAILSCALE_HOSTNAME", "")
	t.Setenv("RENTGPU_PROFILE", "")
	t.Setenv("RUNPOD_POD_ID", "")
	t.Setenv("RENTGPU_TAILSCALE_AUTH_KEY", "tskey-auth-test-marker")

	if _, err := configFromEnvironment(nil); err == nil {
		t.Fatal("missing tailnet identity accepted")
	}
}

func TestTailnetConfigurationRejectsSecretBearingErrors(t *testing.T) {
	marker := "credential-marker-4af87b"
	t.Setenv("RENTGPU_CHILD_ADDR", "127.0.0.1:9911")
	t.Setenv("RENTGPU_TAILSCALE_HOSTNAME", "bad_"+marker)
	t.Setenv("RENTGPU_TAILSCALE_AUTH_KEY", marker)

	_, err := configFromEnvironment(nil)
	if err == nil {
		t.Fatal("invalid tailnet configuration accepted")
	}
	if strings.Contains(err.Error(), marker) {
		t.Fatal("tailnet credential escaped through configuration error")
	}
}

func TestChildRunsAsAnUnprivilegedUserByDefault(t *testing.T) {
	t.Setenv("RENTGPU_TAILSCALE_HOSTNAME", "rentgpu-inference-1")
	t.Setenv("RENTGPU_TAILSCALE_AUTH_KEY", "tskey-auth-test-marker")
	t.Setenv("RENTGPU_CHILD_UID", "")
	t.Setenv("RENTGPU_CHILD_GID", "")

	config, err := configFromEnvironment(nil)
	if err != nil {
		t.Fatal(err)
	}
	if config.childUID == 0 || config.childGID == 0 {
		t.Fatalf("child would run as root (uid=%d gid=%d)", config.childUID, config.childGID)
	}
}

func TestChildCredentialCannotBeSetToRoot(t *testing.T) {
	for _, name := range []string{"RENTGPU_CHILD_UID", "RENTGPU_CHILD_GID"} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("RENTGPU_TAILSCALE_HOSTNAME", "rentgpu-inference-1")
			t.Setenv("RENTGPU_TAILSCALE_AUTH_KEY", "tskey-auth-test-marker")
			t.Setenv(name, "0")

			if _, err := configFromEnvironment(nil); err == nil {
				t.Fatalf("%s=0 accepted; child would share the supervisor's UID "+
					"and could read its credentials through /proc", name)
			}
		})
	}
}

func TestChildCredentialAcceptsAnExplicitUnprivilegedID(t *testing.T) {
	t.Setenv("RENTGPU_TAILSCALE_HOSTNAME", "rentgpu-inference-1")
	t.Setenv("RENTGPU_TAILSCALE_AUTH_KEY", "tskey-auth-test-marker")
	t.Setenv("RENTGPU_CHILD_UID", "1000")
	t.Setenv("RENTGPU_CHILD_GID", "1000")

	config, err := configFromEnvironment(nil)
	if err != nil {
		t.Fatal(err)
	}
	if config.childUID != 1000 || config.childGID != 1000 {
		t.Fatalf("uid=%d gid=%d", config.childUID, config.childGID)
	}
}

func TestChildProcessActuallyRunsAsTheConfiguredUser(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("privilege separation is Linux-only")
	}
	if os.Geteuid() != 0 {
		t.Skip("dropping privileges requires root")
	}

	// A real spawn, not a configuration assertion. The other tests build a
	// runtimeConfig literal that leaves childUID at zero, so they exercise the
	// root path only and would not notice if the credential never applied.
	const wantUID = 65534
	// Not t.TempDir(): it nests the leaf under a 0700 root-owned parent, so an
	// unprivileged child cannot traverse in. That is the same failure a model
	// directory will produce on a real host if it is not readable by this UID.
	directory, err := os.MkdirTemp("", "rentgpu-child-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(directory) })
	if err := os.Chmod(directory, 0o777); err != nil {
		t.Fatal(err)
	}
	report := filepath.Join(directory, "uid")

	state := newRuntimeState(time.Now())
	config := runtimeConfig{
		childAddr:         "127.0.0.1:1",
		childBinary:       "/bin/sh",
		childArgs:         []string{"-c", "id -u > " + report},
		readinessInterval: 10 * time.Millisecond,
		childUID:          wantUID,
		childGID:          wantUID,
	}
	<-newChildProcess(config, state, log.New(io.Discard, "", 0)).start(context.Background())

	recorded, err := os.ReadFile(report)
	if err != nil {
		t.Fatalf("child produced no uid report: %v", err)
	}
	if got := strings.TrimSpace(string(recorded)); got != "65534" {
		t.Fatalf("child ran as uid %s, want %d", got, wantUID)
	}

	info, err := os.Stat(report)
	if err != nil {
		t.Fatal(err)
	}
	if owner := info.Sys().(*syscall.Stat_t).Uid; owner != wantUID {
		t.Fatalf("child wrote as uid %d, want %d", owner, wantUID)
	}
}

func TestChildCredentialDropsSupplementaryGroups(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("privilege separation is Linux-only")
	}
	credential := childCredential(65534, 65534)
	if credential == nil {
		t.Fatal("no credential for an unprivileged child")
	}
	if credential.Credential.NoSetGroups {
		t.Fatal("NoSetGroups leaves the child holding root's supplementary groups")
	}
}

func TestSecretsAreNotPassedToLlamaChild(t *testing.T) {
	marker := "credential-marker-4af87b"
	environment := []string{
		"PATH=/usr/bin",
		"CUDA_VISIBLE_DEVICES=0",
		"RENTGPU_TAILSCALE_AUTH_KEY=" + marker,
		"RUNPOD_API_KEY=" + marker,
		"TAILSCALE_OAUTH_CLIENT_ID=" + marker,
		"TAILSCALE_OAUTH_CLIENT_SECRET=" + marker,
		"TS_AUTHKEY=" + marker,
		"TS_AUTH_KEY=" + marker,
		"TS_CLIENT_SECRET=" + marker,
	}

	childEnv := childEnvironment(environment, "127.0.0.1:9911")
	serialized := strings.Join(childEnv, "\n")
	if strings.Contains(serialized, marker) {
		t.Fatal("credential escaped through llama child environment")
	}
	if !strings.Contains(serialized, "CUDA_VISIBLE_DEVICES=0") {
		t.Fatal("non-secret runtime environment was removed")
	}
}

func TestTailnetNodeUsesEphemeralEnrollmentConfiguration(t *testing.T) {
	stateDir := t.TempDir() + "/state"
	config := runtimeConfig{
		tailnetHostname: "rentgpu-test-ab12cd",
		tailnetAuthKey:  "tskey-auth-test-marker",
		tailnetStateDir: stateDir,
	}

	node, err := newTailnetNode(config)
	if err != nil {
		t.Fatal(err)
	}
	server, ok := node.(*tsnet.Server)
	if !ok {
		t.Fatalf("tailnet node type = %T", node)
	}
	if server.Hostname != config.tailnetHostname || server.AuthKey != config.tailnetAuthKey {
		t.Fatal("tailnet identity configuration was not preserved")
	}
	if !server.Ephemeral || server.UserLogf == nil || server.Logf != nil {
		t.Fatal("tailnet node is not ephemeral with controlled logging")
	}
}

func waitFor(t *testing.T, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("condition not met before timeout")
}
