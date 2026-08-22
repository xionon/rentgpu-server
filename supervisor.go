package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	defaultListenAddr              = ":8080"
	defaultChildAddr               = "127.0.0.1:8081"
	defaultChildBinary             = "/app/llama-server"
	defaultTailnetStateDir         = "/tmp/rentgpu-tsnet"
	defaultChildUID                = 65534
	defaultChildGID                = 65534
	defaultReadinessInterval       = 250 * time.Millisecond
	defaultAcceleratorProbeTimeout = 10 * time.Second
	defaultIdleCheckInterval       = time.Second
	acceleratorProbeOutputLimit    = 64 * 1024
	podIDPrefixLength              = 6
)

var (
	tailnetHostnamePattern = regexp.MustCompile(`^rentgpu-[a-z0-9](?:[a-z0-9-]{0,53}[a-z0-9])?$`)
	tailnetAuthKeyPattern  = regexp.MustCompile(`^tskey-auth-[A-Za-z0-9-]+$`)
	profileNamePattern     = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)
	podIDPattern           = regexp.MustCompile(`^[a-z0-9]{6,}$`)
	cudaDevicePattern      = regexp.MustCompile(`(?m)^[[:space:]]*CUDA[0-9]+:`)
)

type runtimeConfig struct {
	listenAddr         string
	childAddr          string
	childBinary        string
	childArgs          []string
	tailnetHostname    string
	tailnetAuthKey     string
	tailnetStateDir    string
	childUID           uint32
	childGID           uint32
	requireAccelerator bool
	readinessInterval  time.Duration
	idleTimeout        time.Duration
	idleCheckInterval  time.Duration
	podID              string
}

func configFromEnvironment(args []string) (runtimeConfig, error) {
	tailnetHostname, err := tailnetHostnameFromEnvironment()
	if err != nil {
		return runtimeConfig{}, err
	}
	config := runtimeConfig{
		listenAddr:         envOrDefault("RENTGPU_LISTEN_ADDR", defaultListenAddr),
		childAddr:          envOrDefault("RENTGPU_CHILD_ADDR", defaultChildAddr),
		childBinary:        envOrDefault("RENTGPU_LLAMA_SERVER", defaultChildBinary),
		childArgs:          append([]string(nil), args...),
		tailnetHostname:    tailnetHostname,
		tailnetAuthKey:     os.Getenv("RENTGPU_TAILSCALE_AUTH_KEY"),
		tailnetStateDir:    envOrDefault("RENTGPU_TAILSCALE_STATE_DIR", defaultTailnetStateDir),
		childUID:           defaultChildUID,
		childGID:           defaultChildGID,
		requireAccelerator: true,
		readinessInterval:  defaultReadinessInterval,
		idleCheckInterval:  defaultIdleCheckInterval,
	}

	host, port, err := net.SplitHostPort(config.childAddr)
	if err != nil || port == "" {
		return runtimeConfig{}, errors.New("invalid child address")
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return runtimeConfig{}, errors.New("child address must be loopback")
	}
	if config.childBinary == "" || hasNetworkOverride(config.childArgs) {
		return runtimeConfig{}, errors.New("invalid child configuration")
	}
	if !tailnetHostnamePattern.MatchString(config.tailnetHostname) {
		return runtimeConfig{}, errors.New("invalid tailnet hostname")
	}
	if !tailnetAuthKeyPattern.MatchString(config.tailnetAuthKey) {
		return runtimeConfig{}, errors.New("invalid tailnet auth key")
	}
	if config.tailnetStateDir == "" {
		return runtimeConfig{}, errors.New("invalid tailnet state directory")
	}

	uid, err := unprivilegedIDFromEnvironment("RENTGPU_CHILD_UID", defaultChildUID)
	if err != nil {
		return runtimeConfig{}, err
	}
	gid, err := unprivilegedIDFromEnvironment("RENTGPU_CHILD_GID", defaultChildGID)
	if err != nil {
		return runtimeConfig{}, err
	}
	config.childUID = uid
	config.childGID = gid

	if idleTimeout := os.Getenv("RENTGPU_IDLE_TIMEOUT"); idleTimeout != "" {
		parsed, err := time.ParseDuration(idleTimeout)
		if err != nil || parsed <= 0 {
			return runtimeConfig{}, errors.New("invalid idle timeout")
		}
		podID := strings.ToLower(os.Getenv("RUNPOD_POD_ID"))
		if !podIDPattern.MatchString(podID) || os.Getenv("RUNPOD_API_KEY") == "" {
			return runtimeConfig{}, errors.New("invalid idle deletion configuration")
		}
		config.idleTimeout = parsed
		config.podID = podID
	}

	config.childArgs = append(config.childArgs, "--host", host, "--port", port)
	return config, nil
}

