package main

import (
	"encoding/json"
	"fmt"
	"github.com/conn-castle/multi-agent-reviewer/internal/install"
	"github.com/conn-castle/multi-agent-reviewer/internal/lifecycle"
	"github.com/conn-castle/multi-agent-reviewer/internal/postgres"
	"os"
	"path/filepath"
	"strings"
)

func writeCompatibility(out, input string, b install.Bundle, manifest map[string]any) error {
	artifacts := manifest["artifacts"].(map[string]any)
	hash := func(kind string) string { return artifacts[kind].(map[string]any)["sha256"].(string) }
	p := lifecycle.Compatibility{Protocol: lifecycle.Protocol, BundleID: b.ID(), ReleaseSHA: hash("release"), WorkerSHA: hash("worker"), ControllerDigest: strings.Split(b.Images["management"], "@")[1], SourceSchema: postgres.SchemaSourceID(), TargetSchema: postgres.SchemaSourceID(), AdditiveOnly: true, Notes: "No qualified source/restore evidence has been supplied. This build cannot be offered as a live update."}
	if input != "" {
		raw, e := os.ReadFile(input)
		if e != nil {
			return e
		}
		if json.Unmarshal(raw, &p) != nil {
			return fmt.Errorf("compatibility input is invalid JSON")
		}
		if p.SourceSchema != p.TargetSchema {
			return fmt.Errorf("no schema migration is registered; source and target schemas must match")
		}
		if p.BundleID != b.ID() || p.ReleaseSHA != hash("release") || p.WorkerSHA != hash("worker") || p.Protocol != lifecycle.Protocol || p.ControllerDigest != strings.Split(b.Images["management"], "@")[1] || p.TargetSchema != postgres.SchemaSourceID() || !p.AdditiveOnly {
			return fmt.Errorf("compatibility evidence differs from exact packaged release/worker")
		}
	}
	raw, e := json.MarshalIndent(p, "", "  ")
	if e != nil {
		return e
	}
	return os.WriteFile(filepath.Join(out, "compatibility.json"), append(raw, '\n'), 0600)
}
