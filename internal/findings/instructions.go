package findings

import (
	_ "embed"
	"strings"
)

// Standalone instruction artifacts are embedded so packaged binaries and
// containers use the same reviewed files without a runtime filesystem dependency.
//
//go:embed instructions/normalize.md
var normalizationInstructionFile string

//go:embed instructions/consolidate.md
var consolidationInstructionFile string

//go:embed instructions/correct.md
var correctionInstructionFile string

//go:embed instructions/correct-tool.md
var toolCorrectionInstructionFile string

//go:embed instructions/findings-help.txt
var findingToolHelp string

//go:embed instructions/groups-help.txt
var groupToolHelp string

// A file-ending newline is editorial, not an added prompt byte. Help is
// printed verbatim by the CLI, so it keeps its bytes.
var normalizationInstruction = strings.TrimSuffix(normalizationInstructionFile, "\n")
var consolidationInstruction = strings.TrimSuffix(consolidationInstructionFile, "\n")
var correctionInstruction = strings.TrimSuffix(correctionInstructionFile, "\n")
var toolCorrectionInstruction = strings.TrimSuffix(toolCorrectionInstructionFile, "\n")
