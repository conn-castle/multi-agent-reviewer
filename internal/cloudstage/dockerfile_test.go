package cloudstage

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Exercises the installed Python helper and the CLI's actual help example in
// the candidate container, without credentials, networking or model calls.
func TestNormalizationRuntimeHelpers(t *testing.T) {
	image := os.Getenv("MAR_NORMALIZATION_IMAGE")
	if image == "" {
		t.Skip("MAR_NORMALIZATION_IMAGE must name a built candidate Codex image")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "docker", "run", "--rm", "-i", "--network", "none", "--read-only",
		"--user", "65532:65532", "--tmpfs", "/tmp:rw,nosuid,nodev,size=16m,mode=1777", "--entrypoint", "python3", image, "-")
	cmd.Stdin = strings.NewReader(`import hashlib, json, os, pathlib, subprocess, tempfile
with tempfile.TemporaryDirectory() as directory:
    source = 'No concerns: café, 漢字, backslashes \\n and \\r, quotes "\'", and literal $(echo unsafe).\n'.encode('utf-8')
    source_path = pathlib.Path(directory, 'source.md')
    state_path = pathlib.Path(directory, 'findings.json')
    source_path.write_bytes(source)
    environment = dict(os.environ, MAR_FINDINGS_SOURCE=str(source_path), MAR_FINDINGS_STATE=str(state_path))
    help_text = subprocess.check_output(['reviewer', 'findings', '--help'], text=True)
    start = help_text.index("python3 - <<'PY' | reviewer findings add\n")
    end = help_text.index('\nPY\n', start) + len('\nPY\n')
    submitted = subprocess.check_output(['sh', '-c', help_text[start:end]], env=environment, text=True)
    assert json.loads(submitted)['ok'], submitted
    completed = subprocess.check_output(['reviewer', 'findings', 'finish'], env=environment, text=True)
    assert json.loads(completed)['ok'], completed
    saved = json.loads(state_path.read_bytes())
    assert saved['complete'] and saved['version'] == 'source-extraction.v5'
    assert saved['source_sha256'] == hashlib.sha256(source).hexdigest()
    assert len(saved['selections']) == 1
    entry = saved['selections'][0]
    assert entry['kind'] == 'context' and entry['start_index'] == 0 and entry['end_index'] == len(source)
    assert source_path.read_bytes() == source
print('Python 3 and the documented exact-byte submission passed as UID 65532 with networking disabled.')
`)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("normalization runtime qualification failed: %v\n%s", err, output)
	} else {
		t.Log(strings.TrimSpace(string(output)))
	}
}

func TestRuntimeBaseCopiesSchemasForNormalizerImage(t *testing.T) {
	data, err := os.ReadFile(dockerfilePath(t))
	if err != nil {
		t.Fatal(err)
	}
	text := string(data)
	runtimeIdx := strings.Index(text, "FROM --platform=linux/amd64 debian:trixie-slim AS runtime-base")
	trustedIdx := strings.Index(text, "FROM runtime-base AS trusted")
	codexIdx := strings.Index(text, "FROM runtime-base AS codex")
	if runtimeIdx < 0 || trustedIdx < 0 || codexIdx < 0 || trustedIdx < runtimeIdx || codexIdx < trustedIdx {
		t.Fatalf("dockerfile stage order is unexpected")
	}
	runtime := text[runtimeIdx:trustedIdx]
	if !strings.Contains(runtime, "COPY schemas /opt/mar/schemas") {
		t.Fatal("runtime-base does not copy schemas; the Codex normalizer image would lack /opt/mar/schemas")
	}
	if strings.Contains(text[trustedIdx:codexIdx], "COPY schemas /opt/mar/schemas") {
		t.Fatal("trusted image redundantly copies schemas already present in runtime-base")
	}
	if !strings.Contains(runtime, "useradd --uid 65532 --gid 65532") {
		t.Fatal("runtime-base does not create the unprivileged native identity")
	}
	if !strings.Contains(runtime, "install -d -m 0711 /var/lib/mar") {
		t.Fatal("runtime-base does not allow the native child to traverse to shared auth")
	}
}

func TestDockerignoreExcludesInfrastructureBuildAssets(t *testing.T) {
	data, err := os.ReadFile(dockerignorePath(t))
	if err != nil {
		t.Fatal(err)
	}
	text := string(data)
	for _, line := range []string{
		"infrastructure/node_modules",
		"infrastructure/cdk.out",
		"infrastructure/dist",
	} {
		if !strings.Contains(text, line) {
			t.Fatalf("missing %s", line)
		}
	}
}

func dockerfilePath(t *testing.T) string {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	dir := wd
	for i := 0; i < 6; i++ {
		candidate := filepath.Join(dir, "docker", "Dockerfile")
		if _, err := os.Stat(candidate); err == nil {
			return candidate
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	t.Fatal("docker/Dockerfile not found")
	return ""
}

func dockerignorePath(t *testing.T) string {
	t.Helper()
	return filepath.Join(filepath.Dir(dockerfilePath(t)), "..", ".dockerignore")
}
