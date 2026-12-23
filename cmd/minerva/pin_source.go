package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/YegorMy/minerva"
	"github.com/YegorMy/minerva/internal/adapters/aluna"
	"github.com/YegorMy/minerva/model"
)

// The only file eligible for an on-demand poll is this turn's conversation in
// the owner's configured Aluna source. The normal poll uses the same cursor.
func writeOwnerNote(ctx context.Context, svc *minerva.Service, auth model.Auth, r model.AgentNoteWrite, o commandOptions) (model.BeliefReceipt, error) {
	if r.Source == nil {
		return svc.WriteAgentNote(ctx, auth, r)
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	receipt, err := svc.WriteAgentNote(ctx, auth, r)
	if !errors.Is(err, model.ErrPinSourcePending) {
		return receipt, err
	}
	key := r.Decision.Conversation
	id, ok := strings.CutPrefix(key.ExternalID, aluna.SessionKey(""))
	if !ok || id == "" || filepath.Base(id) != id || !filepath.IsLocal(id) || o.alunaRoot == "" || o.space != key.SpaceID || o.origin != key.Origin {
		return receipt, model.ErrPinSourcePending
	}
	path := filepath.Join(o.alunaRoot, id+".jsonl")
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return receipt, model.ErrPinSourcePending
	}
	importer := model.Auth{Principal: "local-owner", Owner: true, Writable: true}
	for {
		synced, err := svc.SyncOnceMode(ctx, importer, "aluna", o.origin, o.space, path, model.SyncPoll)
		if err != nil {
			return receipt, model.ErrPinSourcePending
		}
		receipt, err = svc.WriteAgentNote(ctx, auth, r)
		if ctx.Err() != nil {
			return receipt, model.ErrPinSourcePending
		}
		if !errors.Is(err, model.ErrPinSourcePending) || synced.Files == nil || synced.Files.CatchingUp == 0 {
			return receipt, err
		}
	}
}
