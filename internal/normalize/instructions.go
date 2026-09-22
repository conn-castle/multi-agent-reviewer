package normalize

import (
	_ "embed"
	"strings"
)

// Standalone instruction artifacts are embedded so packaged binaries and
// containers use the same reviewed files without a runtime filesystem dependency.
//
//go:embed instructions/extract.md
var extractionInstructionFile string

//go:embed instructions/group.md
var groupingInstructionFile string

//go:embed instructions/correct.md
var correctionInstructionFile string

//go:embed instructions/correct-tool.md
var toolCorrectionInstruction string

//go:embed instructions/findings-help.txt
var findingToolHelp string

// A file-ending newline is editorial, not an added prompt byte. Preserve the
// existing instruction versions and exact prompt bytes during this relocation.
var extractionInstruction = strings.TrimSuffix(extractionInstructionFile, "\n")
var groupingInstruction = strings.TrimSuffix(groupingInstructionFile, "\n")
var correctionInstruction = strings.TrimSuffix(correctionInstructionFile, "\n")

// Instruction documents the extraction and grouping contract.
var Instruction = extractionInstruction + "\n\n" + groupingInstruction
