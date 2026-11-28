package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"wisp/internal/config"
)

const actionMountTarget = "/run/wisp/host-actions"
const maxActionInput = 32768

func actionSocketPath(dir string) (string, error) {
	name := filepath.Join(dir, "broker.sock")
	// Linux sun_path is 108 bytes including the terminating NUL.
	if len(name) >= 108 {
		return "", fmt.Errorf("host action socket path is too long; use a shorter XDG_RUNTIME_DIR (or TMPDIR when XDG_RUNTIME_DIR is unset)")
	}
	return name, nil
}

const actionClient = `#!/bin/sh
set -eu
socket=/run/wisp/host-actions/broker.sock
request() { curl -q --silent --show-error --fail-with-body --noproxy '*' --globoff --max-time 310 --unix-socket "$socket" "$@"; }
if [ "$#" -eq 1 ] && [ "$1" = --list ]; then
  exec curl -q --silent --show-error --fail-with-body --noproxy '*' --max-time 5 --unix-socket "$socket" http://localhost/actions
fi
if [ "$#" -lt 1 ] || [ "$#" -gt 2 ]; then
  echo "usage: $0 --list | ACTION [JSON_OBJECT|-]" >&2
  exit 2
fi
case "$1" in ''|*[!a-zA-Z0-9_-]*) echo 'invalid action name' >&2; exit 2;; esac
if [ "$#" -eq 1 ]; then input='{}'; else input="$2"; fi
if [ "$input" = - ]; then
  request --header 'Content-Type: application/json' --data-binary @- "http://localhost/actions/$1"
else
  # A leading @ in --data-binary is a filename, not literal input.
  printf '%s' "$input" | request --header 'Content-Type: application/json' --data-binary @- "http://localhost/actions/$1"
fi
`

type actionResult struct {
	Stdout    string `json:"stdout"`
	Stderr    string `json:"stderr"`
	ExitCode  int    `json:"exit_code"`
	TimedOut  bool   `json:"timed_out"`
	Truncated bool   `json:"truncated"`
	Error     string `json:"error,omitempty"`
}

type actionDescription struct {
	Name   string            `json:"name"`
	Inputs map[string]string `json:"inputs"`
}

func startActionBroker(ctx context.Context, dir string, actions map[string]config.Action, env []string) (func(), error) {
	name, err := actionSocketPath(dir)
	if err != nil {
		return nil, err
	}
	listener, err := net.Listen("unix", name)
	if err != nil {
		return nil, fmt.Errorf("listen on host action socket: %w", err)
	}
	if err := os.Chmod(name, 0600); err != nil {
		_ = listener.Close()
		return nil, err
	}
	brokerCtx, cancel := context.WithCancel(ctx)
	server := &http.Server{
		Handler:           actionHandler(actions, env),
		BaseContext:       func(net.Listener) context.Context { return brokerCtx },
		ReadHeaderTimeout: 3 * time.Second, ReadTimeout: 5 * time.Second,
		WriteTimeout: 310 * time.Second, IdleTimeout: 3 * time.Second, MaxHeaderBytes: 4096,
	}
	server.SetKeepAlivesEnabled(false)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = server.Serve(actionListener{Listener: listener, slots: make(chan struct{}, 16)})
	}()
	return func() {
		cancel()
		// Close the listening socket first so teardown cannot race a new request.
		_ = listener.Close()
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer closeCancel()
		if err := server.Shutdown(closeCtx); err != nil {
			_ = server.Close()
		}
		<-done
	}, nil
}

func actionHandler(actions map[string]config.Action, env []string) http.Handler {
	available := make([]actionDescription, 0, len(actions))
	for name, a := range actions {
		inputs := a.Inputs
		if inputs == nil {
			inputs = map[string]string{}
		}
		available = append(available, actionDescription{name, inputs})
	}
	sort.Slice(available, func(i, j int) bool { return available[i].Name < available[j].Name })
	active := make(chan struct{}, 1)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reply := func(status int, value any) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_ = json.NewEncoder(w).Encode(value)
		}
		fail := func(status int, message string) { reply(status, map[string]string{"error": message}) }
		if r.Method == http.MethodGet && r.URL.Path == "/actions" {
			reply(http.StatusOK, available)
			return
		}
		name, ok := strings.CutPrefix(r.URL.Path, "/actions/")
		action, allowed := actions[name]
		if !ok || !allowed || r.Method != http.MethodPost {
			fail(http.StatusNotFound, "host action not enabled")
			return
		}
		select {
		case active <- struct{}{}:
			defer func() { <-active }()
		default:
			fail(http.StatusTooManyRequests, "another host action is in progress")
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, maxActionInput)
		input, err := validateActionInput(r.Body, action.Inputs)
		if err != nil {
			fail(http.StatusBadRequest, err.Error())
			return
		}
		reply(http.StatusOK, executeAction(r.Context(), action, input, env))
	})
}

