package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const testDefaultTimeout = 200 * time.Millisecond

func newTestServer(t *testing.T, token string) *httptest.Server {
	t.Helper()
	return serve(t, token, &config{
		Commands: map[string]command{
			"ok":       {Cmd: "sh", Args: []string{"-c", "echo hello"}, Timeout: "5s"},
			"fail":     {Cmd: "sh", Args: []string{"-c", "echo boom >&2; exit 3"}},
			"slow":     {Cmd: "sleep", Args: []string{"2"}},
			"chatty":   {Cmd: "sh", Args: []string{"-c", "dd if=/dev/zero bs=1048576 count=3 2>/dev/null | tr '\\0' 'a'"}, Timeout: "10s"},
			"missing":  {Cmd: "definitely-not-a-real-binary-xyz"},
			"bashism":  {Cmd: "if [[ 1 == 1 ]]; then\n  echo yes\nfi", Timeout: "5s"},
			"multi":    {Cmd: "echo one\necho two", Timeout: "5s"},
			"failfast": {Cmd: "echo start\nexit 7\necho never", Timeout: "5s"},
			"pipe":     {Cmd: "false | cat\n", Timeout: "5s"},
		},
	})
}

func serve(t *testing.T, token string, cfg *config) *httptest.Server {
	t.Helper()
	return serveLimit(t, cfg, token, testDefaultTimeout, 0)
}

func serveLimit(t *testing.T, cfg *config, token string, timeout time.Duration, maxConcurrent int) *httptest.Server {
	t.Helper()
	s := newServer(cfg, token, timeout, maxConcurrent)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", s.handleHealth)
	mux.HandleFunc("GET /commands", s.auth(s.handleCommands))
	mux.HandleFunc("POST /run/{name}", s.auth(s.handleRun))
	ts := httptest.NewServer(logRequests(mux))
	t.Cleanup(ts.Close)
	return ts
}

func post(t *testing.T, url, token string) (*result, int) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var res result
	if err := json.NewDecoder(resp.Body).Decode(&res); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	return &res, resp.StatusCode
}

func TestRunSuccess(t *testing.T) {
	ts := newTestServer(t, "")
	res, status := post(t, ts.URL+"/run/ok", "")
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200", status)
	}
	if res.Exit != 0 {
		t.Errorf("exit = %d, want 0", res.Exit)
	}
	if res.Stdout != "hello\n" {
		t.Errorf("stdout = %q, want %q", res.Stdout, "hello\n")
	}
	if res.Error != "" {
		t.Errorf("error = %q, want empty", res.Error)
	}
	if res.Ms < 0 || res.At == "" {
		t.Errorf("ms/at missing: %+v", res)
	}
}

func TestRunFailure(t *testing.T) {
	ts := newTestServer(t, "")
	res, status := post(t, ts.URL+"/run/fail", "")
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200", status)
	}
	if res.Exit != 3 {
		t.Errorf("exit = %d, want 3", res.Exit)
	}
	if res.Stderr != "boom\n" {
		t.Errorf("stderr = %q, want %q", res.Stderr, "boom\n")
	}
}

func TestRunUnknownCommand(t *testing.T) {
	ts := newTestServer(t, "")
	res, status := post(t, ts.URL+"/run/nope", "")
	if status != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", status)
	}
	if res.Error != "unknown command" {
		t.Errorf("error = %q, want %q", res.Error, "unknown command")
	}
}

func TestRunMissingBinary(t *testing.T) {
	ts := newTestServer(t, "")
	res, _ := post(t, ts.URL+"/run/missing", "")
	if res.Exit != -1 {
		t.Errorf("exit = %d, want -1", res.Exit)
	}
	if res.Error == "" {
		t.Error("error = empty, want spawn error message")
	}
}

func TestRunTimeout(t *testing.T) {
	ts := newTestServer(t, "")
	res, _ := post(t, ts.URL+"/run/slow", "")
	if !res.Killed {
		t.Error("killed = false, want true")
	}
	if res.Exit != -1 {
		t.Errorf("exit = %d, want -1", res.Exit)
	}
}

