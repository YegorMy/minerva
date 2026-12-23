package longmemeval

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/YegorMy/minerva"
	"github.com/YegorMy/minerva/experiments/e1/artifact"
	"github.com/YegorMy/minerva/model"
)

// ImportProductStore creates a persistent store from the model-visible sources of one
// case. It preserves the importer's context/event IDs, source bytes, roles and session
// dates; omitted empty turns keep their ordinals. Gold and questions are not inputs.
//
// dataDir must not exist. An import error leaves a partial store for inspection. Resume
// opens the saved store and P2 job; it never re-imports or replaces an existing directory.
func ImportProductStore(ctx context.Context, src SourceNamespace, dataDir string) error {
	if src.Schema != SourcesSchema || src.NamespaceID == "" || len(src.Sessions) == 0 {
		return errors.New("LME product store: missing case sources")
	}
	convs := make([]any, 0, len(src.Sessions))
	for _, session := range src.Sessions {
		tm, err := time.Parse(time.RFC3339, session.Time.Normal)
		if err != nil || session.ID == "" {
			return errors.New("LME product store: invalid session identity or date")
		}
		turns := make([]RawTurn, len(session.Turns))
		for i, t := range session.Turns {
			if t.Ordinal != i {
				return fmt.Errorf("LME product store: turn ordinal %d at position %d", t.Ordinal, i)
			}
			turns[i] = RawTurn{Role: t.Role, Content: t.Content}
		}
		convs = append(convs, chatgptConversation(session.ID, turns, tm.Unix()))
	}
	raw, err := artifact.Marshal(convs)
	if err != nil {
		return err
	}
	snap, err := os.MkdirTemp("", "lme-product-source-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(snap)
	if err = os.WriteFile(filepath.Join(snap, "conversations.json"), raw, 0600); err != nil {
		return err
	}
	// This is an import destination, not an update of a pre-existing owner's store.
	if err = os.Mkdir(dataDir, 0700); err != nil {
		return err
	}
	svc, err := minerva.Open(ctx, dataDir)
	if err != nil {
		return err
	}
	_, err = svc.ImportPath(ctx, model.Auth{Principal: "local-owner", Owner: true, Writable: true}, Provider, Origin, src.NamespaceID, snap)
	if cerr := svc.Close(); err == nil {
		err = cerr
	}
	return err
}
