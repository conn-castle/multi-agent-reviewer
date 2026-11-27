package reviewindex

import (
	"strings"
	"testing"
)

func TestPlainRecordAdmitsOnlyOneValueWithPlainUniqueNames(t *testing.T) {
	for body, want := range map[string]bool{
		`{"schema_version":"v1","a":[{"x":1},{"x":2}],"b":{"x":{"y.z-1":[1,[{"k":"Any Value"}]]}}}`: true,
		`{} `:              true,
		`[]`:               true,
		`{}{}`:             false,
		"{\"a\":\"\xff\"}": false,
		strings.Repeat("[", 10001) + strings.Repeat("]", 10001): false,
		`{"a":1} {"a":1}`:      false,
		`1 2`:                  false,
		``:                     false,
		`{"a":1,"a":1}`:        false,
		`{"a":{"b":1,"b":2}}`:  false,
		`[{"c":1,"c":1}]`:      false,
		`{"A":1}`:              false,
		`{"schema_versıon":1}`: false,
		`{"":1}`:               false,
		`{"a":{"Key":1}}`:      false,
		`{"a b":1}`:            false,
		`{"a":1`:               false,
	} {
		if got := plainRecord([]byte(body)); got != want {
			t.Errorf("plainRecord(%q) = %v, want %v", body, got, want)
		}
	}
}