func TestRunConcurrencyLimit(t *testing.T) {
	started := filepath.Join(t.TempDir(), "started")
	cfg := &config{Commands: map[string]command{
		"hold": {Cmd: fmt.Sprintf("touch %s\nsleep 30", started), Timeout: "500ms"},
	}}
	ts := serveLimit(t, cfg, "", testDefaultTimeout, 1)

	first := make(chan error, 1)
	go func() {
		resp, err := http.Post(ts.URL+"/run/hold", "", nil)
		if err == nil {
			resp.Body.Close()
		}
		first <- err
	}()

	// Wait until the first run holds the only slot.
	deadline := time.Now().Add(2 * time.Second)
	for {
		if _, err := os.Stat(started); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("first run did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}

	resp, err := http.Post(ts.URL+"/run/hold", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Errorf("second run: status = %d, want 429", resp.StatusCode)
	}
	if err := <-first; err != nil {
		t.Fatal(err)
	}

	// The slot is free again after the first run ends.
	if _, status := post(t, ts.URL+"/run/hold", ""); status != http.StatusOK {
		t.Errorf("after release: status = %d, want 200", status)
	}
}

func TestOutputCap(t *testing.T) {
	ts := newTestServer(t, "")
	res, _ := post(t, ts.URL+"/run/chatty", "")
	if len(res.Stdout) != defaultCap {
		t.Errorf("stdout len = %d, want %d", len(res.Stdout), defaultCap)
	}
	if !res.Truncated {
		t.Error("truncated = false, want true")
	}
}

func TestCappedWriter(t *testing.T) {
	w := &cappedWriter{left: 4}
	n, err := w.Write([]byte("abcdef"))
	if n != 6 || err != nil {
		t.Fatalf("Write = %d, %v; want 6, nil", n, err)
	}
	if w.buf.String() != "abcd" {
		t.Errorf("buf = %q, want %q", w.buf.String(), "abcd")
	}
	if w.dropped != 2 {
		t.Errorf("dropped = %d, want 2", w.dropped)
	}
}

func getStatus(t *testing.T, url, token string) int {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	return resp.StatusCode
}

func TestAuth(t *testing.T) {
	ts := newTestServer(t, "secret")
	if _, status := post(t, ts.URL+"/run/ok", ""); status != http.StatusUnauthorized {
		t.Errorf("no token: status = %d, want 401", status)
	}
	if _, status := post(t, ts.URL+"/run/ok", "wrong"); status != http.StatusUnauthorized {
		t.Errorf("wrong token: status = %d, want 401", status)
	}
	if _, status := post(t, ts.URL+"/run/ok", "secret"); status != http.StatusOK {
		t.Errorf("right token: status = %d, want 200", status)
	}

	req, err := http.NewRequest(http.MethodPost, ts.URL+"/run/ok", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "bearer secret")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("lowercase scheme: status = %d, want 200", resp.StatusCode)
	}
	if status := getStatus(t, ts.URL+"/commands", ""); status != http.StatusUnauthorized {
		t.Errorf("/commands without token: status = %d, want 401", status)
	}
	if status := getStatus(t, ts.URL+"/commands", "secret"); status != http.StatusOK {
		t.Errorf("/commands with token: status = %d, want 200", status)
	}
	if status := getStatus(t, ts.URL+"/health", ""); status != http.StatusOK {
		t.Errorf("/health without token: status = %d, want 200", status)
	}
}

func TestHealth(t *testing.T) {
	ts := newTestServer(t, "")
	resp, err := http.Get(ts.URL + "/health")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("status = %d, want 200", resp.StatusCode)
	}
}

func TestCommands(t *testing.T) {
	ts := newTestServer(t, "")
	resp, err := http.Get(ts.URL + "/commands")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var names []string
	if err := json.NewDecoder(resp.Body).Decode(&names); err != nil {
		t.Fatal(err)
	}
	want := []string{"bashism", "chatty", "fail", "failfast", "missing", "multi", "ok", "pipe", "slow"}
	if strings.Join(names, ",") != strings.Join(want, ",") {
		t.Errorf("names = %v, want %v", names, want)
	}
}

func TestLoadConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(`listen: ":9090"
commands:
  hi:
    cmd: echo
    args: [hello]
    timeout: 3s
`), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Listen != ":9090" {
		t.Errorf("listen = %q, want :9090", cfg.Listen)
	}
	c := cfg.Commands["hi"]
	if c.Cmd != "echo" || len(c.Args) != 1 || c.Args[0] != "hello" || c.Timeout != "3s" {
		t.Errorf("command = %+v, want echo hello with 3s timeout", c)
	}
}

func TestOverridePort(t *testing.T) {
	cases := []struct {
		listen string
		port   int
		want   string
	}{
		{":8080", 9090, ":9090"},
		{"127.0.0.1:8080", 9090, "127.0.0.1:9090"},
		{"8080", 9090, ":9090"},
	}
	for _, tc := range cases {
		if got := overridePort(tc.listen, tc.port); got != tc.want {
			t.Errorf("overridePort(%q, %d) = %q, want %q", tc.listen, tc.port, got, tc.want)
		}
	}
}

func TestRunMultiLine(t *testing.T) {
	ts := newTestServer(t, "")
	res, _ := post(t, ts.URL+"/run/multi", "")
	if res.Exit != 0 {
		t.Errorf("exit = %d, want 0", res.Exit)
	}
	if res.Stdout != "one\ntwo\n" {
		t.Errorf("stdout = %q, want %q", res.Stdout, "one\ntwo\n")
	}
}

func TestRunMultiLineFailsFast(t *testing.T) {
	ts := newTestServer(t, "")
	res, _ := post(t, ts.URL+"/run/failfast", "")
	if res.Exit != 7 {
		t.Errorf("exit = %d, want 7", res.Exit)
	}
	if res.Stdout != "start\n" {
		t.Errorf("stdout = %q, want %q (set -e must stop at exit 7)", res.Stdout, "start\n")
	}
	if strings.Contains(res.Stdout, "never") {
		t.Errorf("stdout = %q, set -e must skip commands after failure", res.Stdout)
	}
}

func TestRunMultiLinePipeLastCommandWins(t *testing.T) {
	// bash without pipefail: a pipeline reports the last command's exit code.
	// pipefail is opt-in, so a failing stage does not fail the script by
	// default.
	ts := newTestServer(t, "")
	res, _ := post(t, ts.URL+"/run/pipe", "")
	if res.Exit != 0 {
		t.Fatalf("exit = %d, want 0 (last command in pipeline wins); res=%+v", res.Exit, res)
	}
}

func TestRunMultiLineUsesBash(t *testing.T) {
	// [[ ]] is a bash builtin; busybox sh rejects it. A passing block proves
	// the default shell is bash.
	ts := newTestServer(t, "")
	res, _ := post(t, ts.URL+"/run/bashism", "")
	if res.Exit != 0 || res.Stdout != "yes\n" {
		t.Fatalf("exit = %d, stdout = %q, want 0, %q (bash required); res=%+v", res.Exit, res.Stdout, "yes\n", res)
	}
}

func TestRunMultiLineTimeoutKillsChildren(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	// A one-second budget still proves the kill, and gives bash time to
	// start and write the pid file on a loaded runner.
	cfg := &config{Commands: map[string]command{
		"kid": {Cmd: fmt.Sprintf("sleep 30 &\necho $! > %s\nwait", pidFile), Timeout: "1s"},
	}}
	ts := serve(t, "", cfg)

	res, _ := post(t, ts.URL+"/run/kid", "")
	if !res.Killed {
		t.Fatal("killed = false, want true")
	}
	b, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("read pid file: %v", err)
	}
	pid := strings.TrimSpace(string(b))
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if childGone(pid) {
			return // child reaped by process-group kill
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Errorf("child process %s still alive after timeout kill", pid)
}

// childGone reports whether a pid no longer exists or is a zombie (some
// container inits never reap orphans, leaving them as defunct entries).
func childGone(pid string) bool {
	b, err := os.ReadFile(filepath.Join("/proc", pid, "stat"))
	if err != nil {
		return true
	}
	i := strings.LastIndexByte(string(b), ')')
	return i+2 < len(b) && b[i+2] == 'Z'
}

