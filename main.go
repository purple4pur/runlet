// Runlet: runs predefined commands triggered over HTTP.
package main

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"gopkg.in/yaml.v3"
)

// defaultCap caps each of stdout/stderr so a chatty command can't OOM the server.
const defaultCap = 1 << 20 // 1 MiB

type config struct {
	Listen   string             `json:"listen"`
	Commands map[string]command `json:"commands"`
}

type command struct {
	Cmd     string   `json:"cmd"`
	Args    []string `json:"args,omitempty"`
	Dir     string   `json:"dir,omitempty"`
	Timeout string   `json:"timeout,omitempty"`
}

type result struct {
	Exit      int    `json:"exit"`
	Stdout    string `json:"stdout"`
	Stderr    string `json:"stderr"`
	Truncated bool   `json:"truncated,omitempty"`
	Ms        int64  `json:"ms"`
	Killed    bool   `json:"killed"`
	At        string `json:"at"`
	Error     string `json:"error,omitempty"`
}

type server struct {
	cfg     *config
	token   string
	timeout time.Duration
	sem     chan struct{} // run slots; nil means no limit
}

// version is injected at build time: -ldflags "-X main.version=<tag>".
var version = "dev"

func main() {
	cfgPath := flag.String("config", "config.yaml", "path to config file")
	defTimeout := flag.Duration("timeout", 60*time.Second, "default command timeout")
	maxConcurrent := flag.Int("max-concurrent", 4, "max concurrent command runs, 0 = unlimited")
	port := flag.Int("port", 0, "listen port (overrides config listen)")
	showVersion := flag.Bool("version", false, "print version and exit")
	flag.Parse()

	if *showVersion {
		fmt.Printf("runlet %s\n", version)
		return
	}
	if *defTimeout <= 0 {
		log.Fatal("--timeout must be positive")
	}
	if *maxConcurrent < 0 {
		log.Fatal("--max-concurrent must not be negative")
	}

	cfg, err := loadConfig(*cfgPath)
	if err != nil {
		log.Fatal(err)
	}
	if *port != 0 {
		cfg.Listen = overridePort(cfg.Listen, *port)
	}
	s := newServer(cfg, os.Getenv("RUNLET_TOKEN"), *defTimeout, *maxConcurrent)
	if s.token == "" {
		log.Println("WARNING: RUNLET_TOKEN not set - auth disabled")
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", s.handleHealth)
	mux.HandleFunc("GET /commands", s.auth(s.handleCommands))
	mux.HandleFunc("POST /run/{name}", s.auth(s.handleRun))

	srv := &http.Server{
		Addr:              cfg.Listen,
		Handler:           logRequests(mux),
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       60 * time.Second,
		// No WriteTimeout: a command may legitimately run for minutes.
	}
	log.Printf("runlet %s listening on %s", version, cfg.Listen)
	log.Fatal(srv.ListenAndServe())
}

// newServer builds a server. A maxConcurrent of 0 disables the run limit.
func newServer(cfg *config, token string, timeout time.Duration, maxConcurrent int) *server {
	s := &server{cfg: cfg, token: token, timeout: timeout}
	if maxConcurrent > 0 {
		s.sem = make(chan struct{}, maxConcurrent)
	}
	return s
}

// acquire reserves a run slot. It reports false when every slot is busy.
func (s *server) acquire() bool {
	if s.sem == nil {
		return true
	}
	select {
	case s.sem <- struct{}{}:
		return true
	default:
		return false
	}
}

func (s *server) release() {
	if s.sem != nil {
		<-s.sem
	}
}

// logRequests logs every request: method, path, source address, status, duration.
func logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		sw := &statusWriter{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(sw, r)
		// Quote the path: net/url decodes %0d%0a into the path, so an
		// unquoted request target can inject log lines.
		log.Printf("%s %q from %s -> %d %s (%s)", r.Method, r.URL.Path, r.RemoteAddr, sw.status, http.StatusText(sw.status), time.Since(start))
	})
}

