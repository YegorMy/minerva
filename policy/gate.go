// Package policy defines an optional host safety/authorization gate. A future
// Primus integration can implement Gate without Minerva importing that runtime.
package policy

import (
	"context"
	"github.com/YegorMy/minerva/model"
)

type Operation string

const (
	SourceIngest   Operation = "source.ingest"
	SourceRead     Operation = "source.read"
	SourceSearch   Operation = "source.search"
	MemoryWrite    Operation = "memory.write"
	MemoryHistory  Operation = "memory.history"
	ArtifactDelete Operation = "artifact.delete"
	IndexRebuild   Operation = "index.rebuild"
	Backup         Operation = "store.backup"
	Export         Operation = "store.export"
)

type Request struct {
	Auth      model.Auth
	Operation Operation
	SpaceID   string
	ObjectID  string
}

type Gate interface {
	Authorize(context.Context, Request) error
}
type GateFunc func(context.Context, Request) error

func (f GateFunc) Authorize(ctx context.Context, r Request) error { return f(ctx, r) }

// Authorize enforces the local capability ceiling before the additional gate.
// A safety gate may deny authority, but never amplify the caller's local grant.
// Any gate error fails closed without exposing its potentially sensitive detail.
func Authorize(ctx context.Context, gate Gate, r Request) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if r.Auth.Principal == "" {
		return model.ErrDenied
	}
	switch r.Operation {
	case ArtifactDelete, IndexRebuild, Backup, Export:
		if !r.Auth.Owner {
			return model.ErrDenied
		}
	case SourceIngest, MemoryWrite:
		if err := Check(r.Auth, r.SpaceID, true); err != nil {
			return err
		}
	case SourceRead, SourceSearch, MemoryHistory:
		if err := Check(r.Auth, r.SpaceID, false); err != nil {
			return err
		}
	default:
		return model.ErrDenied
	}
	if gate != nil {
		if err := gate.Authorize(ctx, r); err != nil {
			return model.ErrDenied
		}
	}
	return nil
}

// Check is the local scope/capability ceiling for trusted in-process callers.
func Check(auth model.Auth, space string, write bool) error {
	if auth.Principal == "" || space == "" {
		return model.ErrDenied
	}
	if auth.Owner {
		return nil
	}
	if write && !auth.Writable {
		return model.ErrDenied
	}
	for _, allowed := range auth.Spaces {
		if allowed == space {
			return nil
		}
	}
	return model.ErrDenied
}
