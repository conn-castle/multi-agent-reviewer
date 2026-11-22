package agentoutput

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"sort"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
)

// Source is the read surface required for discovery. An artifacts.S3
// implements it, while an exact-reference check needs no listing permission.
type Source interface {
	ListKeys(context.Context, string, string) ([]string, error)
	GetExact(context.Context, string, string, io.Writer, int64) (int64, string, error)
}

type Gap struct {
	Reason      string
	First, Last int // inclusive part range, or zero when no part number is known
}

type Sequence struct {
	LaunchOrdinal int
	TaskARN       string
	Records       []Record
	Terminal      *Terminal
	Complete      bool
	Gaps          []Gap
}

// Read discovers every launched task below a step folder. It returns verified
// records even when a sequence has gaps. A key that is not a part name is a
// gap of the sequence it belongs to; one outside any sequence is an error that
// leaves the other sequences intact. Storage failures and corruption also
// return an error. An empty result means no new-layout output was found.
func Read(ctx context.Context, source Source, bucket, step string) ([]Sequence, error) {
	if artifacts.ValidRelativePath(step) != nil {
		return nil, errors.New("agent output step folder invalid")
	}
	prefix := step + "/" + Folder
	keys, err := source.ListKeys(ctx, bucket, prefix)
	if err != nil {
		return nil, err
	}
	type launch struct {
		ordinal int
		task    string
	}
	type launchKeys struct {
		parts   []partKey
		invalid int
	}
	launches := make(map[launch]*launchKeys)
	var order []launch
	stray := 0
	for _, key := range keys {
		part, err := parseKey(prefix, key)
		valid := err == nil && part.number != 0
		if !valid {
			if part, _, valid = parseLaunch(prefix, key); !valid {
				stray++
				continue
			}
		}
		id := launch{part.ordinal, part.task}
		if launches[id] == nil {
			launches[id] = &launchKeys{}
			order = append(order, id)
		}
		if err == nil && part.number != 0 {
			launches[id].parts = append(launches[id].parts, part)
		} else {
			launches[id].invalid++
		}
	}
	sort.Slice(order, func(i, j int) bool {
		return order[i].ordinal < order[j].ordinal ||
			(order[i].ordinal == order[j].ordinal && order[i].task < order[j].task)
	})
	var sequences []Sequence
	var readErr error
	if stray > 0 {
		readErr = fmt.Errorf("%d agent output keys are outside any launch sequence", stray)
	}
	for _, id := range order {
		sequence, err := readSequence(ctx, source, bucket, id.ordinal, id.task, launches[id].parts, launches[id].invalid)
		sequences = append(sequences, sequence)
		readErr = errors.Join(readErr, err)
	}
	return sequences, readErr
}

func readSequence(ctx context.Context, source Source, bucket string, ordinal int, task string, keys []partKey, invalidKeys int) (Sequence, error) {
	sort.Slice(keys, func(i, j int) bool { return keys[i].number < keys[j].number })
	result := Sequence{LaunchOrdinal: ordinal, TaskARN: task}
	observed := make(map[int]Part, len(keys))
	decoded := make(map[int]int64, len(keys))
	next := 1
	var kept int64
	var readErr error
	addError := func(part int, reason string, err error) {
		result.Gaps = append(result.Gaps, Gap{reason, part, part})
		if part == 0 {
			readErr = errors.Join(readErr, fmt.Errorf("agent output launch %d task %s: %w", ordinal, task, err))
		} else {
			readErr = errors.Join(readErr, fmt.Errorf("agent output launch %d task %s part %06d: %w", ordinal, task, part, err))
		}
	}
	for range invalidKeys {
		addError(0, "invalid_part_key", errors.New("key is not a part name"))
	}
	for i, key := range keys {
		if key.number < next {
			continue // All copies of a duplicate number are ambiguous.
		}
		if key.number > next {
			result.Gaps = append(result.Gaps, Gap{"missing_part", next, key.number - 1})
		}
		next = key.number + 1
		if i+1 < len(keys) && key.number == keys[i+1].number {
			addError(key.number, "duplicate_part", errors.New("duplicate agent output part number"))
			continue
		}
		var body bytes.Buffer
		if _, _, err := source.GetExact(ctx, bucket, key.key, &body, MaxObjectBytes); err != nil {
			addError(key.number, "read_failed", err)
			continue
		}
		size, digest := artifacts.HashBytes(body.Bytes())
		if digest != key.sha256 {
			addError(key.number, "digest_mismatch", artifacts.ErrIntegrity)
			continue
		}
		observed[key.number] = Part{Number: key.number, SHA256: digest, SizeBytes: size}
		part, err := decodePart(key.number, body.Bytes())
		if err != nil {
			addError(key.number, "invalid_part", err)
			continue
		}
		if kept+part.kept > MaxKeptBytes {
			addError(key.number, "invalid_part", errors.New("agent output exceeds the kept byte ceiling"))
			break
		}
		kept += part.kept
		decoded[key.number] = part.kept
		result.Records = append(result.Records, part.records...)
		if part.terminal != nil {
			if i != len(keys)-1 {
				addError(key.number, "unexpected_terminal", errors.New("agent output terminal line precedes another part"))
			} else {
				result.Terminal = part.terminal
			}
		}
	}
	if result.Terminal == nil {
		result.Gaps = append(result.Gaps, Gap{Reason: "missing_terminal"})
	} else {
		// The declared total is at least the bytes of the listed parts that
		// verified, and each unverified listed part adds at most one part's
		// plain bytes. With no unverified part this requires equality.
		parts := result.Terminal.Parts
		last := parts[len(parts)-1].Number
		verified, unverified := decoded[last], int64(0)
		for _, expected := range parts[:len(parts)-1] {
			actual, found := observed[expected.Number]
			if found && actual != expected {
				addError(expected.Number, "digest_or_size_mismatch", artifacts.ErrIntegrity)
			}
			if n, ok := decoded[expected.Number]; ok && actual == expected {
				verified += n
			} else {
				unverified++
			}
		}
		if declared := *result.Terminal.KeptBytes; declared < verified || declared > verified+unverified*MaxPlainBytes {
			addError(last, "kept_size_mismatch", artifacts.ErrIntegrity)
		}
	}
	slices.SortStableFunc(result.Gaps, func(a, b Gap) int { return a.First - b.First })
	result.Complete = len(result.Gaps) == 0
	return result, readErr
}
