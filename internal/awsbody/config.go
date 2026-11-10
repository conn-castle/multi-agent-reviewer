// Package awsbody avoids Smithy's post-close WriterTo EOF for seekable request bodies.
package awsbody

import (
	"context"
	"fmt"
	"io"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/smithy-go/middleware"
	smithyhttp "github.com/aws/smithy-go/transport/http"
)

// LoadConfig preserves caller options and the SDK HTTP client and defaults.
func LoadConfig(ctx context.Context, options ...func(*config.LoadOptions) error) (aws.Config, error) {
	return config.LoadDefaultConfig(ctx, append(append([]func(*config.LoadOptions) error(nil), options...), config.WithAPIOptions([]func(*middleware.Stack) error{HideWriterTo}))...)
}

// HideWriterTo keeps seekable streams seekable while hiding WriterTo from Build.
// smithy-go v1.28.7–v1.28.9 returns EOF from WriteTo after Close, which can
// make net/http close the connection while the response is still being read.
// Remove after pinning an upstream fix and qualifying the same forced schedule.
func HideWriterTo(stack *middleware.Stack) error {
	return stack.Finalize.Add(middleware.FinalizeMiddlewareFunc("MARHideBodyWriterTo", func(ctx context.Context, in middleware.FinalizeInput, next middleware.FinalizeHandler) (middleware.FinalizeOutput, middleware.Metadata, error) {
		req, ok := in.Request.(*smithyhttp.Request)
		if !ok {
			return next.HandleFinalize(ctx, in)
		}
		stream, ok := req.GetStream().(io.ReadSeeker)
		if !ok {
			return next.HandleFinalize(ctx, in)
		}
		if _, ok := stream.(io.WriterTo); !ok {
			return next.HandleFinalize(ctx, in)
		}
		wrapped, err := req.SetStream(struct{ io.ReadSeeker }{stream})
		if err != nil {
			return middleware.FinalizeOutput{}, middleware.Metadata{}, fmt.Errorf("hide request body WriterTo: %w", err)
		}
		in.Request = wrapped
		return next.HandleFinalize(ctx, in)
	}), middleware.After)
}