func tailnetHostnameFromEnvironment() (string, error) {
	if hostname := os.Getenv("RENTGPU_TAILSCALE_HOSTNAME"); hostname != "" {
		return hostname, nil
	}

	profile := os.Getenv("RENTGPU_PROFILE")
	podID := strings.ToLower(os.Getenv("RUNPOD_POD_ID"))
	if !profileNamePattern.MatchString(profile) || !podIDPattern.MatchString(podID) {
		return "", errors.New("invalid tailnet identity")
	}
	return "rentgpu-" + profile + "-" + podID[:podIDPrefixLength], nil
}

// unprivilegedIDFromEnvironment refuses zero. Filtering the child's environment
// does not isolate a credential when both processes share a UID: the child can
// read the supervisor's environment through /proc/1/environ and its tailnet
// node keys out of the state directory. The separation is what enforces the
// isolation, so it cannot be configured away.
func unprivilegedIDFromEnvironment(name string, fallback uint32) (uint32, error) {
	value := os.Getenv(name)
	if value == "" {
		return fallback, nil
	}
	parsed, err := strconv.ParseUint(value, 10, 32)
	if err != nil {
		return 0, errors.New("invalid " + name)
	}
	if parsed == 0 {
		return 0, errors.New(name + " must not be root")
	}
	return uint32(parsed), nil
}

func envOrDefault(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	return fallback
}

func hasNetworkOverride(args []string) bool {
	for _, argument := range args {
		if argument == "--host" || argument == "--port" || argument == "-p" ||
			strings.HasPrefix(argument, "--host=") || strings.HasPrefix(argument, "--port=") {
			return true
		}
	}
	return false
}

type supervisor struct {
	state *runtimeState
	proxy *httputil.ReverseProxy
}

func newSupervisor(state *runtimeState, backendURL *url.URL) *supervisor {
	proxy := httputil.NewSingleHostReverseProxy(backendURL)
	proxy.FlushInterval = -1
	proxy.ErrorLog = log.New(io.Discard, "", 0)
	proxy.ErrorHandler = func(writer http.ResponseWriter, _ *http.Request, _ error) {
		http.Error(writer, "inference backend unavailable", http.StatusServiceUnavailable)
	}

	return &supervisor{state: state, proxy: proxy}
}

func (s *supervisor) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	if request.URL.Path == "/status" {
		s.serveStatus(writer, request)
		return
	}

	if isActivityBearingRequest(request) {
		finish, accepted := s.state.beginRequest(time.Now())
		if !accepted {
			http.Error(writer, "inference backend unavailable", http.StatusServiceUnavailable)
			return
		}
		defer finish()
	} else if !s.state.canProxy() {
		http.Error(writer, "inference backend unavailable", http.StatusServiceUnavailable)
		return
	}
	s.proxy.ServeHTTP(writer, request)
}

func isActivityBearingRequest(request *http.Request) bool {
	if request.Method != http.MethodGet && request.Method != http.MethodHead {
		return true
	}
	switch request.URL.Path {
	case "/health", "/metrics", "/v1/models":
		return false
	default:
		return true
	}
}

