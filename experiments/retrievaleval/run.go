package eval

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/YegorMy/minerva"
	"github.com/YegorMy/minerva/embed"
	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/rerank"
)

type Options struct {
	// Profile is B0 (default), B1 or B3-contract; no remote provider is invoked.
	Profile      string
	CodeRevision string
	// Observe runs synchronously after each case; it must not mutate the suite.
	Observe func(Result)
}

var owner = model.Auth{Principal: "synthetic-eval", Owner: true, Writable: true}

// Run uses only public APIs and newly created temporary stores. It never accepts
// an existing database path. Load must have validated the suite before this call.
// Contract failures and infrastructure errors remain visible in the report;
// a literal-search miss is a measurement, not a failed contract.
func Run(ctx context.Context, suite *Suite, opts Options) Report {
	profile := opts.Profile
	if profile == "" {
		profile = ProfileB0
	}
	report := newReport(suite, opts.CodeRevision)
	report.setProfile(profile)
	for _, c := range suite.Cases {
		r := Result{CaseID: c.ID, FamilyID: c.Family, Split: c.Split, Kind: c.Kind, Language: c.Language, SourceLanguage: c.SourceLanguage, Category: c.Category,
			Outcome: "passed", Checks: []Check{}, Limitations: []string{}}
		start := time.Now()
		if ctx.Err() != nil {
			r.Outcome, r.ErrorCode = "not_run", "cancelled"
		} else if !ValidProfile(profile) {
			r.Outcome, r.ErrorCode = "error", "unsupported_profile"
		} else if err := runCase(ctx, suite, c, profile, &r); err != nil {
			r.Outcome, r.ErrorCode = "error", err.Error() // internal, fixed stage codes only
			if ctx.Err() != nil {
				r.ErrorCode = "cancelled"
			}
		}
		if r.Outcome == "passed" || r.Outcome == "measured" {
			for _, check := range r.Checks {
				if !check.Pass {
					r.Outcome = "failed"
				}
			}
		}
		r.ElapsedMS = float64(time.Since(start).Microseconds()) / 1000
		report.Cases = append(report.Cases, r)
		if opts.Observe != nil {
			opts.Observe(r)
		}
	}
	return report
}

func (r *Result) check(name string, pass bool) {
	r.Checks = append(r.Checks, Check{Name: name, Pass: pass})
}

type environment struct {
	root, data      string
	service         *minerva.Service
	profile         string
	active          map[model.GenerationKind]string
	embedder        embed.Embedder
	sharedRetrieval bool
	strategy        model.SearchStrategy
	reranker        rerank.Reranker
	searchProfile   *model.SearchProfile
	candidates      []model.SpanRef
}

func newEnvironment(ctx context.Context, profile string) (*environment, error) {
	return newEnvironmentWithEmbedder(ctx, profile, nil)
}

func newEnvironmentWithEmbedder(ctx context.Context, profile string, emb embed.Embedder) (*environment, error) {
	return newEnvironmentWithReranker(ctx, profile, emb, nil, nil)
}

func newEnvironmentWithReranker(ctx context.Context, profile string, emb embed.Embedder, rr rerank.Reranker, sp *model.SearchProfile) (*environment, error) {
	root, err := os.MkdirTemp("", "minerva-eval-")
	if err != nil {
		return nil, errors.New("temp_create")
	}
	e := &environment{root: root, data: filepath.Join(root, "store"), profile: profile, active: map[model.GenerationKind]string{}, embedder: emb, strategy: model.StrategyHybridRRFV1, reranker: rr, searchProfile: sp}
	e.service, err = e.open(ctx, e.data)
	if err != nil {
		_ = os.RemoveAll(root)
		return nil, errors.New("store_open")
	}
	return e, nil
}

func (e *environment) close() error {
	var err error
	if e.service != nil {
		err = e.service.Close()
		e.service = nil
	}
	return errors.Join(err, os.RemoveAll(e.root))
}

