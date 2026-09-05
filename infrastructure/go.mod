// Nested module so `go test ./...` from the repository root does not compile
// AWS CDK Go samples under infrastructure/node_modules.
module github.com/conn-castle/multi-agent-reviewer/infrastructure

go 1.26
