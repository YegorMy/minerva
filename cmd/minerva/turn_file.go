package main

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/YegorMy/minerva/internal/adapters/aluna"
	"github.com/YegorMy/minerva/internal/app"
	"github.com/YegorMy/minerva/model"
)

type alunaTurn struct {
	Format         string `json:"format"`
	SpaceID        string `json:"space_id"`
	Origin         string `json:"origin"`
	ConversationID string `json:"conversation_id"`
	TurnID         string `json:"turn_id"`
	StartedBy      string `json:"started_by"`
	OwnerEventID   string `json:"owner_event_id"`
}

func (t alunaTurn) conversationKey() model.TaskConversationKey {
	return model.TaskConversationKey{SpaceID: t.SpaceID, Provider: "aluna", Origin: t.Origin, ExternalID: aluna.SessionKey(t.ConversationID)}
}

func (o mcpOwner) resolveConversationID(space string, explicit *string, current bool) (string, error) {
	if (explicit != nil) == current {
		return "", fmt.Errorf("%w: choose either conversation_id or current_conversation=true", model.ErrInvalid)
	}
	if explicit != nil {
		return *explicit, nil
	}
	turn, err := readAlunaTurn(o.turnFile, space)
	if err == model.ErrTaskTurnUnavailable {
		return "", fmt.Errorf("%w\nThe current conversation requires an available host turn file.", err)
	}
	if err != nil {
		return "", err
	}
	key := turn.conversationKey()
	return app.ConversationID(key.SpaceID, key.Provider, key.Origin, key.ExternalID), nil
}

var errSessionMismatch = errors.New("session_mismatch: omit session_id to use the conversation bound by --turn-file")

func (o mcpOwner) checkWriteSession(session string) error {
	if o.turnFile == "" {
		return nil
	}
	bound, err := turnFileSession(o.turnFile)
	if err == nil && session != bound {
		return errSessionMismatch
	}
	return err
}

// A legacy request with a different spelling may only replay an existing receipt.
func (o mcpOwner) checkSessionOrReplay(ctx context.Context, session, replayMethod string, args any) (any, error) {
	err := o.checkWriteSession(session)
	if err != errSessionMismatch {
		return nil, err
	}
	prior, lookupErr := o.rpc(ctx, "/write", replayMethod, args)
	if prior != nil && lookupErr == nil {
		return prior, nil
	}
	return nil, errors.Join(errSessionMismatch, lookupErr)
}

func (o mcpOwner) writeNote(ctx context.Context, in model.AgentNoteWrite) (any, error) {
	// One tool timeout covers both the replay lookup and the subsequent write.
	ctx, cancel := context.WithTimeout(ctx, o.timeout)
	defer cancel()
	p := memoryNoteParams{AgentNoteWrite: in, PinBudget: o.pinBudget}
	if receipt, err := o.checkSessionOrReplay(ctx, in.SessionID, "memory.note.replay", p); err != nil || receipt != nil {
		return receipt, err
	}
	if in.Source != nil || (o.turnFile != "" && in.TransitionSource != nil && in.Action != "update") {
		// The active turn can change while the owner looks up a replay.
		turn, turnErr := readAlunaTurn(o.turnFile, in.SpaceID)
		prior, err := o.rpc(ctx, "/write", "memory.note.replay", p)
		if err != nil || prior != nil {
			return prior, err
		}
		if turnErr == model.ErrTaskTurnUnavailable {
			if in.Source != nil {
				return nil, fmt.Errorf("%w: use an exact citation after this owner turn is imported", turnErr)
			}
			return nil, fmt.Errorf("%w\nTell the owner the active turn is unavailable. Keep the selected source.", turnErr)
		}
		if turnErr != nil {
			return nil, turnErr
		}
		p.Decision = &model.TaskDecisionLocation{Conversation: turn.conversationKey(), TurnID: turn.TurnID}
		p.OwnerEventID = turn.OwnerEventID
	}
	return o.rpc(ctx, "/write", "memory.note", p)
}

func turnFileSession(path string) (string, error) {
	session, ok := strings.CutSuffix(filepath.Base(path), ".turn.json")
	if !ok || strings.TrimSpace(session) == "" {
		return "", model.ErrTaskTurnUnavailable
	}
	return session, nil
}

func readAlunaTurn(path, space string) (alunaTurn, error) {
	var turn alunaTurn
	conversation, err := turnFileSession(path)
	if err != nil || readToolRequest(path, &turn) != nil ||
		turn.Format != "aluna-turn/1" || strings.TrimSpace(turn.TurnID) == "" {
		return alunaTurn{}, model.ErrTaskTurnUnavailable
	}
	if turn.ConversationID != conversation || turn.SpaceID != space {
		return alunaTurn{}, fmt.Errorf("%w: turn_mismatch", model.ErrInvalid)
	}
	if strings.TrimSpace(turn.Origin) == "" {
		return alunaTurn{}, fmt.Errorf("%w: turn_origin_missing", model.ErrInvalid)
	}
	switch turn.StartedBy {
	case "owner":
		if strings.TrimSpace(turn.OwnerEventID) == "" {
			return alunaTurn{}, model.ErrTaskTurnUnavailable
		}
	case "harness":
		if turn.OwnerEventID != "" {
			return alunaTurn{}, model.ErrTaskTurnUnavailable
		}
	default:
		return alunaTurn{}, model.ErrTaskTurnUnavailable
	}
	return turn, nil
}