func (e *environment) importCorpus(ctx context.Context, c Corpus) error {
	// Every adapter sees the same official filename, independent of corpus ID.
	path := filepath.Join(e.root, "conversations.json")
	if err := os.WriteFile(path, c.Data, 0600); err != nil {
		return errors.New("source_copy")
	}
	receipt, err := e.service.ImportPath(ctx, owner, c.Spec.Provider, c.Spec.Origin, c.Spec.Space, path)
	if err != nil {
		return err
	}
	if receipt.Status != "completed" {
		return errors.New("incomplete_import")
	}
	return nil
}

func lookup(ctx context.Context, s *minerva.Service, c Corpus, key SourceKey) (model.EventRef, error) {
	return s.LookupCurrent(ctx, owner, model.LookupKey{Provider: c.Spec.Provider, Origin: c.Spec.Origin, Space: c.Spec.Space,
		ConversationExternalID: key.Conversation, EventExternalID: key.Event})
}

func runCase(ctx context.Context, suite *Suite, c Case, profile string, r *Result) (err error) {
	e, err := newEnvironment(ctx, profile)
	if err != nil {
		return err
	}
	defer func() {
		if e.close() != nil {
			err = errors.New("temp_cleanup")
		}
	}()
	corpus := suite.Corpora[c.Corpus]
	if err := e.importCorpus(ctx, corpus); err != nil {
		return errors.New("corpus_import")
	}
	if c.Kind == "search" || c.Kind == "lifecycle" || c.Kind == "isolation" {
		if err := e.buildIndexes(ctx, corpus, "local", r); err != nil {
			return err
		}
	}
	switch c.Kind {
	case "search":
		return measureSearch(ctx, e, corpus, c, suite.Manifest.Limit, r)
	case "branch":
		return checkBranch(ctx, e, corpus, c, r)
	case "span":
		return checkSpan(ctx, e, corpus, suite, c, r)
	case "lifecycle":
		return checkLifecycle(ctx, e, corpus, c, suite.Manifest.Limit, r)
	case "isolation":
		return checkIsolation(ctx, e, corpus, suite.Corpora[c.OtherCorpus], c, suite.Manifest.Limit, r)
	default:
		return errors.New("unsupported_case")
	}
}

func measureSearch(ctx context.Context, e *environment, corpus Corpus, c Case, limit int, r *Result) error {
	page, err := search(ctx, e, corpus, c.Query, limit)
	r.Evidence = page.Evidence
	if page.Evidence != nil {
		r.SearchMS = &page.SearchMS
	}
	if err != nil {
		return errors.New("search")
	}
	r.SearchStatus, r.Route, r.Truncated = page.Status, page.Route, page.Truncated
	if page.Evidence != nil {
		r.Evidence = page.Evidence
		if err := checkEvidenceSearch(ctx, e, corpus, c.Query, limit, page, r); err != nil {
			return err
		}
	}
	r.check("reported_route", page.Route != "")
	r.check("reported_status", page.Status != "")
	r.check("item_limit", len(page.Results) <= limit)
	returned := map[model.SourceRef]bool{}
	for _, hit := range page.Results {
		event, err := e.service.OpenSource(ctx, owner, hit.Ref)
		if err != nil {
			return errors.New("search_source_open")
		}
		conv, err := e.service.OpenConversation(ctx, owner, event.ConversationID)
		if err != nil {
			return errors.New("search_conversation_open")
		}
		r.check("exact_search_revision", hit.Ref.Revision > 0 && event.Revision == hit.Ref.Revision)
		r.Returned = append(r.Returned, ReturnedSource{Source: SourceKey{Conversation: conv.ExternalID, Event: event.ExternalID}, Ref: hit.Ref})
		returned[hit.Ref] = true
	}
	if c.NoMatch {
		absence := len(page.Results) == 0 && !page.Truncated && (page.Status == "no_matches_in_searched_scope" || page.Status == "no_matches_in_searched_slice")
		r.Metrics.CorrectAbsence = &absence
	} else {
		hit, complete := false, false
		partial, spanGold := false, false
		for _, set := range c.Supports {
			wholeSet := true
			for _, key := range set {
				// Resolve the expected evidence after retrieval; gold never changes the query.
				ref, err := lookup(ctx, e.service, corpus, key)
				if err != nil {
					return errors.New("gold_source_missing")
				}
				present := returned[model.SourceRef{EventID: ref.EventID, Revision: ref.Revision}]
				if key.Span != nil {
					covered, partly, err := exactSupportCovered(ctx, e, ref, key.Span, page)
					spanGold = true
					partial = partial || partly
					if err != nil {
						return err
					}
					present = present && covered
				}
				hit = hit || present
				wholeSet = wholeSet && present
			}
			complete = complete || wholeSet
		}
		r.Metrics.Hit, r.Metrics.CompleteSupport = &hit, &complete
		if spanGold {
			r.Metrics.PartialSupport = &partial
		}
	}
	r.Outcome = "measured"
	if e.profile == ProfileB3Contract {
		r.Metrics = Metrics{}
		r.Outcome = "passed"
		r.Limitations = append(r.Limitations, "Fake embeddings: retrieval quality, including absence, is not measured.")
	}
	return nil
}