func validateActionInput(r io.Reader, schema map[string]string) ([]byte, error) {
	decoder := json.NewDecoder(r)
	decoder.UseNumber()
	start, err := decoder.Token()
	if err != nil || start != json.Delim('{') {
		return nil, errors.New("input must be a JSON object")
	}
	values := make(map[string]any, len(schema))
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return nil, errors.New("invalid input field")
		}
		key, ok := token.(string)
		if !ok || schema[key] == "" {
			return nil, errors.New("unknown action input field")
		}
		if _, duplicate := values[key]; duplicate {
			return nil, fmt.Errorf("duplicate action input %q", key)
		}
		value, err := decoder.Token()
		if err != nil {
			return nil, fmt.Errorf("invalid action input %q", key)
		}
		valid := false
		switch v := value.(type) {
		case string:
			valid = schema[key] == "string" && !strings.ContainsRune(v, 0)
		case bool:
			valid = schema[key] == "boolean"
		case json.Number:
			if schema[key] == "integer" {
				_, err = v.Int64()
				valid = err == nil
			}
			if schema[key] == "number" {
				_, err = v.Float64()
				valid = err == nil
			}
		}
		if !valid {
			return nil, fmt.Errorf("action input %q must be %s", key, schema[key])
		}
		values[key] = value
	}
	end, err := decoder.Token()
	if err != nil || end != json.Delim('}') {
		return nil, errors.New("invalid input object")
	}
	if _, err := decoder.Token(); err != io.EOF {
		return nil, errors.New("expected a single bounded JSON object")
	}
	if len(values) != len(schema) {
		return nil, errors.New("missing required action input")
	}
	data, err := json.Marshal(values)
	return append(data, '\n'), err
}

func executeAction(parent context.Context, action config.Action, input []byte, env []string) actionResult {
	ctx, cancel := context.WithTimeout(parent, time.Duration(action.TimeoutSeconds)*time.Second)
	defer cancel()
	stdout := boundedActionOutput{limit: action.MaxOutputBytes}
	stderr := boundedActionOutput{limit: action.MaxOutputBytes}
	cmd := exec.CommandContext(ctx, "/bin/bash", "--noprofile", "--norc", action.Script)
	cmd.Dir = filepath.Dir(action.Script)
	cmd.Stdin = bytes.NewReader(input)
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	cmd.Env = env
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); err != nil {
			if errors.Is(err, syscall.ESRCH) {
				return os.ErrProcessDone
			}
			return err
		}
		return nil
	}
	cmd.WaitDelay = time.Second
	err := cmd.Run()
	result := actionResult{Stdout: stdout.buf.String(), Stderr: stderr.buf.String(), Truncated: stdout.truncated || stderr.truncated}
	if err == nil {
		return result
	}
	result.ExitCode = -1
	if ctx.Err() == context.DeadlineExceeded {
		result.TimedOut = true
	} else if ctx.Err() != nil {
		result.Error = "host action canceled"
	} else if exit, ok := err.(*exec.ExitError); ok {
		result.ExitCode = exit.ExitCode()
	} else {
		result.Error = "host action could not run"
	}
	return result
}

type boundedActionOutput struct {
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func (b *boundedActionOutput) Write(p []byte) (int, error) {
	n := len(p)
	if left := b.limit - b.buf.Len(); n > left {
		p = p[:left]
		b.truncated = true
	}
	_, _ = b.buf.Write(p)
	return n, nil
}

func hostActionEnvironment(home, configHome string) []string {
	path := "/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin"
	if filepath.IsAbs(home) && !strings.ContainsRune(home, ':') {
		path = filepath.Join(home, ".local", "bin") + ":" + path
	}
	env := []string{"PATH=" + path, "HOME=" + home, "GH_PROMPT_DISABLED=1", "GIT_TERMINAL_PROMPT=0", "LC_ALL=C"}
	if filepath.IsAbs(configHome) {
		env = append(env, "XDG_CONFIG_HOME="+configHome)
	}
	return env
}

// Limit accepted connections separately from the execution slot so an idle
// client cannot induce an unbounded number of host HTTP goroutines.
type actionListener struct {
	net.Listener
	slots chan struct{}
}

func (l actionListener) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		select {
		case l.slots <- struct{}{}:
			return &actionConn{Conn: c, release: func() { <-l.slots }}, nil
		default:
			_ = c.Close()
		}
	}
}

type actionConn struct {
	net.Conn
	release func()
	once    sync.Once
}

func (c *actionConn) Close() error {
	err := c.Conn.Close()
	c.once.Do(c.release)
	return err
}
