package ownergists

import (
	"context"
	"database/sql"
	"path/filepath"

	"aluna/minerva"
	"aluna/minerva/model"
)

type diagnosis struct {
	Planned, Recorded, MissingPayload, Resolvable, NativeSpanChecks int
	Codes                                                           map[string]int
}

// diagnose revalidates saved replies with the current resolver, without changing
// the pinned plan, canonical store, journal, allocation or provider state.
func (p plan) diagnose(ctx context.Context, runDir string) (diagnosis, error) {
	rep := diagnosis{Planned: len(p.Groups), Codes: map[string]int{}}
	svc, err := minerva.OpenReadOnly(ctx, p.Data)
	if err != nil {
		return rep, err
	}
	defer svc.Close()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(runDir, "run.db")+"?mode=ro")
	if err != nil {
		return rep, err
	}
	defer db.Close()
	rows, err := db.QueryContext(ctx, `SELECT a.task_id,a.output_json FROM attempt a JOIN task t ON t.task_id=a.task_id WHERE t.budget_scope=?`, p.scope())
	if err != nil {
		return rep, err
	}
	defer rows.Close()
	groups := map[string]group{}
	for _, g := range p.Groups {
		groups[g.ID] = g
	}
	for rows.Next() {
		var id, payload string
		if err = rows.Scan(&id, &payload); err != nil {
			return rep, err
		}
		rep.Recorded++
		if payload == "" {
			rep.MissingPayload++
			continue
		}
		g, ok := groups[id]
		if !ok {
			return rep, model.ErrConflict
		}
		g.Resolver = quoteResolverVersion
		w, e := g.write([]byte(payload))
		if e != nil {
			rep.Codes[supportCode(e)]++
			continue
		}
		for _, ev := range w.Evidence {
			if ev.Span == nil {
				return rep, model.ErrInvalid
			}
			if _, e = svc.OpenSpan(ctx, auth, *ev.Span); e != nil {
				return rep, e
			}
			rep.NativeSpanChecks++
		}
		rep.Resolvable++
	}
	return rep, rows.Err()
}
