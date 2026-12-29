package findings

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"reflect"
	"slices"
	"unicode/utf8"

	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

const ConsolidationToolVersion = "group-submissions.v1"

// GroupDocument is tool-owned state, bound to the complete immutable input.
// GroupDocument remains the host's selection/rendering contract.
type GroupDocument struct {
	Version     string `json:"version"`
	InputSHA256 string `json:"input_sha256"`
	Complete    bool   `json:"complete"`
	Consolidation
}

// RunGroupTool validates each submission before persisting it in the session.
func RunGroupTool(args []string, stdin io.Reader, stdout, stderr io.Writer, getenv func(string) string) int {
	return toolExit(stdout, runGroupTool(args, stdin, stdout, getenv))
}

func runGroupTool(args []string, stdin io.Reader, stdout io.Writer, getenv func(string) string) error {
	if len(args) == 1 && (args[0] == "help" || args[0] == "--help" || args[0] == "-h") {
		_, err := io.WriteString(stdout, groupToolHelp)
		return err
	}
	if len(args) == 0 {
		return rejected("usage", "use reviewer groups add|warn|remove|unwarn|list|finish; run reviewer groups --help for the contract")
	}
	removeID := ""
	switch args[0] {
	case "add", "warn", "list", "finish":
		if len(args) != 1 {
			return rejected("usage", "%s takes no arguments; run reviewer groups --help", args[0])
		}
	case "remove", "unwarn":
		var ok bool
		removeID, ok = toolID(args)
		if !ok {
			return rejected("usage", "%s requires --id FINDING_ID from reviewer groups list", args[0])
		}
	default:
		return rejected("usage", "unknown command; run reviewer groups --help")
	}
	inputPath, statePath := getenv("MAR_GROUPS_INPUT"), getenv("MAR_GROUPS_STATE")
	if inputPath == "" || statePath == "" {
		return rejected("session", "group tool requires a MAR Consolidate session (MAR_GROUPS_INPUT and MAR_GROUPS_STATE)")
	}
	input, err := readBoundedFile(inputPath, ModelInputLimitBytes, "Consolidate input")
	if err != nil {
		return rejected("session", "%s", reviewer.FailureMessage(err))
	}
	defer zero(input)
	ids, err := groupInputIDs(input)
	if err != nil {
		return rejected("session", "%s", reviewer.FailureMessage(err))
	}
	var payload []byte
	if args[0] == "add" || args[0] == "warn" {
		payload, err = toolInput(stdin, OutputLimitBytes)
		if err != nil {
			return rejected("input", "stdin could not be read or exceeds %d bytes", OutputLimitBytes)
		}
		defer zero(payload)
		if reviewer.ContainsCredential(payload) || credentialInModelJSON(payload) {
			return rejected("credential", "submission withheld for credential safety")
		}
	}
	state := toolState{path: statePath, kind: "group"}
	unlock, err := state.lock()
	if err != nil {
		return err
	}
	defer unlock()
	inputSHA256 := sha256Hex(input)
	doc := GroupDocument{Version: ConsolidationToolVersion, InputSHA256: inputSHA256, Consolidation: Consolidation{Groups: []FindingGroup{}, Warnings: []FidelityWarning{}}}
	if err := state.load(func(raw []byte) error {
		if reviewer.ContainsCredential(raw) || credentialInModelJSON(raw) {
			return rejected("credential", "saved group state withheld for credential safety")
		}
		doc = GroupDocument{}
		if err := strictGroupJSON(raw, &doc); err != nil {
			return rejected("state", "saved group state is invalid and was not changed: %s", err)
		}
		if err := validateGroupDocument(ids, inputSHA256, doc, false); err != nil {
			return rejected("state", "saved group state is invalid and was not changed: %s", reviewer.FailureMessage(err))
		}
		return nil
	}); err != nil {
		return err
	}
	switch args[0] {
	case "add":
		var group FindingGroup
		if err := strictGroupJSON(payload, &group); err != nil {
			return rejected("input", "%s; run reviewer groups --help", err)
		}
		for _, accepted := range doc.Groups {
			if reflect.DeepEqual(group, accepted) {
				return writeToolResponse(stdout, map[string]any{"ok": true, "representative": accepted.Representative, "unchanged": true})
			}
		}
		doc.Groups = append(doc.Groups, group)
	case "warn":
		var warning FidelityWarning
		if err := strictGroupJSON(payload, &warning); err != nil {
			return rejected("input", "%s; run reviewer groups --help", err)
		}
		for _, accepted := range doc.Warnings {
			if warning == accepted {
				return writeToolResponse(stdout, map[string]any{"ok": true, "finding_id": accepted.FindingID, "unchanged": true})
			}
		}
		doc.Warnings = append(doc.Warnings, warning)
	case "remove":
		at := -1
		for i, group := range doc.Groups {
			for _, id := range group.Members {
				if id == removeID {
					at = i
				}
			}
		}
		if at < 0 {
			return rejected("not_found", "no group contains finding %q; run reviewer groups list", removeID)
		}
		doc.Groups = append(doc.Groups[:at], doc.Groups[at+1:]...)
	case "unwarn":
		remaining := []FidelityWarning{}
		for _, warning := range doc.Warnings {
			if warning.FindingID != removeID {
				remaining = append(remaining, warning)
			}
		}
		if len(remaining) == len(doc.Warnings) {
			return rejected("not_found", "no warning refers to finding %q; run reviewer groups list", removeID)
		}
		doc.Warnings = remaining
	case "list":
		return writeToolResponse(stdout, map[string]any{"ok": true, "complete": doc.Complete, "groups": doc.Groups, "warnings": doc.Warnings, "uncovered": uncoveredFindingIDs(ids, doc.Consolidation)})
	case "finish":
		if missing := uncoveredFindingIDs(ids, doc.Consolidation); len(missing) != 0 {
			return rejected("coverage", "group selection omitted a source finding: %v; run reviewer groups list, add the missing groups, then finish", missing)
		}
	}
	doc.Complete = args[0] == "finish"
	if err := validateGroupDocument(ids, inputSHA256, doc, false); err != nil {
		return rejected("consolidate", "%s; run reviewer groups list and remove a conflicting group with reviewer groups remove --id FINDING_ID before adding its replacement", reviewer.FailureMessage(err))
	}
	if err := state.save(doc); err != nil {
		return err
	}
	return writeToolResponse(stdout, map[string]any{"ok": true, "complete": doc.Complete})
}

