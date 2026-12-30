// Package provider defines the interface for service providers: components
// that capture and restore state outside the workspace's files, such as
// Docker Compose services and (later) local databases.
//
// Files and Git are not providers. They are the core of every snapshot, and
// the restore engine is built around them. Providers add optional sections
// to a snapshot and run after the files are restored.
//
// A provider implements Provider. If it can also restore its state, it
// implements Restorer as well; callers detect that with a type assertion,
// so no provider is forced to support every operation.
package provider

import (
	"context"
	"encoding/json"
	"log/slog"

	"github.com/seyhachhorn-dev/rewind/internal/storage/blob"
)

// Env is what a provider may use. Providers must stay within Root.
type Env struct {
	Root   string // canonical workspace root
	Logger *slog.Logger
	// Blobs stores large captured content (e.g. database dumps). Hashes of
	// stored blobs must be returned in Captured.Blobs so that they are
	// verified before restore and kept by garbage collection.
	Blobs *blob.Store
}

// Captured is the result of Provider.Capture.
type Captured struct {
	State    json.RawMessage // must never contain secret values
	Blobs    []string        // hashes of blobs the state references
	Warnings []string
}

// Provider captures and compares one kind of state.
type Provider interface {
	// Name is the stable key of this provider's section in manifests.
	Name() string
	// Detect reports whether the provider applies to the workspace. It must
	// be cheap and must not contact external services.
	Detect(ctx context.Context, env Env) (bool, error)
	// Capture records the provider's current state.
	Capture(ctx context.Context, env Env) (Captured, error)
	// Describe renders a captured state as human-readable lines.
	Describe(state json.RawMessage) ([]string, error)
	// Diff compares a captured state with the current state.
	Diff(ctx context.Context, env Env, snapshot json.RawMessage) ([]Change, error)
}

// Change is one difference reported by Diff.
type Change struct {
	Subject string // e.g. "service db"
	Detail  string // e.g. "running → stopped"
}

// Restorer is implemented by providers that can restore their state.
type Restorer interface {
	// PlanRestore computes the steps needed to return to snapshot. It
	// changes nothing.
	PlanRestore(ctx context.Context, env Env, snapshot json.RawMessage) (Plan, error)
	// Apply executes steps in order, verifies the outcome, and reports one
	// result per step.
	Apply(ctx context.Context, env Env, steps []Step) []Result
}

// Plan is a provider's restore plan.
type Plan struct {
	Steps []Step
	Notes []string // things the provider will not or cannot do
}

// Step is one planned provider action.
type Step struct {
	Provider string
	Action   string // provider-defined, e.g. "start", "stop", "recreate"
	Subject  string // e.g. a service name
	Target   string // provider-defined identifier, e.g. a container ID
	Detail   string // human-readable reason
	// Data is a provider-defined payload carried from PlanRestore to Apply,
	// so providers need not keep state between the two calls.
	Data json.RawMessage
}

// Result reports the outcome of a step.
type Result struct {
	Step Step
	Err  error // nil if the step succeeded and verified
}