func checkBranch(ctx context.Context, e *environment, corpus Corpus, c Case, r *Result) error {
	refs := map[string]model.EventRef{}
	events := map[string]model.Event{}
	conversationID := ""
	for _, expected := range c.Branch.Events {
		ref, err := lookup(ctx, e.service, corpus, SourceKey{Conversation: c.Branch.Conversation, Event: expected.Event})
		if err != nil {
			return errors.New("branch_lookup")
		}
		event, err := e.service.OpenSource(ctx, owner, model.SourceRef{EventID: ref.EventID, Revision: ref.Revision})
		if err != nil {
			return errors.New("branch_open")
		}
		if conversationID == "" {
			conversationID = event.ConversationID
		}
		r.check("same_conversation_"+expected.Event, event.ConversationID == conversationID)
		refs[expected.Event], events[expected.Event] = ref, event
	}
	for _, expected := range c.Branch.Events {
		want := ""
		if expected.Parent != "" {
			want = refs[expected.Parent].EventID
		}
		r.check("parent_"+expected.Event, events[expected.Event].ParentID == want)
	}
	conv, err := e.service.OpenConversation(ctx, owner, conversationID)
	if err != nil {
		return errors.New("branch_conversation")
	}
	wantLeaf := ""
	if c.Branch.ActiveLeaf != "" {
		wantLeaf = refs[c.Branch.ActiveLeaf].EventID
	}
	r.check("active_leaf", conv.ActiveLeafEventID == wantLeaf)
	contextRef, err := e.service.ContextForConversation(ctx, owner, conversationID)
	if err != nil {
		return errors.New("branch_context")
	}
	root, err := e.service.RootContext(ctx, owner)
	if err != nil {
		return errors.New("root_context")
	}
	r.check("conversation_context", contextRef.ID != "" && contextRef.Kind == model.ContextConversation)
	r.check("root_context", root.ID != "" && root.Kind == model.ContextRoot && root.ID != contextRef.ID)
	return nil
}

func exactSpan(ctx context.Context, e *environment, corpus Corpus, gold *Quote) (model.SpanRef, error) {
	ref, err := e.service.LookupOccurrence(ctx, owner, model.OccurrenceSelector{ArtifactSHA256: corpus.Spec.SHA256, Locator: gold.Source.Locator})
	if err != nil {
		return model.SpanRef{}, errors.New("occurrence_lookup")
	}
	current, err := lookup(ctx, e.service, corpus, gold.Source)
	if err != nil || ref.EventID != current.EventID || ref.Revision <= 0 {
		return model.SpanRef{}, errors.New("occurrence_identity")
	}
	// Bounds and quote come from independently authored gold, never Extract.
	return model.SpanRef{EventID: ref.EventID, Revision: ref.Revision, PartIndex: gold.Part, Start: gold.Start, End: gold.End}, nil
}