func groupInputIDs(input []byte) ([]string, error) {
	if err := screenModelInput(input, OpConsolidate, "Consolidate input"); err != nil {
		return nil, err
	}
	var v consolidationInput
	if !utf8.Valid(input) || strictFindingJSON(input, &v) != nil || len(v.Findings) == 0 {
		return nil, classified(reviewer.InvalidRequest, "consolidate", "Consolidate input requires findings")
	}
	ids := make([]string, len(v.Findings))
	seen := map[string]bool{}
	for i, f := range v.Findings {
		if f.ID == "" || seen[f.ID] {
			return nil, classified(reviewer.InvalidRequest, "consolidate", "missing or duplicate source finding identity")
		}
		seen[f.ID], ids[i] = true, f.ID
	}
	return ids, nil
}

func uncoveredFindingIDs(ids []string, consolidation Consolidation) []string {
	seen := map[string]bool{}
	for _, group := range consolidation.Groups {
		for _, id := range group.Members {
			seen[id] = true
		}
	}
	missing := []string{}
	for _, id := range ids {
		if !seen[id] {
			missing = append(missing, id)
		}
	}
	return missing
}

func validateGroupDocument(ids []string, inputSHA256 string, doc GroupDocument, requireComplete bool) error {
	if doc.Version != ConsolidationToolVersion || doc.InputSHA256 != inputSHA256 {
		return classified(reviewer.InvalidOutput, "consolidate", "group state does not match this input or tool version")
	}
	if doc.Groups == nil || doc.Warnings == nil {
		return classified(reviewer.InvalidOutput, "consolidate", "group state requires groups and warnings arrays")
	}
	if err := validateGroupsPartial(ids, doc.Consolidation, doc.Complete); err != nil {
		return err
	}
	if requireComplete && !doc.Complete {
		return classified(reviewer.InvalidOutput, "consolidate", "Consolidate is incomplete; use reviewer groups list and finish after covering every finding")
	}
	return nil
}

// strictGroupJSON rejects ambiguous tool arguments/state (duplicates/nulls),
// unknown fields, trailing data and non-UTF-8. It never reads final chat text.
func strictGroupJSON(raw []byte, dest any) error {
	if !utf8.Valid(raw) {
		return fmt.Errorf("input is not valid UTF-8")
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	// encoding/json matches struct keys without regard to case. Check the
	// exact contract keys here so aliases cannot overwrite accepted values.
	fields := map[string][]string{
		"group":    {"members", "representative", "rationale"},
		"warning":  {"finding_id", "reason"},
		"document": {"version", "input_sha256", "complete", "groups", "warnings"},
	}
	kind := ""
	switch dest.(type) {
	case *FindingGroup:
		kind = "group"
	case *FidelityWarning:
		kind = "warning"
	case *GroupDocument:
		kind = "document"
	}
	var value func(int, string) error
	value = func(depth int, kind string) error {
		if depth > 32 {
			return fmt.Errorf("JSON nesting exceeds 32 levels")
		}
		token, err := d.Token()
		if err != nil {
			return err
		}
		if token == nil {
			return fmt.Errorf("null fields are not allowed; omit optional fields")
		}
		switch token {
		case json.Delim('{'):
			seen, err := walkObject(d, func(name string) error {
				if kind != "" && !slices.Contains(fields[kind], name) {
					return fmt.Errorf("unknown %s field %q", kind, name)
				}
				childKind := ""
				if kind == "document" {
					switch name {
					case "groups":
						childKind = "group"
					case "warnings":
						childKind = "warning"
					}
				}
				return value(depth+1, childKind)
			})
			if err != nil {
				return err
			}
			for _, field := range fields[kind] {
				if !seen[field] {
					return fmt.Errorf("%s requires field %q", kind, field)
				}
			}
		case json.Delim('['):
			for d.More() {
				if err := value(depth+1, kind); err != nil {
					return err
				}
			}
			_, err = d.Token()
		}
		return err
	}
	if err := value(0, kind); err != nil {
		return err
	}
	return decodeExactlyOneJSON(raw, dest)
}
