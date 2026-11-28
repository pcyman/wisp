package config

import (
	"fmt"
	"path/filepath"
	"regexp"
	"sort"
)

var actionName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)
var actionScript = regexp.MustCompile(`^actions/[A-Za-z0-9][A-Za-z0-9_.-]*\.sh$`)

func resolveActions(raw map[string]Action) (map[string]Action, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	result := make(map[string]Action, len(raw))
	names := make([]string, 0, len(raw))
	for name := range raw {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		a := raw[name]
		if !actionName.MatchString(name) {
			return nil, fmt.Errorf("invalid host action name %q", name)
		}
		if !actionScript.MatchString(a.Script) || !filepath.IsLocal(a.Script) {
			return nil, fmt.Errorf("actions.%s.script must be actions/NAME.sh relative to the host config", name)
		}
		if a.TimeoutSeconds == 0 {
			a.TimeoutSeconds = 30
		}
		if a.TimeoutSeconds < 1 || a.TimeoutSeconds > 300 {
			return nil, fmt.Errorf("actions.%s.timeout_seconds must be between 1 and 300", name)
		}
		if a.MaxOutputBytes == 0 {
			a.MaxOutputBytes = 16384
		}
		if a.MaxOutputBytes < 1 || a.MaxOutputBytes > 1048576 {
			return nil, fmt.Errorf("actions.%s.max_output_bytes must be between 1 and 1048576", name)
		}
		for key, kind := range a.Inputs {
			if !actionName.MatchString(key) {
				return nil, fmt.Errorf("actions.%s: invalid input name %q", name, key)
			}
			if kind != "string" && kind != "boolean" && kind != "integer" && kind != "number" {
				return nil, fmt.Errorf("actions.%s.inputs.%s: unknown type %q", name, key, kind)
			}
		}
		result[name] = a
	}
	return result, nil
}

// SelectActions computes the run's exact allowlist. An explicit opt-in still
// works when default actions are suppressed.
func SelectActions(actions map[string]Action, allow []string, noDefaults bool) (map[string]Action, error) {
	selected := make(map[string]Action)
	if !noDefaults {
		for name, a := range actions {
			if a.EnabledByDefault {
				selected[name] = a
			}
		}
	}
	for _, name := range allow {
		a, ok := actions[name]
		if !ok {
			return nil, fmt.Errorf("unknown host action %q", name)
		}
		selected[name] = a
	}
	return selected, nil
}