func TestLoadConfigRejectsNonPositiveTimeout(t *testing.T) {
	for _, timeout := range []string{"0s", "-1s"} {
		path := filepath.Join(t.TempDir(), "config.yaml")
		body := "commands:\n  bad:\n    cmd: echo\n    timeout: " + timeout + "\n"
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := loadConfig(path); err == nil {
			t.Errorf("timeout %q: loadConfig succeeded, want error", timeout)
		}
	}
}

func TestLoadConfigGuards(t *testing.T) {
	cases := []struct {
		name string
		body string
		want string // expected error substring, empty means success
	}{
		{"default listen", "commands:\n  hi:\n    cmd: echo\n", ""},
		{"no commands", "listen: \":8080\"\n", "no commands defined"},
		{"missing cmd", "commands:\n  bad:\n    args: [x]\n", "missing cmd"},
	}
	for _, tc := range cases {
		path := filepath.Join(t.TempDir(), "config.yaml")
		if err := os.WriteFile(path, []byte(tc.body), 0o644); err != nil {
			t.Fatal(err)
		}
		cfg, err := loadConfig(path)
		if tc.want == "" {
			if err != nil {
				t.Errorf("%s: loadConfig error: %v", tc.name, err)
				continue
			}
			if cfg.Listen != ":8080" {
				t.Errorf("%s: listen = %q, want :8080", tc.name, cfg.Listen)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: error = %v, want %q", tc.name, err, tc.want)
		}
	}
}

func TestLoadConfigAcceptsMultiLine(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	body := "commands:\n  deploy:\n    cmd: |\n      echo one\n      echo two\n"
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Commands["deploy"].Cmd; !strings.Contains(got, "echo two") {
		t.Errorf("cmd = %q, want the multi-line body preserved", got)
	}
}

func TestLoadConfigRejectsBadDir(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing")
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{missing, file} {
		path := filepath.Join(t.TempDir(), "config.yaml")
		body := "commands:\n  bad:\n    cmd: echo\n    dir: " + dir + "\n"
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := loadConfig(path); err == nil {
			t.Errorf("dir %q: loadConfig succeeded, want error", dir)
		}
	}
}

func TestLoadConfigRejectsArgsWithMultiLine(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("commands:\n  bad:\n    cmd: |\n      echo hi\n    args: [x]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := loadConfig(path)
	if err == nil || !strings.Contains(err.Error(), "args not allowed with multi-line cmd") {
		t.Errorf("error = %v, want args-not-allowed error", err)
	}
}

// syncBuffer is a bytes.Buffer safe for concurrent writes and reads.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestRequestLogging(t *testing.T) {
	var buf syncBuffer
	old := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(old)

	ts := newTestServer(t, "")
	resp, err := http.Get(ts.URL + "/health")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if _, status := post(t, ts.URL+"/run/nope", ""); status != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", status)
	}

	out := buf.String()
	for _, want := range []string{
		`GET "/health" from 127.0.0.1:`,
		"-> 200 OK (",
		`POST "/run/nope" from 127.0.0.1:`,
		"-> 404 Not Found (",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("log = %q, missing %q", out, want)
		}
	}

	// A percent-encoded CRLF must not start a new log line.
	conn, err := net.Dial("tcp", strings.TrimPrefix(ts.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	raw := "GET /a%0d%0aFAKE%20LINE HTTP/1.1\r\nHost: x\r\nConnection: close\r\n\r\n"
	if _, err := conn.Write([]byte(raw)); err != nil {
		t.Fatal(err)
	}
	conn.Read(make([]byte, 512))

	want := `/a\r\nFAKE LINE`
	deadline := time.Now().Add(2 * time.Second)
	for !strings.Contains(buf.String(), want) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	out = buf.String()
	if !strings.Contains(out, want) {
		t.Errorf("log = %q, missing escaped path %q", out, want)
	}
	if strings.Contains(out, "\nFAKE") {
		t.Errorf("log = %q, forged line present", out)
	}
}
