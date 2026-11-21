package ecscompletion

import (
	"encoding/json"
	"errors"
	"regexp"
	"strings"

	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
)

var definitionPrefix = regexp.MustCompile(`^arn:[a-z0-9-]+:ecs:[a-z0-9-]+:[0-9]{12}:task-definition/$`)
var definitionName = regexp.MustCompile(`^[A-Za-z0-9_-]+:[1-9][0-9]*$`)
var taskFamilyName = regexp.MustCompile(`^[A-Za-z0-9_-]{1,255}$`)

// DecodeDefinitions expands the compact deployment configuration into the exact
// ARN/image pins used by both handlers.
func DecodeDefinitions(body []byte) (map[string]Definition, error) {
	invalid := errors.New("completion definitions configuration is invalid")
	var fields map[string]json.RawMessage
	if len(body) > 64<<10 || json.Unmarshal(body, &fields) != nil || len(fields) == 0 {
		return nil, invalid
	}
	var config struct {
		Version     int      `json:"version"`
		Prefix      string   `json:"prefix"`
		Images      []string `json:"images"`
		Definitions []struct {
			Name    string `json:"name"`
			Stage   string `json:"stage"`
			Image   *int   `json:"image"`
			Fixture bool   `json:"fixture,omitempty"`
		} `json:"definitions"`
	}
	if manifests.DecodeJSON(body, &config) != nil || config.Version != 1 || !definitionPrefix.MatchString(config.Prefix) || len(config.Images) == 0 || len(config.Definitions) == 0 {
		return nil, invalid
	}
	definitions := make(map[string]Definition, len(config.Definitions))
	for _, entry := range config.Definitions {
		if !definitionName.MatchString(entry.Name) || entry.Image == nil || *entry.Image < 0 || *entry.Image >= len(config.Images) || config.Images[*entry.Image] == "" {
			return nil, invalid
		}
		switch entry.Stage {
		case "review", "extract", "normalize":
		default:
			return nil, invalid
		}
		arn := config.Prefix + entry.Name
		if _, duplicate := definitions[arn]; duplicate {
			return nil, invalid
		}
		definitions[arn] = Definition{Stage: entry.Stage, Image: config.Images[*entry.Image], Fixture: entry.Fixture}
	}
	return definitions, nil
}

// StopOnlyTask binds a configured family to the groups in which MAR launches it.
type StopOnlyTask struct {
	family     string
	executions []string
	directAuth bool
	stack      string
}

// DecodeStopOnlyTasks expands the log-only allowlist in the configured cluster's
// account and Region. A missing allowlist is accepted so that receipts are
// still stored while a stack update has replaced this function's code but not
// yet its environment. The infrastructure tests hold the generated allowlist
// to every check made here.
func DecodeStopOnlyTasks(body []byte, cluster string) (map[string]StopOnlyTask, error) {
	if len(body) == 0 {
		return nil, nil
	}
	invalid := errors.New("stop-only task configuration is invalid")
	namespace, _, ok := strings.Cut(cluster, ":cluster/")
	taskPrefix := namespace + ":task-definition/"
	if !ok || !definitionPrefix.MatchString(taskPrefix) {
		return nil, invalid
	}
	executionPrefix := strings.Replace(namespace, ":ecs:", ":states:", 1) + ":execution:"
	stackPrefix := strings.Replace(namespace, ":ecs:", ":cloudformation:", 1) + ":stack/"
	var config struct {
		Prefix    string `json:"prefix"`
		Workflows []struct {
			Families []string `json:"families"`
			Machines []string `json:"machines"`
		} `json:"workflows"`
		Auth map[string]string `json:"auth"`
		SQL  struct {
			Family string `json:"family"`
			Stack  string `json:"stack"`
		} `json:"sql"`
	}
	if len(body) > 4096 || manifests.DecodeJSON(body, &config) != nil || len(config.Workflows) == 0 || len(config.Auth) == 0 || len(config.SQL.Stack) <= len(stackPrefix) || !strings.HasPrefix(config.SQL.Stack, stackPrefix) {
		return nil, invalid
	}
	tasks := make(map[string]StopOnlyTask)
	add := func(name string, task StopOnlyTask) bool {
		if task.stack == "" {
			task.family = config.Prefix + name
		} else {
			task.family = name
		}
		arn := taskPrefix + task.family
		if _, duplicate := tasks[arn]; duplicate || name == "" || !taskFamilyName.MatchString(task.family) {
			return false
		}
		tasks[arn] = task
		return true
	}
	for _, batch := range config.Workflows {
		if len(batch.Families) == 0 || len(batch.Machines) == 0 {
			return nil, invalid
		}
		executions := make([]string, 0, len(batch.Machines))
		for _, machine := range batch.Machines {
			if !executionName.MatchString(machine) {
				return nil, invalid
			}
			executions = append(executions, executionPrefix+machine+"-")
		}
		for _, name := range batch.Families {
			if !add(name, StopOnlyTask{executions: executions}) {
				return nil, invalid
			}
		}
	}
	for machine, name := range config.Auth {
		if !executionName.MatchString(machine) || !add(name, StopOnlyTask{
			executions: []string{executionPrefix + machine + "-"},
			directAuth: true,
		}) {
			return nil, invalid
		}
	}
	if !add(config.SQL.Family, StopOnlyTask{stack: config.SQL.Stack}) {
		return nil, invalid
	}
	return tasks, nil
}
