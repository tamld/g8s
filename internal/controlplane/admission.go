package controlplane

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"reflect"

	"github.com/tamld/g8s/internal/policy"
)

// admit applies the supervisor policy to a task. Every enqueue path ends in
// SubmitTask or ResubmitTask, so this is the one place that cannot be skipped.
//
// The worker reads the payload, while other readers use the request fields. If
// the two disagree, both views must be acceptable.
func admit(ctx context.Context, entrypoint string, req SubmitTaskRequest, payload json.RawMessage) error {
	var p struct {
		Prompt       string   `json:"prompt"`
		Provider     string   `json:"provider"`
		Model        string   `json:"model"`
		Role         string   `json:"role"`
		Permission   string   `json:"permission"`
		Effort       string   `json:"effort"`
		AuthorModel  string   `json:"author_model"`
		AuthorFamily string   `json:"author_family"`
		AddDirs      []string `json:"add_dirs"`
	}
	if len(payload) > 0 {
		if err := json.Unmarshal(payload, &p); err != nil {
			return fmt.Errorf("read payload for policy: %w", err)
		}
	}
	view := func(payload, field string, payloadFirst bool) string {
		if (payloadFirst && payload != "") || field == "" {
			return payload
		}
		return field
	}
	build := func(payloadFirst bool) policy.Request {
		dirs := p.AddDirs
		if len(dirs) == 0 {
			dirs = req.AddDirs
		}
		return policy.Request{
			Entrypoint: entrypoint,
			Provider:   view(p.Provider, req.Provider, payloadFirst),
			Model:      view(p.Model, req.Model, payloadFirst),
			// The defaults are those of ValidateSubmitRequest.
			Role:         cmp.Or(view(p.Role, req.Role, payloadFirst), "collector"),
			Permission:   cmp.Or(view(p.Permission, req.Permission, payloadFirst), "read_only"),
			Effort:       view(p.Effort, req.Effort, payloadFirst),
			AuthorModel:  p.AuthorModel,
			AuthorFamily: p.AuthorFamily,
			AddDirs:      dirs,
			Prompt:       p.Prompt,
		}
	}
	var extra []string
	if req.PolicyFile != "" {
		extra = append(extra, req.PolicyFile)
	}
	worker, fields := build(true), build(false)
	if err := policy.Admit(ctx, worker, extra...); err != nil {
		return err
	}
	if reflect.DeepEqual(worker, fields) {
		return nil
	}
	return policy.Admit(ctx, fields, extra...)
}
