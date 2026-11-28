package app

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"wisp/internal/config"
	"wisp/internal/docker"
)

func TestHostActionEnvironmentPath(t *testing.T) {
	for _, tc := range []struct{ home, prefix string }{
		{"/home/wisp", "/home/wisp/.local/bin:"},
		{"", ""},
		{"relative/home", ""},
		{"/home/with:colon", ""},
	} {
		want := "PATH=" + tc.prefix + "/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin"
		if got := hostActionEnvironment(tc.home, "")[0]; got != want {
			t.Errorf("HOME %q: got %q, want %q", tc.home, got, want)
		}
	}
}

func TestActionInput(t *testing.T) {
	schema := map[string]string{"title": "string", "draft": "boolean", "count": "integer"}
	for _, input := range []string{
		`null`, `[]`, `{"title":"test","count":1}`, `{"title":null,"draft":true,"count":1}`,
		`{"title":"x","draft":true,"count":1.1}`, `{"title":"x","draft":true,"count":1,"extra":true}`,
		`{"title":"x","title":"y","draft":true,"count":1}`, `{"title":"x","draft":true,"count":1}{}`,
		`{"title":"x\u0000","draft":true,"count":1}`,
	} {
		if _, err := validateActionInput(strings.NewReader(input), schema); err == nil {
			t.Errorf("accepted %s", input)
		}
	}
	input := `{"title":"--repo=other; $(touch unexpected)","draft":false,"count":0}`
	got, err := validateActionInput(strings.NewReader(input), schema)
	if err != nil || string(got) != `{"count":0,"draft":false,"title":"--repo=other; $(touch unexpected)"}`+"\n" {
		t.Fatalf("got %q, %v", got, err)
	}
}

func TestHostActionBroker(t *testing.T) {
	dir, err := os.MkdirTemp("", "wa-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	script := filepath.Join(dir, "test.sh")
	if err := os.WriteFile(script, []byte("/bin/cat\nprintf 'abcdefghijk' >&2\nexit 7\n"), 0600); err != nil {
		t.Fatal(err)
	}
	actions := map[string]config.Action{"test": {Script: script, Inputs: map[string]string{"title": "string"}, TimeoutSeconds: 2, MaxOutputBytes: 8}}
	stop, err := startActionBroker(context.Background(), dir, actions, hostActionEnvironment(dir, ""))
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", filepath.Join(dir, "broker.sock"))
	}}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport}
	res, err := client.Get("http://local/actions")
	if err != nil {
		t.Fatal(err)
	}
	list, err := io.ReadAll(res.Body)
	res.Body.Close()
	if err != nil || string(list) != "[{\"name\":\"test\",\"inputs\":{\"title\":\"string\"}}]\n" {
		t.Fatalf("list: %s, %v", list, err)
	}
	for _, tc := range []struct {
		name, input string
		status      int
	}{
		{"disabled", `{}`, 404}, {"test", `{"extra":true}`, 400}, {"test", `{"title":"` + strings.Repeat("x", maxActionInput) + `"}`, 400}, {"test", `{"title":"ok"}`, 200},
	} {
		res, err := client.Post("http://local/actions/"+tc.name, "application/json", strings.NewReader(tc.input))
		if err != nil {
			t.Fatal(err)
		}
		var result actionResult
		err = json.NewDecoder(res.Body).Decode(&result)
		res.Body.Close()
		if err != nil || res.StatusCode != tc.status {
			t.Fatalf("status %d, want %d: %v", res.StatusCode, tc.status, err)
		}
		if tc.status == 200 && (result.ExitCode != 7 || result.Stdout != `{"title"` || result.Stderr != "abcdefgh" || !result.Truncated || result.TimedOut) {
			t.Fatalf("result: %+v", result)
		}
	}
}

func TestHostActionTimeout(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "test.sh")
	if err := os.WriteFile(script, []byte("sleep 60 &\nwait\n"), 0600); err != nil {
		t.Fatal(err)
	}
	result := executeAction(context.Background(), config.Action{Script: script, TimeoutSeconds: 1, MaxOutputBytes: 128}, nil, hostActionEnvironment(dir, ""))
	if !result.TimedOut || result.ExitCode != -1 {
		t.Fatalf("result: %+v", result)
	}
}

func TestHostActionSocketPathTooLong(t *testing.T) {
	_, err := actionSocketPath("/" + strings.Repeat("x", 108))
	if err == nil || !strings.Contains(err.Error(), "XDG_RUNTIME_DIR") {
		t.Fatalf("expected actionable path error, got %v", err)
	}
}

func TestPlanActionScriptsRejectsHardLinks(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("host actions require Linux")
	}
	root := t.TempDir()
	cfg := filepath.Join(root, "config.toml")
	script := filepath.Join(root, "actions", "test.sh")
	if err := os.Mkdir(filepath.Dir(script), 0700); err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{cfg, script} {
		if err := os.WriteFile(file, nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Link(script, filepath.Join(root, "other-link")); err != nil {
		t.Fatal(err)
	}
	actions := map[string]config.Action{"test": {Script: "actions/test.sh"}}
	if err := planActionScripts(cfg, actions); err == nil || !strings.Contains(err.Error(), "one link") {
		t.Fatalf("expected hard link rejection, got %v", err)
	}
}

func TestCheckActionMountsRejectsConfigAndActions(t *testing.T) {
	root := t.TempDir()
	configPath := filepath.Join(root, "config.toml")
	scriptDir := filepath.Join(root, "actions")
	if err := os.Mkdir(scriptDir, 0700); err != nil {
		t.Fatal(err)
	}
	for _, source := range []string{root, scriptDir} {
		if err := checkActionMounts(configPath, []docker.Mount{{Source: source}}, ""); err == nil {
			t.Errorf("allowed %s", source)
		}
	}
	if err := checkActionMounts(configPath, []docker.Mount{{Source: t.TempDir()}}, ""); err != nil {
		t.Fatal(err)
	}
}
