package config

import "testing"

func TestSelectActions(t *testing.T) {
	raw, err := Decode([]byte(`schema_version = 1
[actions.health]
script = "actions/health.sh"
enabled_by_default = true
[actions.create-pr]
script = "actions/create-pr.sh"
inputs = { title = "string", draft = "boolean" }
`))
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := Resolve(raw)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		noDefaults bool
		allow      []string
		health, pr bool
	}{
		{false, nil, true, false}, {false, []string{"create-pr"}, true, true},
		{true, []string{"create-pr"}, false, true}, {true, []string{"health"}, true, false}, {true, nil, false, false},
	} {
		enabled, err := SelectActions(cfg.Actions, tc.allow, tc.noDefaults)
		_, health := enabled["health"]
		_, pr := enabled["create-pr"]
		if err != nil || health != tc.health || pr != tc.pr {
			t.Errorf("%+v: enabled=%v, err=%v", tc, enabled, err)
		}
	}
	if _, err := SelectActions(cfg.Actions, []string{"typo"}, false); err == nil {
		t.Error("unknown action allowed")
	}
}

func TestRejectInvalidActions(t *testing.T) {
	for _, data := range []string{
		`script = "/tmp/whoops.sh"`, `script = "actions/../whoops.sh"`,
		"script = \"actions/run.sh\"\ninputs = { title = \"object\" }",
		"script = \"actions/run.sh\"\nmax_output_bytes = -1",
	} {
		raw, err := Decode([]byte("schema_version = 1\n[actions.run]\n" + data))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := Resolve(raw); err == nil {
			t.Errorf("accepted %s", data)
		}
	}
}
