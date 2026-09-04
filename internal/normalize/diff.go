package normalize

import (
	"bufio"
	"bytes"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

// ParseDiffLocations returns the commentable (path, side, line) tuples from a
// unified diff. Context lines produce only RIGHT; deletions produce only LEFT;
// additions produce only RIGHT. The head path is used for added, modified, and
// renamed files; the old path is used for deleted files.
func ParseDiffLocations(diff []byte) (map[Location]struct{}, error) {
	if len(diff) > DiffLimitBytes {
		return nil, classified(reviewer.InvalidRequest, "diff", "reviewed diff exceeds the size limit")
	}
	if len(diff) == 0 {
		return map[Location]struct{}{}, nil
	}
	if !utf8.Valid(diff) {
		return nil, classified(reviewer.InvalidRequest, "diff", "reviewed diff is not valid UTF-8")
	}

	locations := make(map[Location]struct{})
	scanner := bufio.NewScanner(bytes.NewReader(diff))
	scanner.Buffer(make([]byte, 0, 64*1024), DiffLimitBytes+1)

	var (
		inFile    bool
		binary    bool
		deleted   bool
		oldPath   string
		newPath   string
		hunkOld   int
		hunkNew   int
		oldRemain int
		newRemain int
		inHunk    bool
	)

	flushFile := func() error {
		if inHunk && (oldRemain != 0 || newRemain != 0) {
			return classified(reviewer.InvalidRequest, "diff", "reviewed diff hunk line counts do not match")
		}
		inFile = false
		binary = false
		deleted = false
		oldPath = ""
		newPath = ""
		inHunk = false
		oldRemain = 0
		newRemain = 0
		return nil
	}

	add := func(path string, side Side, line int) error {
		if path == "" || line < 1 {
			return nil
		}
		if !validRepositoryPath(path) {
			return nil
		}
		if len(locations) >= MaxDiffLocations {
			return classified(reviewer.InvalidRequest, "diff", "reviewed diff exceeds the location limit")
		}
		locations[Location{Path: path, Side: side, Line: line}] = struct{}{}
		return nil
	}

	for scanner.Scan() {
		line := scanner.Text()
		switch {
		case strings.HasPrefix(line, "diff --git "):
			if err := flushFile(); err != nil {
				return nil, err
			}
			inFile = true
			deleted = false
			binary = false
		case !inFile:
			if strings.TrimSpace(line) == "" {
				continue
			}
			return nil, classified(reviewer.InvalidRequest, "diff", "reviewed diff is not a unified diff")
		case strings.HasPrefix(line, "deleted file mode "):
			deleted = true
		case strings.HasPrefix(line, "new file mode "):
			deleted = false
		case line == "GIT binary patch" || strings.HasPrefix(line, "Binary files ") || strings.HasPrefix(line, "BIN "):
			binary = true
			inHunk = false
		case inHunk && !binary && (strings.HasPrefix(line, " ") || strings.HasPrefix(line, "+") || strings.HasPrefix(line, "-")):
			commentPath := newPath
			if deleted || newPath == "" {
				commentPath = oldPath
			}
			switch line[0] {
			case ' ':
				if oldRemain <= 0 || newRemain <= 0 {
					return nil, classified(reviewer.InvalidRequest, "diff", "reviewed diff hunk line counts do not match")
				}
				if !deleted && newPath != "" {
					if err := add(commentPath, SideRight, hunkNew); err != nil {
						return nil, err
					}
				}
				hunkOld++
				hunkNew++
				oldRemain--
				newRemain--
			case '-':
				if oldRemain <= 0 {
					return nil, classified(reviewer.InvalidRequest, "diff", "reviewed diff hunk line counts do not match")
				}
				if err := add(commentPath, SideLeft, hunkOld); err != nil {
					return nil, err
				}
				hunkOld++
				oldRemain--
			case '+':
				if newRemain <= 0 {
					return nil, classified(reviewer.InvalidRequest, "diff", "reviewed diff hunk line counts do not match")
				}
				if deleted {
					return nil, classified(reviewer.InvalidRequest, "diff", "reviewed diff is malformed")
				}
				if err := add(commentPath, SideRight, hunkNew); err != nil {
					return nil, err
				}
				hunkNew++
				newRemain--
			}
		case strings.HasPrefix(line, "--- "):
			path, ok := fileHeaderPath(line[4:], "a/")
			if !ok {
				return nil, classified(reviewer.InvalidRequest, "diff", "reviewed diff is malformed")
			}
			if path != "/dev/null" {
				oldPath = path
			} else {
				oldPath = ""
			}
		case strings.HasPrefix(line, "+++ "):
			path, ok := fileHeaderPath(line[4:], "b/")
			if !ok {
				return nil, classified(reviewer.InvalidRequest, "diff", "reviewed diff is malformed")
			}
			if path != "/dev/null" {
				newPath = path
			} else {
				newPath = ""
				deleted = true
			}
		case strings.HasPrefix(line, "@@ "):
			if binary {
				continue
			}
			if inHunk && (oldRemain != 0 || newRemain != 0) {
				return nil, classified(reviewer.InvalidRequest, "diff", "reviewed diff hunk line counts do not match")
			}
			oldStart, oldCount, newStart, newCount, err := parseHunkHeader(line)
			if err != nil {
				return nil, err
			}
			inHunk = true
			hunkOld = oldStart
			hunkNew = newStart
			oldRemain = oldCount
			newRemain = newCount
		case strings.HasPrefix(line, "\\"):
			continue
		case inHunk && line == "":
			return nil, classified(reviewer.InvalidRequest, "diff", "reviewed diff is malformed")
		default:
			if inHunk && !strings.HasPrefix(line, "index ") && !looksLikeFileHeader(line) {
				return nil, classified(reviewer.InvalidRequest, "diff", "reviewed diff is malformed")
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, classified(reviewer.InvalidRequest, "diff", "reviewed diff could not be read")
	}
	if err := flushFile(); err != nil {
		return nil, err
	}
	return locations, nil
}

func looksLikeFileHeader(line string) bool {
	switch {
	case strings.HasPrefix(line, "index "),
		strings.HasPrefix(line, "similarity index "),
		strings.HasPrefix(line, "dissimilarity index "),
		strings.HasPrefix(line, "rename from "),
		strings.HasPrefix(line, "rename to "),
		strings.HasPrefix(line, "copy from "),
		strings.HasPrefix(line, "copy to "),
		strings.HasPrefix(line, "old mode "),
		strings.HasPrefix(line, "new mode "),
		strings.HasPrefix(line, "new file mode "),
		strings.HasPrefix(line, "deleted file mode "),
		strings.HasPrefix(line, "old file mode "):
		return true
	default:
		return false
	}
}

func fileHeaderPath(raw, prefix string) (string, bool) {
	raw = strings.TrimSpace(raw)
	if i := strings.IndexByte(raw, '\t'); i >= 0 {
		raw = raw[:i]
	}
	if raw == "/dev/null" {
		return "/dev/null", true
	}
	if strings.HasPrefix(raw, `"`) {
		unquoted, err := strconv.Unquote(raw)
		if err != nil {
			return "", false
		}
		raw = unquoted
	}
	return stripPathPrefix(raw, prefix)
}

func stripPathPrefix(path, prefix string) (string, bool) {
	if path == "/dev/null" {
		return "/dev/null", true
	}
	if !strings.HasPrefix(path, prefix) {
		return "", false
	}
	path = strings.TrimPrefix(path, prefix)
	if path == "" {
		return "", false
	}
	return path, true
}

func parseHunkHeader(line string) (oldStart, oldCount, newStart, newCount int, err error) {
	if !strings.HasPrefix(line, "@@ ") {
		return 0, 0, 0, 0, classified(reviewer.InvalidRequest, "diff", "reviewed diff is malformed")
	}
	rest := strings.TrimPrefix(line, "@@ ")
	at := strings.Index(rest, " @@")
	if at < 0 {
		return 0, 0, 0, 0, classified(reviewer.InvalidRequest, "diff", "reviewed diff is malformed")
	}
	spec := strings.Fields(rest[:at])
	if len(spec) != 2 || !strings.HasPrefix(spec[0], "-") || !strings.HasPrefix(spec[1], "+") {
		return 0, 0, 0, 0, classified(reviewer.InvalidRequest, "diff", "reviewed diff is malformed")
	}
	oldStart, oldCount, err = parseHunkRange(spec[0][1:])
	if err != nil {
		return 0, 0, 0, 0, err
	}
	newStart, newCount, err = parseHunkRange(spec[1][1:])
	if err != nil {
		return 0, 0, 0, 0, err
	}
	return oldStart, oldCount, newStart, newCount, nil
}

func parseHunkRange(spec string) (start, count int, err error) {
	startStr, countStr, ok := strings.Cut(spec, ",")
	if !ok {
		start, err = strconv.Atoi(spec)
		if err != nil || start < 0 {
			return 0, 0, classified(reviewer.InvalidRequest, "diff", "reviewed diff is malformed")
		}
		return start, 1, nil
	}
	start, err = strconv.Atoi(startStr)
	if err != nil || start < 0 {
		return 0, 0, classified(reviewer.InvalidRequest, "diff", "reviewed diff is malformed")
	}
	count, err = strconv.Atoi(countStr)
	if err != nil || count < 0 {
		return 0, 0, classified(reviewer.InvalidRequest, "diff", "reviewed diff is malformed")
	}
	return start, count, nil
}

func classified(class reviewer.Classification, phase, message string) error {
	return &reviewer.Error{
		Provider:       "normalizer",
		Classification: class,
		Phase:          phase,
		Message:        message,
	}
}
