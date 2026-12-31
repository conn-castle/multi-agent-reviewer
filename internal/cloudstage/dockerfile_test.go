package cloudstage

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/install"
)

// Exercises the installed Python helper and the CLI's actual help example in
// the candidate container, without credentials, networking or model calls.
func TestFindingsRuntimeHelpers(t *testing.T) {
	image := os.Getenv("MAR_NORMALIZATION_IMAGE")
	if image == "" {
		t.Skip("MAR_NORMALIZATION_IMAGE must name a built candidate provider image")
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

// Execute the captured vendor helper, rather than a substitute, in the built
// provider image. No account, credentials, model call or runtime install is used.
func TestGrokRuntimeHelpers(t *testing.T) {
	image := os.Getenv("MAR_GROK_IMAGE")
	if image == "" {
		t.Skip("MAR_GROK_IMAGE must name a built candidate Grok image")
	}
	pin := install.EmbeddedNativeRecipe().Providers["grok"]
	helper, err := filepath.Abs(filepath.Join("testdata", "grok-"+pin.Version, "host.py"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(helper); err != nil {
		t.Fatalf("recapture the vendor helper for Grok %s: %v", pin.Version, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "docker", "run", "--rm", "-i", "--network", "none", "--read-only",
		"--cap-drop", "ALL", "--security-opt", "no-new-privileges", "--user", "65532:65532",
		"--tmpfs", "/tmp:rw,nosuid,nodev,size=16m,mode=1777", "--env", "HOME=/tmp/home",
		"--mount", "type=bind,source="+helper+",target=/opt/mar/grok-host.py,readonly",
		"--entrypoint", "python3", image, "-", pin.Version)
	cmd.Stdin = strings.NewReader(`import errno, json, os, pathlib, re, stat, subprocess, sys
assert os.getuid() == 65532
assert os.environ['MAR_NATIVE_VERSION'] == 'grok-' + sys.argv[1], 'Image version does not match the pinned Grok fixture'
version = subprocess.check_output(['grok', '--version'], text=True).strip()
assert version.split()[:2] == ['grok', sys.argv[1]], version
assert not os.environ.get('USER') and not os.environ.get('USERNAME')
try:
    pathlib.Path('/opt/mar/root-write-probe').write_text('must fail')
except OSError as error:
    assert error.errno in (errno.EROFS, errno.EACCES), error
else:
    raise AssertionError('provider root unexpectedly writable')
helper = '/opt/mar/grok-host.py'
for candidate in (['python'], ['py', '-3'], ['python3']):
    try:
        interpreter = subprocess.check_output(candidate + ['-c', 'import sys; assert sys.version_info.major == 3; print(sys.executable)'], text=True).strip()
    except (FileNotFoundError, subprocess.CalledProcessError):
        continue
    if 'WindowsApps' not in interpreter:
        break
else:
    raise AssertionError('native skill could not locate a real Python 3')
setup = json.loads(subprocess.check_output([interpreter, helper, 'setup'], text=True))
assert re.fullmatch(r'[0-9a-f]{8}', setup['run_id']), setup
python = setup['python']
assert pathlib.Path(python).is_absolute() and os.access(python, os.X_OK), setup
assert subprocess.check_output([python, '-c', 'import sys; print(sys.version_info.major)'], text=True).strip() == '3'
scratch = pathlib.Path(setup['scratch_dir'])
assert scratch == pathlib.Path('/tmp/grok-user'), setup
assert scratch.stat().st_uid == 65532 and stat.S_IMODE(scratch.stat().st_mode) == 0o700
artifact = scratch / ('grok-review-' + setup['run_id'] + '.md')
artifact.write_text('native scratch qualification\n')
assert artifact.read_text() == 'native scratch qualification\n'
subprocess.check_call([python, helper, 'cleanup', str(artifact), str(scratch / 'missing-file')])
assert not artifact.exists(), 'native cleanup did not remove scratch artifact'
print(version + ': vendor setup, scratch writes and cleanup passed as UID 65532 with a read-only root and no network.')
`)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("Grok runtime qualification failed: %v\n%s", err, output)
	} else {
		t.Log(strings.TrimSpace(string(output)))
	}
}

func TestGrokRuntimeRepositoryDiscovery(t *testing.T) {
	image := os.Getenv("MAR_GROK_IMAGE")
	if image == "" {
		t.Skip("MAR_GROK_IMAGE must name a built candidate Grok image")
	}
	buildCtx, cancelBuild := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancelBuild()
	started := time.Now()
	t.Log("Grok init diagnostic: build native qualification")
	binary := filepath.Join(t.TempDir(), "grok-native.test")
	build := exec.CommandContext(buildCtx, "go", "test", "-c", "-o", binary, "./internal/reviewer")
	build.Dir = filepath.Dir(filepath.Dir(dockerfilePath(t)))
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build native qualification after %s (context=%v): %v\n%s", time.Since(started), buildCtx.Err(), err, output)
	}
	cancelBuild()
	t.Logf("Grok init diagnostic: build complete after %s; start offline container", time.Since(started))
	// Compilation owns a separate budget so the fixture always gets its full
	// 90-second inner timeout and 120-second runtime envelope.
	runCtx, cancelRun := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancelRun()
	runStarted := time.Now()
	// The root parent creates a trusted checkout and hands native startup to
	// UID 65532, matching the production ownership split. No external network.
	cmd := exec.CommandContext(runCtx, "docker", "run", "--rm", "--network", "none", "--read-only",
		"--security-opt", "no-new-privileges", "--tmpfs", "/tmp:rw,nosuid,nodev,size=64m,mode=1777",
		"--env", "MAR_GROK_NATIVE_TEST=1",
		"--mount", "type=bind,source="+binary+",target=/opt/mar/grok-native.test,readonly",
		"--entrypoint", "/opt/mar/grok-native.test", image,
		"-test.run", "^TestGrokNativeRepositoryDiscovery$", "-test.v", "-test.timeout", "90s")
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("Grok repository discovery qualification failed after %s (context=%v): %v\n%s", time.Since(runStarted), runCtx.Err(), err, output)
	} else {
		t.Log(strings.TrimSpace(string(output)))
	}
}

const runtimeDepsHeader = "FROM --platform=linux/amd64 debian:trixie-slim@sha256:8aa5a7bf5a1955bddbe7d74fcdd0b91ab30e74362a8b73af672b0481b35b44a0 AS runtime-deps"

func TestRuntimeBaseCopiesSchemasForFindingsAgentImage(t *testing.T) {
	data, err := os.ReadFile(dockerfilePath(t))
	if err != nil {
		t.Fatal(err)
	}
	text := string(data)
	runtimeIdx := strings.Index(text, runtimeDepsHeader)
	aliasIdx := strings.Index(text, "FROM runtime-deps AS runtime-base\n")
	trustedIdx := strings.Index(text, "FROM runtime-deps AS trusted")
	if runtimeIdx < 0 || aliasIdx < runtimeIdx || trustedIdx < aliasIdx {
		t.Fatalf("dockerfile stage order is unexpected")
	}
	if strings.Contains(text, "FROM runtime-base AS ") {
		t.Fatalf("provider targets must build from runtime-base directly without empty alias stages")
	}
	runtime := text[runtimeIdx:aliasIdx]
	// Each runnable target needs schemas, but native installers should remain
	// independent of schema edits so those edits do not invalidate downloads.
	for _, target := range []string{"runtime-base", "trusted"} {
		header := "FROM runtime-deps AS " + target + "\n"
		_, stage, ok := strings.Cut(text, header)
		if !ok {
			t.Fatalf("runtime target %s is missing", target)
		}
		stage, _, _ = strings.Cut(stage, "\nFROM ")
		if !strings.Contains(stage, "COPY schemas /opt/mar/schemas") {
			t.Fatalf("runtime target %s lacks normalizer schemas", target)
		}
	}
	if !strings.Contains(runtime, "useradd --uid 65532 --gid 65532") {
		t.Fatal("runtime-deps does not create the unprivileged native identity")
	}
	if !strings.Contains(runtime, "install -d -m 0711 /var/lib/mar") {
		t.Fatal("runtime-deps does not allow the native child to traverse to shared auth")
	}
}

func TestRuntimeTargetsContainReviewerEntrypoint(t *testing.T) {
	data, err := os.ReadFile(dockerfilePath(t))
	if err != nil {
		t.Fatal(err)
	}
	text := string(data)
	depsStart := strings.Index(text, "\n"+runtimeDepsHeader+"\n")
	aliasStart := strings.Index(text, "\nFROM runtime-deps AS runtime-base\n")
	if depsStart < 0 || aliasStart < depsStart {
		t.Fatal("runtime dependency and runnable alias stages are missing or out of order")
	}
	deps := text[depsStart:aliasStart]
	if !strings.Contains(deps, "\nENTRYPOINT [\"/usr/local/bin/reviewer\"]\n") {
		t.Fatal("runtime dependencies do not supply the reviewer entrypoint")
	}
	if strings.Contains(deps, "--from=build") {
		t.Fatal("runtime dependencies consume the application build before native installation")
	}
	const reviewerCopy = "COPY --from=build --chmod=0555 /out/reviewer /usr/local/bin/reviewer"
	for _, target := range []string{"runtime-base", "trusted"} {
		t.Run(target, func(t *testing.T) {
			header := "\nFROM runtime-deps AS " + target + "\n"
			start := strings.Index(text, header)
			if start < 0 {
				t.Fatalf("%s does not inherit the shared runtime dependencies", target)
			}
			stage := text[start+len(header):]
			if end := strings.Index(stage, "\nFROM "); end >= 0 {
				stage = stage[:end]
			}
			hasReviewer := false
			for _, line := range strings.Split(stage, "\n") {
				line = strings.TrimSpace(line)
				if line == reviewerCopy {
					hasReviewer = true
					continue
				}
				if strings.HasPrefix(line, "ENTRYPOINT ") {
					t.Fatal("runtime target overrides the inherited reviewer entrypoint")
				}
				// Installer work must stay independent of the reviewer binary.
				// Later metadata such as ENV or LABEL does not affect that cache order.
				if hasReviewer && (strings.HasPrefix(line, "RUN ") || strings.HasPrefix(line, "ADD ") || strings.HasPrefix(line, "COPY ")) {
					t.Fatal("runtime target installs or copies files after the reviewer COPY")
				}
			}
			if !hasReviewer {
				t.Fatal("runtime target lacks the terminal build reviewer COPY, mode 0555")
			}
		})
	}
}

// All five provider bases build directly from the shared runtime-base stage,
// and every external base image in docker/Dockerfile is pinned by @sha256:.
func TestProviderBasesShareRuntimeBaseAndPinDigests(t *testing.T) {
	data, err := os.ReadFile(dockerfilePath(t))
	if err != nil {
		t.Fatal(err)
	}
	stages := map[string]string{}
	pinnedDigest := regexp.MustCompile(`@sha256:[a-f0-9]{64}$`)
	for _, stage := range strings.Split("\n"+string(data), "\nFROM ")[1:] {
		head, body, _ := strings.Cut(stage, "\n")
		from, name, ok := strings.Cut(head, " AS ")
		if !ok {
			t.Fatalf("expected named stage in FROM %q", head)
		}
		stageName := strings.TrimSpace(name)
		fields := strings.Fields(from)
		image := fields[len(fields)-1]
		if image != "scratch" && stages[image] == "" && !pinnedDigest.MatchString(image) {
			t.Fatalf("base image %q in stage %s must pin an immutable @sha256: digest", image, stageName)
		}
		stages[stageName] = from + "\n" + strings.TrimSpace(body)
	}
	if stages["runtime-base"] == "" {
		t.Fatal("runtime-base stage is missing")
	}
	for _, provider := range []string{"codex", "claude", "antigravity", "grok", "muse"} {
		if stages[provider] != "" {
			t.Fatalf("provider %s must not declare a separate Dockerfile stage", provider)
		}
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

func TestAntigravityRuntimeOfflineDeadline(t *testing.T) {
	runNativeReviewerTest(t, "MAR_ANTIGRAVITY_IMAGE", "MAR_ANTIGRAVITY_NATIVE_TEST", "TestAntigravityNativeOfflineDeadline")
}

// Codex must keep refreshing credentials in place through MAR's shared-file link.
func TestCodexRuntimeDeviceLoginStorage(t *testing.T) {
	runNativeReviewerTest(t, "MAR_NORMALIZATION_IMAGE", "MAR_CODEX_NATIVE_TEST", "TestPinnedCodexDeviceLoginStorage")
}

func runNativeReviewerTest(t *testing.T, imageVariable, optIn, name string) {
	t.Helper()
	image := os.Getenv(imageVariable)
	if image == "" {
		t.Skip(imageVariable + " must name a built candidate image")
	}
	buildCtx, cancelBuild := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancelBuild()
	binary := filepath.Join(t.TempDir(), "native.test")
	build := exec.CommandContext(buildCtx, "go", "test", "-c", "-o", binary, "./internal/reviewer")
	build.Dir = filepath.Dir(filepath.Dir(dockerfilePath(t)))
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build native qualification: %v\n%s", err, output)
	}
	cancelBuild()
	runCtx, cancelRun := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancelRun()
	cmd := exec.CommandContext(runCtx, "docker", "run", "--rm", "--network", "none", "--read-only", "--security-opt", "no-new-privileges", "--tmpfs", "/tmp:rw,nosuid,nodev,size=64m,mode=1777", "--env", optIn+"=1", "--mount", "type=bind,source="+binary+",target=/opt/mar/native.test,readonly", "--entrypoint", "/opt/mar/native.test", image, "-test.run", "^"+name+"$", "-test.v", "-test.timeout", "60s")
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s failed in the candidate image: %v\n%s", name, err, output)
	}
	if !passedNamedTest(output, name) {
		t.Fatalf("%s did not pass in the candidate image:\n%s", name, output)
	}
	t.Log(strings.TrimSpace(string(output)))
}

func passedNamedTest(output []byte, name string) bool {
	prefix := "--- PASS: " + name + " ("
	for _, line := range strings.Split(string(output), "\n") {
		if strings.HasPrefix(line, prefix) {
			return true
		}
	}
	return false
}

// Reuse the actual setup-token UI fixture in the assembled Claude runtime.
// The synthetic mismatched OAuth state is rejected without a network exchange.
func TestClaudeRuntimeNativeToken(t *testing.T) {
	image := os.Getenv("MAR_CLAUDE_IMAGE")
	if image == "" {
		t.Skip("MAR_CLAUDE_IMAGE must name an assembled candidate")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	binary := filepath.Join(t.TempDir(), "claude-native.test")
	build := exec.CommandContext(ctx, "go", "test", "-c", "-o", binary, "./internal/cloudstage")
	build.Dir = filepath.Dir(filepath.Dir(dockerfilePath(t)))
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build Claude native qualification: %v\n%s", err, output)
	}
	command := exec.CommandContext(ctx, "docker", "run", "--rm", "--network", "none", "--read-only", "--user", "65532:65532", "--security-opt", "no-new-privileges",
		"--tmpfs", "/tmp:rw,exec,nosuid,nodev,size=64m,mode=1777", "--env", "HOME=/tmp/home",
		"--env", "MAR_TEST_CLAUDE_NATIVE_PATH=/opt/providers/claude/claude",
		"--env", "DISABLE_AUTOUPDATER=1", "--env", "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1",
		"--mount", "type=bind,source="+binary+",target=/opt/mar/claude-native.test,readonly",
		"--entrypoint", "/opt/mar/claude-native.test", image, "-test.run", "^TestClaudeNativeLongPasteSubmits$", "-test.count=1", "-test.v", "-test.timeout=45s")
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("Claude native token qualification: %v\n%s", err, output)
	}
	t.Log(strings.TrimSpace(string(output)))
}