func checkSpan(ctx context.Context, e *environment, corpus Corpus, suite *Suite, c Case, r *Result) error {
	ref, err := exactSpan(ctx, e, corpus, c.Quote)
	if err != nil {
		return err
	}
	quote, err := e.service.OpenSpan(ctx, owner, ref)
	if err != nil {
		return errors.New("span_open")
	}
	r.check("exact_quote_bytes", quote.Text == c.Quote.Text && quote.Ref == ref)
	r.check("quote_metadata", quote.Role == "user" && quote.ConversationID != "" && quote.ContextID != "" && quote.OccurredAt != nil)
	for _, bad := range []struct {
		name string
		ref  model.SpanRef
	}{
		{"reject_empty", model.SpanRef{EventID: ref.EventID, Revision: ref.Revision, PartIndex: ref.PartIndex, Start: ref.Start, End: ref.Start}},
		{"reject_current_revision_alias", model.SpanRef{EventID: ref.EventID, PartIndex: ref.PartIndex, Start: ref.Start, End: ref.End}},
	} {
		_, err := e.service.OpenSpan(ctx, owner, bad.ref)
		r.check(bad.name, errors.Is(err, model.ErrInvalid))
	}
	if c.RevisedCorpus != "" {
		if err := e.importCorpus(ctx, suite.Corpora[c.RevisedCorpus]); err != nil {
			return errors.New("revision_import")
		}
		if err := e.service.Close(); err != nil {
			return errors.New("store_close")
		}
		e.service = nil
		e.service, err = e.open(ctx, e.data)
		if err != nil {
			return errors.New("store_reopen")
		}
		current, err := lookup(ctx, e.service, corpus, c.Quote.Source)
		if err != nil {
			return errors.New("revised_lookup")
		}
		r.check("current_advanced", current.EventID == ref.EventID && current.Revision > ref.Revision)
		again, err := exactSpan(ctx, e, corpus, c.Quote)
		if err != nil {
			return err
		}
		r.check("occurrence_stays_exact", again == ref)
		old, err := e.service.OpenSpan(ctx, owner, ref)
		if err != nil {
			return errors.New("old_span_open")
		}
		r.check("old_quote_unchanged", old.Text == c.Quote.Text)
	}
	return nil
}

func checkLifecycle(ctx context.Context, e *environment, corpus Corpus, c Case, limit int, r *Result) error {
	ref, err := exactSpan(ctx, e, corpus, c.Quote)
	if err != nil {
		return err
	}
	event, err := e.service.OpenSource(ctx, owner, model.SourceRef{EventID: ref.EventID, Revision: ref.Revision})
	if err != nil {
		return errors.New("lifecycle_source")
	}
	quote, err := e.service.OpenSpan(ctx, owner, ref)
	if err != nil {
		return errors.New("lifecycle_span")
	}
	r.check("quote_precondition", quote.Text == c.Quote.Text)
	before, err := search(ctx, e, corpus, c.Query, limit)
	if err != nil {
		return errors.New("search_before_delete")
	}
	found := false
	for _, hit := range before.Results {
		if hit.Ref.EventID == ref.EventID && hit.Ref.Revision == ref.Revision {
			found = true
		}
	}
	r.check("search_precondition", found)
	backup := filepath.Join(e.root, "backup")
	if err := e.service.Backup(ctx, owner, backup); err != nil {
		return errors.New("backup")
	}
	if _, err := e.service.DeleteArtifact(ctx, owner, event.ArtifactID); err != nil {
		return errors.New("delete")
	}
	checkDeleted := func(label string) error {
		_, err := e.service.OpenSpan(ctx, owner, ref)
		r.check(label+"_span_deleted", errors.Is(err, model.ErrDeleted))
		_, err = e.service.OpenSource(ctx, owner, model.SourceRef{EventID: ref.EventID, Revision: ref.Revision})
		r.check(label+"_source_deleted", errors.Is(err, model.ErrDeleted))
		_, err = e.service.LookupOccurrence(ctx, owner, model.OccurrenceSelector{ArtifactSHA256: corpus.Spec.SHA256, Locator: c.Quote.Source.Locator})
		r.check(label+"_occurrence_deleted", errors.Is(err, model.ErrDeleted))
		page, err := search(ctx, e, corpus, c.Query, limit)
		if err != nil {
			return errors.New("search_after_delete")
		}
		r.check(label+"_search_empty", len(page.Results) == 0 && !page.Truncated)
		return nil
	}
	if err := checkDeleted("immediate"); err != nil {
		return err
	}
	if err := e.service.RebuildIndex(ctx, owner); err != nil {
		return errors.New("rebuild")
	}
	if err := e.buildIndexes(ctx, corpus, "local-after-delete", r); err != nil {
		return err
	}
	if err := checkDeleted("rebuild"); err != nil {
		return err
	}
	r.check("reimport_denied", errors.Is(e.importCorpus(ctx, corpus), model.ErrDeleted))
	if err := e.service.Close(); err != nil {
		return errors.New("store_close")
	}
	e.service = nil
	e.service, err = e.open(ctx, e.data)
	if err != nil {
		return errors.New("store_reopen")
	}
	if err := checkDeleted("reopen"); err != nil {
		return err
	}
	restored := filepath.Join(e.root, "restored")
	if err := minerva.Restore(ctx, backup, restored, filepath.Join(e.data, "deletions.jsonl")); err != nil {
		return errors.New("restore")
	}
	if err := e.service.Close(); err != nil {
		return errors.New("store_close")
	}
	e.service = nil
	e.service, err = e.open(ctx, restored)
	if err != nil {
		return errors.New("restored_open")
	}
	return checkDeleted("restore")
}

