// Package agentoutput seals and verifies screened output parts.
package agentoutput

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
)

const (
	SealBytes     = 4 << 20
	RetainedBytes = 128 << 20
	MaxPartBytes  = 16 << 20
	sealedSchema  = "agent-output-part.v2"
)

var streamName = regexp.MustCompile(`^[a-z][a-z0-9.-]{0,63}$`)

// Invocation identifies the process that owns a step's capture. Call and
// Invocation on each record identify work within that process.
type Invocation struct {
	ECS   string `json:"ecs_task_arn,omitempty"`
	Local string `json:"local_invocation_id,omitempty"`
}

func (i Invocation) Valid() bool {
	return (i.Local == "" && logctx.ECSTaskARN(i.ECS) != "") ||
		(i.ECS == "" && artifacts.ValidID(i.Local))
}

type ScreenedRecord struct {
	Sequence   int       `json:"sequence"`
	Stream     string    `json:"stream"`
	Call       int       `json:"call,omitempty"`
	Invocation int       `json:"invocation,omitempty"`
	Redacted   bool      `json:"redacted,omitempty"`
	Continued  bool      `json:"continued,omitempty"`
	Continues  bool      `json:"continues,omitempty"`
	Time       time.Time `json:"time"`
	ElapsedMS  int64     `json:"elapsed_ms"`
	Data       []byte    `json:"data"`
}

type PartInfo struct {
	Sequence int    `json:"sequence"`
	Bytes    int    `json:"screened_bytes"`
	Size     int64  `json:"size_bytes"`
	SHA256   string `json:"sha256"`
}

type SealedPart struct {
	Schema   string           `json:"schema_version"`
	Identity Invocation       `json:"identity"`
	Sequence int              `json:"sequence"`
	Records  []ScreenedRecord `json:"records"`
}

func PartName(n int) string { return fmt.Sprintf("%06d.gz", n) }

func PartNumber(name string) (int, bool) {
	n, err := strconv.Atoi(strings.TrimSuffix(name, ".gz"))
	return n, err == nil && n > 0 && n <= RetainedBytes/SealBytes && PartName(n) == name
}

// Spool groups screened bytes independently of their arrival time. The caller
// owns screening and provides a bounded asynchronous destination for full parts.
type Spool struct {
	identity           Invocation
	seal               func(SealedPart)
	part               SealedPart
	bytes              int
	kept, lost         int64
	sequence           int
	embedFirstFullPart bool
}

// NewSpool keeps a first full part available for the result when requested.
// Any additional screened byte seals that part and starts a new one.
func NewSpool(identity Invocation, embedFirstFullPart bool, seal func(SealedPart)) *Spool {
	return &Spool{identity: identity, seal: seal, embedFirstFullPart: embedFirstFullPart}
}

func (s *Spool) Add(record ScreenedRecord) {
	data := record.Data
	continued, continues := record.Continued, record.Continues
	keep := min(int64(len(data)), RetainedBytes-s.kept)
	s.lost += int64(len(data)) - keep
	s.kept += keep
	data = data[:keep]
	for len(data) > 0 {
		if s.bytes == SealBytes {
			s.seal(s.take())
		}
		n := min(len(data), SealBytes-s.bytes)
		s.sequence++
		record.Sequence = s.sequence
		record.Continued = continued || len(data) < int(keep)
		record.Continues = continues || n < len(data)
		record.Data = bytes.Clone(data[:n])
		s.part.Records = append(s.part.Records, record)
		s.bytes += n
		data = data[n:]
	}
	if s.bytes == SealBytes && (!s.embedFirstFullPart || s.part.Sequence != 0) {
		s.seal(s.take())
	}
}

func (s *Spool) take() SealedPart {
	part := s.part
	part.Schema, part.Identity = sealedSchema, s.identity
	part.Sequence++
	s.part = SealedPart{Sequence: part.Sequence}
	s.bytes = 0
	return part
}