// statusWriter captures the response status code written by a handler.
type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(code int) {
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

func loadConfig(path string) (*config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var cfg config
	if err := yaml.Unmarshal(b, &cfg); err != nil {
		return nil, err
	}
	if cfg.Listen == "" {
		cfg.Listen = ":8080"
	}
	if len(cfg.Commands) == 0 {
		return nil, errors.New("config: no commands defined")
	}
	for name, c := range cfg.Commands {
		if c.Cmd == "" {
			return nil, fmt.Errorf("config: command %q missing cmd", name)
		}
		if strings.Contains(c.Cmd, "\n") && len(c.Args) > 0 {
			return nil, fmt.Errorf("config: command %q: args not allowed with multi-line cmd", name)
		}
		if c.Timeout != "" {
			d, err := time.ParseDuration(c.Timeout)
			if err != nil {
				return nil, fmt.Errorf("config: command %q: %v", name, err)
			}
			if d <= 0 {
				return nil, fmt.Errorf("config: command %q: timeout must be positive", name)
			}
		}
		if c.Dir != "" {
			st, err := os.Stat(c.Dir)
			if err != nil {
				return nil, fmt.Errorf("config: command %q: dir: %v", name, err)
			}
			if !st.IsDir() {
				return nil, fmt.Errorf("config: command %q: dir %q is not a directory", name, c.Dir)
			}
		}
	}
	return &cfg, nil
}

// overridePort swaps the port in a listen address, keeping the host.
func overridePort(listen string, port int) string {
	host, _, err := net.SplitHostPort(listen)
	if err != nil {
		return fmt.Sprintf(":%d", port)
	}
	return net.JoinHostPort(host, strconv.Itoa(port))
}

// auth requires a bearer token unless none is configured.
func (s *server) auth(next http.HandlerFunc) http.HandlerFunc {
	if s.token == "" {
		return next
	}
	return func(w http.ResponseWriter, r *http.Request) {
		// RFC 9110: the auth scheme is case-insensitive.
		scheme, cred, ok := strings.Cut(r.Header.Get("Authorization"), " ")
		if !ok || !strings.EqualFold(scheme, "Bearer") ||
			subtle.ConstantTimeCompare([]byte(cred), []byte(s.token)) != 1 {
			writeErr(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		next(w, r)
	}
}

func (s *server) handleRun(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	c, ok := s.cfg.Commands[name]
	if !ok {
		writeErr(w, http.StatusNotFound, "unknown command")
		return
	}
	if !s.acquire() {
		writeErr(w, http.StatusTooManyRequests, "too many concurrent runs")
		return
	}
	defer s.release()
	timeout := s.timeout
	if c.Timeout != "" {
		timeout, _ = time.ParseDuration(c.Timeout) // validated in loadConfig
	}
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()

	cmdName, cmdArgs := c.Cmd, c.Args
	if strings.Contains(c.Cmd, "\n") {
		// GitHub Actions style block: bash -c with fail-on-first-error.
		// pipefail stays opt-in: without it a pipeline exits with the
		// status of its last command, which is what bash does natively.
		cmdName, cmdArgs = "bash", []string{"-c", "set -e\n" + c.Cmd}
	}
	proc := exec.CommandContext(ctx, cmdName, cmdArgs...)
	proc.Dir = c.Dir
	proc.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	// An escaped descendant (setsid, a daemonizer) leaves the process
	// group and keeps the output pipes open. Without this bound, Wait
	// blocks for as long as that descendant lives.
	proc.WaitDelay = 5 * time.Second
	out, errBuf := &cappedWriter{left: defaultCap}, &cappedWriter{left: defaultCap}
	proc.Stdout, proc.Stderr = out, errBuf

	// Start before registering the kill callback: the callback reads the
	// pid, and Command fills in Process only inside Start, so a
	// concurrent read would race. CommandContext already kills the direct
	// process; also kill the whole group so script children can't outlive
	// the timeout and so pipes held by them close, letting Wait return.
	start := time.Now()
	runErr := proc.Start()
	if runErr == nil {
		pid := proc.Process.Pid
		stopKill := context.AfterFunc(ctx, func() {
			syscall.Kill(-pid, syscall.SIGKILL)
		})
		runErr = proc.Wait()
		stopKill()
	}

	res := result{Ms: time.Since(start).Milliseconds(), At: start.UTC().Format(time.RFC3339)}
	switch {
	case runErr == nil:
		res.Exit = 0
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		res.Exit = -1
		res.Killed = true
	default:
		var ee *exec.ExitError
		if errors.As(runErr, &ee) {
			res.Exit = ee.ExitCode()
		} else {
			res.Exit = -1
			res.Error = runErr.Error()
		}
	}
	res.Stdout, res.Stderr = out.buf.String(), errBuf.buf.String()
	res.Truncated = out.dropped > 0 || errBuf.dropped > 0
	writeJSON(w, http.StatusOK, res)
}

func (s *server) handleCommands(w http.ResponseWriter, r *http.Request) {
	names := make([]string, 0, len(s.cfg.Commands))
	for n := range s.cfg.Commands {
		names = append(names, n)
	}
	sort.Strings(names)
	writeJSON(w, http.StatusOK, names)
}

func (s *server) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

// cappedWriter keeps the first left bytes of a stream and counts the rest.
type cappedWriter struct {
	buf     bytes.Buffer
	left    int
	dropped int
}

func (w *cappedWriter) Write(p []byte) (int, error) {
	n := len(p)
	if n > w.left {
		w.dropped += n - w.left
		n = w.left
	}
	w.buf.Write(p[:n])
	w.left -= n
	return len(p), nil
}