func checkIsolation(ctx context.Context, e *environment, corpus, other Corpus, c Case, limit int, r *Result) (err error) {
	b, err := newEnvironment(ctx, e.profile)
	if err != nil {
		return err
	}
	defer func() {
		if b.close() != nil {
			err = errors.New("temp_cleanup")
		}
	}()
	if err := b.importCorpus(ctx, other); err != nil {
		return errors.New("other_import")
	}
	if err := b.buildIndexes(ctx, other, "foreign", r); err != nil {
		return err
	}
	// Deliberately identical provider identities exercise instance separation;
	// IDs need not differ across stores. Neither a global cache nor a search in B
	// may make B's content visible in A.
	var sameIdentity model.SourceRef
	var foreignArtifact string
	for round := 0; round < 2; round++ {
		foreign, err := search(ctx, b, other, c.Query, limit)
		if err != nil {
			return errors.New("other_search")
		}
		local, err := search(ctx, e, corpus, c.Query, limit)
		if err != nil {
			return errors.New("local_search")
		}
		// KNN may return unrelated local candidates. Absence applies only to
		// literal/lexical routes; every vector span was checked by search.
		foreign.Results = literalResults(foreign)
		local.Results = literalResults(local)
		r.check(fmt.Sprintf("round_%d_other_contains", round), len(foreign.Results) > 0)
		r.check(fmt.Sprintf("round_%d_local_absent", round), len(local.Results) == 0 && !local.Truncated)
		for _, hit := range foreign.Results {
			foreignEvent, err := b.service.OpenSource(ctx, owner, hit.Ref)
			if err != nil {
				return errors.New("other_open")
			}
			localEvent, err := e.service.OpenSource(ctx, owner, hit.Ref)
			if err != nil {
				return errors.New("local_open_same_identity")
			}
			r.check(fmt.Sprintf("round_%d_content_is_instance_local", round), len(foreignEvent.Parts) > 0 && len(localEvent.Parts) > 0 && foreignEvent.Parts[0].Text != localEvent.Parts[0].Text)
			sameIdentity, foreignArtifact = hit.Ref, foreignEvent.ArtifactID
		}
	}
	if foreignArtifact != "" {
		if _, err := b.service.DeleteArtifact(ctx, owner, foreignArtifact); err != nil {
			return errors.New("other_delete")
		}
		_, foreignErr := b.service.OpenSource(ctx, owner, sameIdentity)
		_, localErr := e.service.OpenSource(ctx, owner, sameIdentity)
		r.check("deletion_is_instance_local", errors.Is(foreignErr, model.ErrDeleted) && localErr == nil)
	}
	return nil
}
