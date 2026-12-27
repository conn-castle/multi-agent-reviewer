package findings

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

func prepareGrokDispatch(ctx context.Context, spec reviewer.ProcessSpec, home, auth string) (map[string]string, error) {
	// Agent Layer 1.14 checks the effective GROK_HOME even when it is
	// outside the project. Grant trust to this generated workspace alone.
	if !utf8.ValidString(spec.Dir) {
		return nil, classified(reviewer.LaunchFailed, "dispatch-project", "Grok workspace path is not UTF-8")
	}
	key, err := json.Marshal(spec.Dir)
	if err != nil {
		return nil, err
	}
	quoted := strings.ReplaceAll(string(key), "\x7f", "\\u007f")
	body := fmt.Appendf(nil, "[folders.%s]\ntrusted = true\ndecided_at = %d\n", quoted, time.Now().Unix())
	if err := writeDispatchFile(filepath.Join(auth, "trusted_folders.toml"), body, spec); err != nil {
		return nil, classified(reviewer.LaunchFailed, "dispatch-project", "MAR could not prepare Grok's work folder; check the task's disk space and permissions")
	}
	// The fresh home has no legacy marketplace installs. Set the migration
	// marker Grok 1.0.116 otherwise adds to config.toml during session setup.
	const config = "[marketplace]\ndefault_skills_installs_purged = true\n"
	if err := writeDispatchFile(filepath.Join(auth, "config.toml"), []byte(config), spec); err != nil {
		return nil, classified(reviewer.LaunchFailed, "dispatch-project", "MAR could not prepare Grok's settings; check the task's disk space and permissions")
	}

	// Capture the generated configuration before the agent can modify it.
	syncSpec := spec
	syncSpec.Args = []string{"sync"}
	result, err := (reviewer.NativeRunner{}).Run(ctx, syncSpec)
	defer result.Zero()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil || result.ExitCode != 0 {
		return nil, classified(reviewer.LaunchFailed, "dispatch-project", "Agent Layer could not prepare Grok's work folder; check the logs for this run")
	}
	return grokDispatchConfig(spec.Dir, home, auth)
}

func checkGrokDispatchConfig(initial map[string]string, work, home, auth string) error {
	current, err := grokDispatchConfig(work, home, auth)
	if err != nil {
		return err
	}
	if !maps.Equal(initial, current) {
		return classified(reviewer.LaunchFailed, "dispatch-project", "Grok's settings changed during the run, so MAR did not continue")
	}
	return nil
}

// Watch project and user configuration across turns. Grok materializes its
// own bundle and session data during normal execution, outside these paths.
func grokDispatchConfig(work, home, auth string) (map[string]string, error) {
	paths := map[string][]string{
		work: {".agent-layer", ".git", ".grok", ".grok-config", ".agents", ".claude", ".cursor", ".codex", ".mcp.json", ".envrc",
			"AGENTS.md", "Agents.md", "AGENT.md", "CLAUDE.md", "Claude.md", "CLAUDE.local.md"},
		home: {".grok", ".agents", ".claude", ".cursor", ".codex", ".gitconfig", ".config", ".bashrc", ".bash_profile", ".bash_login", ".profile"},
		auth: {"trusted_folders.toml", "hooks", "hooks-paths", "config.toml", "managed_config.toml", "requirements.toml", "sandbox.toml",
			"lsp.json", "mcp.json", "rules", "AGENTS.md", "skills", "agents", "commands", "personas", "workflows",
			"plugins", "installed-plugins/registry.json"},
	}
	snapshot := make(map[string]string)
	for dir, selected := range paths {
		root, err := os.OpenRoot(dir)
		if err != nil {
			return nil, classified(reviewer.LaunchFailed, "dispatch-project", "MAR could not open Grok's settings folder")
		}
		err = snapshotGrokConfig(root, selected, snapshot)
		_ = root.Close()
		if err != nil {
			return nil, err
		}
	}
	return snapshot, nil
}

func snapshotGrokConfig(root *os.Root, selected []string, snapshot map[string]string) error {
	for _, name := range selected {
		err := fs.WalkDir(root.FS(), name, func(path string, entry fs.DirEntry, err error) error {
			if path == name && os.IsNotExist(err) {
				return nil
			}
			if err != nil {
				return err
			}
			switch path {
			case ".agent-layer/state", ".agent-layer/cache", ".agent-layer/working", ".git/objects", ".git/refs", ".git/logs":
				if entry.IsDir() {
					return fs.SkipDir
				}
			}
			if len(snapshot) >= 256 {
				return fs.ErrInvalid
			}
			key := filepath.Join(root.Name(), path)
			if entry.IsDir() {
				snapshot[key] = "directory"
				return nil
			}
			// Agent Layer links .claude/CLAUDE.md to the separately hashed AGENTS.md.
			if entry.Type()&fs.ModeSymlink != 0 {
				target, err := root.Readlink(path)
				if err != nil {
					return err
				}
				snapshot[key] = "link:" + target
				return nil
			}
			file, err := openDispatchArtifact(root, path)
			if err != nil {
				return err
			}
			const maxConfigBytes = 256 << 10
			body, err := io.ReadAll(io.LimitReader(file, maxConfigBytes+1))
			_ = file.Close()
			if err != nil || len(body) > maxConfigBytes {
				return fs.ErrInvalid
			}
			snapshot[key] = sha256Hex(body)
			return nil
		})
		if err != nil {
			return classified(reviewer.LaunchFailed, "dispatch-project", "MAR could not verify Grok's settings file "+name)
		}
	}
	return nil
}
