package cloudstage

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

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
