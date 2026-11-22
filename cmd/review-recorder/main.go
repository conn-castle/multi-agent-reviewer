package main

import (
	"context"
	"log/slog"
	"os"

	"github.com/aws/aws-lambda-go/lambda"
	"github.com/conn-castle/multi-agent-reviewer/internal/awsbody"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/recorder"
)

func main() {
	slog.SetDefault(logctx.New(os.Stdout, "review-recorder"))
	slog.SetLogLoggerLevel(slog.LevelError)
	cfg, err := awsbody.LoadConfig(context.Background())
	if err == nil {
		var handler lambda.Handler
		handler, err = recorder.New(cfg, os.Getenv)
		if err == nil {
			lambda.Start(handler)
			return
		}
	}
	slog.LogAttrs(context.Background(), slog.LevelError, "review_recorder_startup_failed", logctx.CauseOf(err).Attr())
	os.Exit(1)
}
