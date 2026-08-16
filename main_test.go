package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const testDefaultTimeout = 200 * time.Millisecond

func newTestServer(t *testing.T, token string) *httptest.Server {
	t.Helper()
	cfg := &config{
		Commands: map[string]command{
			"ok":      {Cmd: "sh", Args: []string{"-c", "echo hello"}, Timeout: "5s"},
			"fail":    {Cmd: "sh", Args: []string{"-c", "echo boom >&2; exit 3"}},
			"slow":    {Cmd: "sleep", Args: []string{"2"}},
			"chatty":  {Cmd: "sh", Args: []string{"-c", "dd if=/dev/zero bs=1048576 count=3 2>/dev/null | tr '\\0' 'a'"}, Timeout: "10s"},
			"missing": {Cmd: "definitely-not-a-real-binary-xyz"},
		},
	}
	s := &server{cfg: cfg, token: token, timeout: testDefaultTimeout}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", s.handleHealth)
	mux.HandleFunc("GET /commands", s.auth(s.handleCommands))
	mux.HandleFunc("POST /run/{name}", s.auth(s.handleRun))
	ts := httptest.NewServer(mux)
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

func TestOutputCap(t *testing.T) {
	ts := newTestServer(t, "")
	res, _ := post(t, ts.URL+"/run/chatty", "")
	if len(res.Stdout) != defaultCap {
		t.Errorf("stdout len = %d, want %d", len(res.Stdout), defaultCap)
	}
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
	want := []string{"chatty", "fail", "missing", "ok", "slow"}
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
	cases := []struct{ listen string; port int; want string }{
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