func (s *Spool) ReadyToSeal(pending int) bool {
	threshold := SealBytes
	if s.embedFirstFullPart && s.part.Sequence == 0 {
		threshold++
	}
	return s.bytes+pending >= threshold
}

// DiscardBuffered releases the not-yet-sealed part after storage stops.
func (s *Spool) DiscardBuffered(discard func(ScreenedRecord)) {
	for _, record := range s.part.Records {
		discard(record)
		clear(record.Data)
	}
	s.part.Records = nil
	s.bytes = 0
}

func (s *Spool) DiscardedBytes() int64 { return s.lost }

func (s *Spool) Finish() (SealedPart, int64, int64) { return s.take(), s.kept, s.lost }

func EncodeSealedPart(part SealedPart) ([]byte, PartInfo, error) {
	n, err := part.validate()
	if err != nil {
		return nil, PartInfo{}, err
	}
	var out bytes.Buffer
	zw, err := gzip.NewWriterLevel(&out, gzip.BestSpeed)
	if err != nil {
		return nil, PartInfo{}, err
	}
	if err := errors.Join(json.NewEncoder(zw).Encode(part), zw.Close()); err != nil {
		return nil, PartInfo{}, err
	}
	size, hash := artifacts.HashBytes(out.Bytes())
	if size > MaxPartBytes {
		return nil, PartInfo{}, fmt.Errorf("encoded capture part exceeds limit")
	}
	return out.Bytes(), PartInfo{Sequence: part.Sequence, Bytes: n, Size: size, SHA256: hash}, nil
}

func DecodeSealedPart(body []byte) (SealedPart, PartInfo, error) {
	var part SealedPart
	if err := DecodeGzipJSON(body, MaxPartBytes, MaxPartBytes, &part); err != nil {
		return part, PartInfo{}, err
	}
	n, err := part.validate()
	size, hash := artifacts.HashBytes(body)
	return part, PartInfo{Sequence: part.Sequence, Bytes: n, Size: size, SHA256: hash}, err
}

func (p SealedPart) validate() (int, error) {
	if p.Schema != sealedSchema || !p.Identity.Valid() || p.Sequence < 1 || p.Sequence > RetainedBytes/SealBytes+1 {
		return 0, fmt.Errorf("capture part identity is invalid")
	}
	var total, prior int
	for i, r := range p.Records {
		if (r.Continued && (i != 0 || p.Sequence == 1)) || (r.Continues && i != len(p.Records)-1) ||
			r.Sequence < 1 || (prior != 0 && r.Sequence != prior+1) || !streamName.MatchString(r.Stream) ||
			r.Invocation < 0 || r.Call < 0 || len(r.Data) < 1 || len(r.Data) > SealBytes-total {
			return 0, fmt.Errorf("capture record is invalid")
		}
		total += len(r.Data)
		prior = r.Sequence
	}
	return total, nil
}

// DecodeGzipJSON permits exactly one bounded gzip member and one JSON value.
func DecodeGzipJSON(body []byte, compressedLimit, expandedLimit int64, dest any) error {
	if int64(len(body)) > compressedLimit {
		return fmt.Errorf("compressed object exceeds size limit")
	}
	src := bytes.NewReader(body)
	zr, err := gzip.NewReader(src)
	if err != nil {
		return fmt.Errorf("invalid gzip object: %w", err)
	}
	defer zr.Close()
	zr.Multistream(false)
	limited := &io.LimitedReader{R: zr, N: expandedLimit + 1}
	dec := json.NewDecoder(limited)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dest); err != nil {
		if limited.N == 0 {
			return fmt.Errorf("expanded object exceeds size limit")
		}
		return fmt.Errorf("invalid gzip JSON: %w", err)
	}
	err = dec.Decode(new(any))
	if limited.N == 0 {
		return fmt.Errorf("expanded object exceeds size limit")
	}
	if err != io.EOF || src.Len() != 0 {
		return fmt.Errorf("gzip object contains trailing or corrupt data")
	}
	return nil
}