func (s *supervisor) serveStatus(writer http.ResponseWriter, request *http.Request) {
	if request.Method != http.MethodGet {
		writer.Header().Set("Allow", http.MethodGet)
		http.Error(writer, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	writer.Header().Set("Cache-Control", "no-store")
	writer.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(writer).Encode(s.state.snapshot(time.Now())); err != nil {
		return
	}
}

type childProcess struct {
	config runtimeConfig
	state  *runtimeState
	logger *log.Logger
	client *http.Client
}

func newChildProcess(config runtimeConfig, state *runtimeState, logger *log.Logger) *childProcess {
	return &childProcess{
		config: config,
		state:  state,
		logger: logger,
		client: &http.Client{
			Timeout: 500 * time.Millisecond,
			Transport: &http.Transport{
				Proxy: nil,
			},
		},
	}
}

func (child *childProcess) start(ctx context.Context) <-chan struct{} {
	done := make(chan struct{})
	if child.config.requireAccelerator {
		deviceCount, err := child.probeAccelerator(ctx)
		if err != nil {
			child.state.markAcceleratorUnavailable()
			child.state.markChildExited(time.Now(), -1)
			child.logger.Print("accelerator preflight failed")
			close(done)
			return done
		}
		child.state.markAcceleratorReady(deviceCount)
		child.logger.Printf("accelerator preflight passed (cuda_devices=%d)", deviceCount)
	}

	command := exec.CommandContext(ctx, child.config.childBinary, child.config.childArgs...)
	command.Env = childEnvironment(os.Environ(), child.config.childAddr)
	command.SysProcAttr = childCredential(child.config.childUID, child.config.childGID)
	command.Stdin = nil
	command.Stdout = io.Discard
	command.Stderr = io.Discard

	if err := command.Start(); err != nil {
		child.state.markChildExited(time.Now(), -1)
		child.logger.Print("child failed to start")
		close(done)
		return done
	}

	child.state.markChildRunning(time.Now())
	child.logger.Print("child started")
	go child.monitorReadiness(ctx)
	go func() {
		defer close(done)
		err := command.Wait()
		exitCode := 0
		if err != nil {
			exitCode = -1
			var exitError *exec.ExitError
			if errors.As(err, &exitError) {
				exitCode = exitError.ExitCode()
			}
		}
		child.state.markChildExited(time.Now(), exitCode)
		child.logger.Printf("child exited (code=%d)", exitCode)
	}()
	return done
}

func (child *childProcess) probeAccelerator(ctx context.Context) (int, error) {
	probeCtx, cancel := context.WithTimeout(ctx, defaultAcceleratorProbeTimeout)
	defer cancel()

	command := exec.CommandContext(probeCtx, child.config.childBinary, "--list-devices")
	command.Env = childEnvironment(os.Environ(), child.config.childAddr)
	command.SysProcAttr = childCredential(child.config.childUID, child.config.childGID)
	command.Stdin = nil
	stdout := newCappedBuffer(acceleratorProbeOutputLimit)
	stderr := newCappedBuffer(acceleratorProbeOutputLimit)
	command.Stdout = stdout
	command.Stderr = stderr
	if err := command.Run(); err != nil {
		return 0, errors.New("accelerator probe command failed")
	}

	deviceCount := len(cudaDevicePattern.FindAllString(stdout.String()+"\n"+stderr.String(), -1))
	if deviceCount == 0 {
		return 0, errors.New("no CUDA accelerator detected")
	}
	return deviceCount, nil
}

type cappedBuffer struct {
	buffer bytes.Buffer
	limit  int
}

func newCappedBuffer(limit int) *cappedBuffer {
	return &cappedBuffer{limit: limit}
}

func (buffer *cappedBuffer) Write(data []byte) (int, error) {
	written := len(data)
	if remaining := buffer.limit - buffer.buffer.Len(); remaining > 0 {
		if len(data) > remaining {
			data = data[:remaining]
		}
		_, _ = buffer.buffer.Write(data)
	}
	return written, nil
}

func (buffer *cappedBuffer) String() string {
	return buffer.buffer.String()
}

func childEnvironment(environment []string, childAddr string) []string {
	host, port, _ := net.SplitHostPort(childAddr)
	filtered := make([]string, 0, len(environment)+2)
	for _, entry := range environment {
		if strings.HasPrefix(entry, "LLAMA_ARG_HOST=") || strings.HasPrefix(entry, "LLAMA_ARG_PORT=") ||
			isSecretEnvironmentEntry(entry) {
			continue
		}
		filtered = append(filtered, entry)
	}
	return append(filtered, "LLAMA_ARG_HOST="+host, "LLAMA_ARG_PORT="+port)
}

func isSecretEnvironmentEntry(entry string) bool {
	for _, name := range []string{
		"RENTGPU_TAILSCALE_AUTH_KEY=",
		"RUNPOD_API_KEY=",
		"TAILSCALE_OAUTH_CLIENT_ID=",
		"TAILSCALE_OAUTH_CLIENT_SECRET=",
		"TS_AUTHKEY=",
		"TS_AUTH_KEY=",
		"TS_CLIENT_SECRET=",
	} {
		if strings.HasPrefix(entry, name) {
			return true
		}
	}
	return false
}

func (child *childProcess) monitorReadiness(ctx context.Context) {
	ticker := time.NewTicker(child.config.readinessInterval)
	defer ticker.Stop()

	child.checkReadiness(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if child.state.childExited() {
				return
			}
			child.checkReadiness(ctx)
		}
	}
}

func (child *childProcess) checkReadiness(ctx context.Context) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+child.config.childAddr+"/health", nil)
	if err != nil {
		child.state.setModelReady(false, time.Now())
		return
	}
	response, err := child.client.Do(request)
	if err != nil {
		child.state.setModelReady(false, time.Now())
		return
	}
	_, _ = io.Copy(io.Discard, response.Body)
	_ = response.Body.Close()
	child.state.setModelReady(response.StatusCode >= 200 && response.StatusCode < 300, time.Now())
}
