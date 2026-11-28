package app

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"syscall"

	"wisp/internal/config"
	"wisp/internal/docker"
)

func checkActionMounts(configPath string, mounts []docker.Mount, privateDir string) error {
	var actionDir string
	if configPath != "" {
		actionDir = filepath.Join(filepath.Dir(configPath), "actions")
	}
	if privateDir != "" {
		var err error
		privateDir, err = filepath.EvalSymlinks(privateDir)
		if err != nil {
			return fmt.Errorf("resolve private Wisp runtime directory: %w", err)
		}
	}
	for _, m := range mounts {
		source, err := filepath.EvalSymlinks(m.Source)
		if err != nil {
			return fmt.Errorf("resolve bind source for host actions: %w", err)
		}
		if (configPath != "" && (overlaps(source, configPath) || overlaps(source, actionDir))) || (privateDir != "" && overlaps(source, privateDir)) {
			return fmt.Errorf("bind source %q overlaps host action configuration or runtime files", source)
		}
	}
	return nil
}

func overlaps(a, b string) bool {
	inside := func(base, candidate string) bool {
		rel, err := filepath.Rel(base, candidate)
		return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
	}
	return inside(a, b) || inside(b, a)
}

func planActionScripts(configPath string, actions map[string]config.Action) error {
	if len(actions) == 0 {
		return nil
	}
	if runtime.GOOS != "linux" {
		return fmt.Errorf("host actions require native Linux Docker socket bind mounts; use --no-default-actions to disable defaults")
	}
	info, err := os.Lstat(configPath)
	if err != nil {
		return fmt.Errorf("inspect host actions config: %w", err)
	}
	if !isHostActionFile(info) {
		return fmt.Errorf("host actions config must be a regular file with one link and not group/world writable")
	}
	base := filepath.Dir(configPath)
	dir := filepath.Join(base, "actions")
	info, err = os.Lstat(dir)
	if err != nil {
		return fmt.Errorf("inspect host actions directory: %w", err)
	}
	if !info.IsDir() || info.Mode().Perm()&0022 != 0 {
		return fmt.Errorf("host actions directory %q must be a real directory and not group/world writable", dir)
	}
	names := make([]string, 0, len(actions))
	for name := range actions {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		a := actions[name]
		a.Script = filepath.Join(base, a.Script)
		info, err := os.Lstat(a.Script)
		if err != nil {
			return fmt.Errorf("inspect host action %q: %w", name, err)
		}
		if !isHostActionFile(info) {
			return fmt.Errorf("host action %q must be a regular script with one link and not group/world writable", name)
		}
		actions[name] = a
	}
	return nil
}

func isHostActionFile(info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && stat.Nlink == 1 && info.Mode().IsRegular() && info.Mode().Perm()&0022 == 0
}
