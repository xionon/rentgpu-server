package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
)

const (
	ollamaBinary = "/bin/ollama"
	ollamaAddr   = "127.0.0.1:11435"
)

var (
	sha256Pattern = regexp.MustCompile(`^[0-9a-f]{64}$`)
	modelPattern  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`)
)

func main() {
	if len(os.Args) == 2 && os.Args[1] == "--list-devices" {
		probeAccelerator()
		return
	}

	listenAddr, err := parseListenAddr(os.Args[1:])
	if err != nil {
		os.Exit(2)
	}
	modelURL := os.Getenv("RENTGPU_MODEL_URL")
	modelSHA := os.Getenv("RENTGPU_MODEL_SHA256")
	modelName := os.Getenv("RENTGPU_MODEL_NAME")
	if !strings.HasPrefix(modelURL, "https://") || !sha256Pattern.MatchString(modelSHA) || !modelPattern.MatchString(modelName) {
		os.Exit(2)
	}

	workdir := os.Getenv("RENTGPU_MODEL_WORKDIR")
	if workdir == "" {
		workdir = "/workspace/storyforge-ollama"
	}
	if !filepath.IsAbs(workdir) {
		os.Exit(2)
	}
	if err := os.MkdirAll(filepath.Join(workdir, "models"), 0o700); err != nil {
		os.Exit(1)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ollamaEnv := ollamaEnvironment(os.Environ(), workdir)
	ollama := exec.CommandContext(ctx, ollamaBinary, "serve")
	ollama.Env = ollamaEnv
	ollama.Stdin = nil
	ollama.Stdout = io.Discard
	ollama.Stderr = io.Discard
	ollama.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := ollama.Start(); err != nil {
		os.Exit(1)
	}
	defer func() {
		cancel()
		_ = ollama.Wait()
	}()

	var ready atomic.Bool
	backend, _ := url.Parse("http://" + ollamaAddr)
	proxy := httputil.NewSingleHostReverseProxy(backend)
	proxy.ErrorLog = nil
	server := &http.Server{
		Addr: listenAddr,
		Handler: http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			if request.URL.Path == "/health" {
				if ready.Load() {
					writer.WriteHeader(http.StatusOK)
					return
				}
				http.Error(writer, "model unavailable", http.StatusServiceUnavailable)
				return
			}
			if !ready.Load() {
				http.Error(writer, "model unavailable", http.StatusServiceUnavailable)
				return
			}
			proxy.ServeHTTP(writer, request)
		}),
	}
	listener, err := net.Listen("tcp", listenAddr)
	if err != nil {
		os.Exit(1)
	}

	bootstrapDone := make(chan error, 1)
	go func() {
		bootstrapDone <- bootstrapModel(ctx, modelURL, modelSHA, modelName, workdir, ollamaEnv)
	}()
	go func() {
		if err := <-bootstrapDone; err != nil {
			cancel()
			_ = server.Close()
			return
		}
		ready.Store(true)
	}()

	if err := server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
		os.Exit(1)
	}
}

func parseListenAddr(arguments []string) (string, error) {
	var host, port string
	for index := 0; index < len(arguments); index++ {
		switch arguments[index] {
		case "--host":
			index++
			if index >= len(arguments) {
				return "", errors.New("missing host")
			}
			host = arguments[index]
		case "--port":
			index++
			if index >= len(arguments) {
				return "", errors.New("missing port")
			}
			port = arguments[index]
		default:
			return "", errors.New("unsupported argument")
		}
	}
	address := net.JoinHostPort(host, port)
	parsedHost, parsedPort, err := net.SplitHostPort(address)
	if err != nil || parsedPort == "" {
		return "", errors.New("invalid listen address")
	}
	ip := net.ParseIP(parsedHost)
	if ip == nil || !ip.IsLoopback() {
		return "", errors.New("listen address must be loopback")
	}
	return address, nil
}

func probeAccelerator() {
	output, err := exec.Command("nvidia-smi", "-L").Output()
	if err != nil {
		os.Exit(1)
	}
	count := 0
	for _, line := range strings.Split(string(output), "\n") {
		if strings.HasPrefix(line, "GPU ") {
			fmt.Printf("CUDA%d: available\n", count)
			count++
		}
	}
	if count == 0 {
		os.Exit(1)
	}
}

func bootstrapModel(ctx context.Context, modelURL, expectedSHA, modelName, workdir string, environment []string) error {
	if err := waitForOllama(ctx); err != nil {
		return err
	}
	ggufPath := filepath.Join(workdir, "model.gguf")
	if err := downloadAndVerify(ctx, modelURL, expectedSHA, ggufPath); err != nil {
		return err
	}
	defer os.Remove(ggufPath)

	modelfilePath := filepath.Join(workdir, "Modelfile")
	if err := os.WriteFile(modelfilePath, []byte("FROM "+ggufPath+"\n"), 0o600); err != nil {
		return err
	}
	defer os.Remove(modelfilePath)

	command := exec.CommandContext(ctx, ollamaBinary, "create", modelName, "-f", modelfilePath)
	command.Env = environment
	command.Stdin = nil
	command.Stdout = io.Discard
	command.Stderr = io.Discard
	return command.Run()
}

func waitForOllama(ctx context.Context) error {
	client := &http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{Proxy: nil}}
	deadline := time.NewTimer(2 * time.Minute)
	defer deadline.Stop()
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	for {
		request, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+ollamaAddr+"/api/tags", nil)
		response, err := client.Do(request)
		if err == nil {
			_, _ = io.Copy(io.Discard, response.Body)
			_ = response.Body.Close()
			if response.StatusCode >= 200 && response.StatusCode < 300 {
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline.C:
			return errors.New("ollama startup timed out")
		case <-ticker.C:
		}
	}
}

func downloadAndVerify(ctx context.Context, modelURL, expectedSHA, destination string) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, modelURL, nil)
	if err != nil {
		return err
	}
	client := &http.Client{Timeout: 45 * time.Minute}
	response, err := client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return errors.New("model download failed")
	}

	temporary := destination + ".partial"
	file, err := os.OpenFile(temporary, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	hash := sha256.New()
	_, copyErr := io.Copy(io.MultiWriter(file, hash), response.Body)
	closeErr := file.Close()
	if copyErr != nil {
		_ = os.Remove(temporary)
		return copyErr
	}
	if closeErr != nil {
		_ = os.Remove(temporary)
		return closeErr
	}
	if hex.EncodeToString(hash.Sum(nil)) != expectedSHA {
		_ = os.Remove(temporary)
		return errors.New("model checksum mismatch")
	}
	return os.Rename(temporary, destination)
}

func ollamaEnvironment(environment []string, workdir string) []string {
	filtered := make([]string, 0, len(environment)+4)
	for _, entry := range environment {
		if strings.HasPrefix(entry, "OLLAMA_HOST=") || strings.HasPrefix(entry, "OLLAMA_MODELS=") ||
			strings.HasPrefix(entry, "RENTGPU_MODEL_URL=") || strings.HasPrefix(entry, "RENTGPU_MODEL_SHA256=") {
			continue
		}
		filtered = append(filtered, entry)
	}
	return append(filtered,
		"OLLAMA_HOST="+ollamaAddr,
		"OLLAMA_MODELS="+filepath.Join(workdir, "models"),
		"OLLAMA_FLASH_ATTENTION=1",
		"OLLAMA_CONTEXT_LENGTH=32768",
	)
}
