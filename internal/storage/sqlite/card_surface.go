package sqlite

import (
	"context"
	"math"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/YegorMy/minerva/model"
	"github.com/YegorMy/minerva/policy"
)

func cardDecay(at, now int64, half float64) float64 {
	if at == unknownCardTime {
		return 0
	}
	if now <= at {
		return 1
	}
	return math.Exp2(-float64(now-at) / (86400 * half))
}

type cardStrength struct{ explicit, mentions, reads float64 }

func (s cardStrength) weights() (float64, float64) {
	b := 2*s.explicit + s.mentions
	u := min(s.mentions, .25*b*(-math.Expm1(-math.Ln2*s.reads)))
	return b, b + u
}

type surfaceRun struct {
	s                           *Store
	g                           *cardGraph
	ctx                         context.Context
	auth                        model.Auth
	now                         int64
	cardOK, sourceOK, contextOK map[string]bool
	visible                     map[string]*graphCard
	matches                     map[string][]graphAlias
	groupMembers                map[string]map[string]bool
	names                       map[string]float64
	people                      map[string]bool // unambiguously named people
	areas                       map[string]bool // allowed context IDs
	exclude                     map[string]bool
	admitted                    map[cardPath]bool // person -> event paths with both links
	strength                    map[cardPath]cardStrength
	explicitEvents              map[cardPath]map[string]bool
	result                      map[string]model.SurfaceCard
}

func (x *surfaceRun) allowed(op policy.Operation, id string, cache map[string]bool) bool {
	if x.s.gate == nil {
		return true
	}
	if ok, seen := cache[id]; seen {
		return ok
	}
	ok := x.s.authorize(x.ctx, x.auth, x.g.space, op, id) == nil
	cache[id] = ok
	return ok
}
func (x *surfaceRun) source(e graphEvent) bool {
	return x.allowed(policy.SourceRead, e.conv, x.sourceOK) && x.allowed(policy.SourceRead, e.id, x.sourceOK)
}
func (x *surfaceRun) basis(id string) (graphBasis, bool) {
	e, ok := x.g.evidence[id]
	return e, ok && x.source(e.graphEvent)
}
func (x *surfaceRun) cited(ids []string) bool {
	for _, id := range ids {
		if _, ok := x.basis(id); ok {
			return true
		}
	}
	return false
}
func (x *surfaceRun) contextVisible(id string) bool {
	return x.g.contextLabels[id] != "" && x.allowed(policy.MemoryHistory, id, x.contextOK)
}
func (x *surfaceRun) named(key string) []graphAlias {
	if a, ok := x.matches[key]; ok {
		return a
	}
	// Exact spellings take precedence on this span, then collapse multiple aliases of one card.
	byID := map[string]graphAlias{}
	exact := false
	for _, a := range x.g.aliases[key] {
		if x.visible[a.id] == nil || exact && !a.exact {
			continue
		}
		if a.exact && !exact {
			clear(byID)
			exact = true
		}
		if old, ok := byID[a.id]; !ok || a.base < old.base {
			byID[a.id] = a
		}
	}
	var out []graphAlias
	for _, a := range byID {
		out = append(out, a)
	}
	x.matches[key] = out
	return out
}
func (x *surfaceRun) mentions(k string, g *mentionGroup) map[string]bool {
	if m := x.groupMembers[k]; m != nil {
		return m
	}
	m := map[string]bool{}
	for _, w := range g.words {
		a := x.named(w)
		if len(a) == 1 {
			m[a[0].id] = true
		}
	}
	x.groupMembers[k] = m
	return m
}
func (x *surfaceRun) groupMass(g *mentionGroup) float64 {
	sum := 0.
	if x.s.gate != nil {
		for _, e := range g.events {
			if x.source(e) {
				sum += cardDecay(e.at, x.now, 60)
			}
		}
		return sum
	}
	for _, b := range g.buckets {
		switch {
		case b.day == unknownCardTime:
		case b.day < x.g.day:
			sum += b.mass * cardDecay(b.day, x.now, 60)
		case b.day > x.g.day:
			sum += float64(b.count)
		default:
			for _, at := range g.today {
				sum += cardDecay(at, x.now, 60)
			}
		}
	}
	return sum
}
func (x *surfaceRun) p(kind, from, to string) cardPath { return cardPath{x.g.space, kind, from, to} }
func (x *surfaceRun) uses(p cardPath) float64 {
	if x.s.gate == nil {
		v := 0.
		for _, u := range x.g.uses[p] {
			v += cardDecay(u.at, x.now, 60)
		}
		return v
	}
	first := map[string]graphUse{}
	for _, u := range x.g.uses[p] {
		if !x.source(graphEvent{id: u.show, conv: u.conversation}) || !x.source(graphEvent{id: u.read, conv: u.conversation}) {
			continue
		}
		if old, ok := first[u.conversation]; !ok || u.before(old) {
			first[u.conversation] = u
		}
	}
	v := 0.
	for _, u := range first {
		v += cardDecay(u.at, x.now, 60)
	}
	return v
}
func (x *surfaceRun) indexMentions() {
	for key, g := range x.g.groups {
		members := x.mentions(key, g)
		mass := x.groupMass(g)
		for id := range members {
			x.names[id] += mass
			if !x.people[id] {
				continue
			}
			for other := range members {
				p := x.p("link", id, other)
				if !x.admitted[p] {
					continue
				}
				v := x.strength[p]
				v.mentions += mass
				x.strength[p] = v
			}
		}
	}
}
func (x *surfaceRun) explicit(p cardPath, e graphBasis) {
	seen := x.explicitEvents[p]
	if seen == nil {
		seen = map[string]bool{}
		x.explicitEvents[p] = seen
	}
	if seen[e.id] {
		return
	}
	seen[e.id] = true
	v := x.strength[p]
	v.explicit += cardDecay(e.at, x.now, 180)
	// The human source of an explicit claim counts once even if the same
	// message was independently matched by the mention index.
	members := x.groupMembers[x.g.sourceWords[e.id]]
	if e.human && !(members[p.From] && members[p.To]) {
		v.mentions += cardDecay(e.at, x.now, 60)
	}
	x.strength[p] = v
}

// attestation is one readable human basis of a participant link.
type attestation struct {
	person, event string
	e             graphBasis
}

// indexLinks admits a path from a named person to an event only when both a
// participant link (stored on either card) and a context link into an allowed
// area have a readable basis. Only admitted paths gain weight; the caller
// counts the returned bases after mention groups are known.
func (x *surfaceRun) indexLinks() []attestation {
	var participants []attestation
	inArea := map[string]bool{}
	for id, c := range x.visible {
		for _, l := range c.body.Links {
			switch {
			case l.Kind == "context" && c.Kind == "event":
				if dst := x.g.contextIDs[l.TargetID]; x.areas[dst] && x.contextVisible(dst) && x.cited(l.Sources) {
					inArea[id] = true
				}
			case l.Kind == "participant":
				dst := x.g.canonical(l.TargetID)
				if x.visible[dst] == nil {
					continue
				}
				person, event := id, dst
				if c.Kind == "event" {
					person, event = dst, id
				}
				if !x.people[person] || x.visible[event].Kind != "event" || x.exclude[event] {
					continue
				}
				for _, b := range l.Sources {
					if e, ok := x.basis(b); ok {
						participants = append(participants, attestation{person, event, e})
					}
				}
			}
		}
	}
	var admitted []attestation
	for _, a := range participants {
		if inArea[a.event] {
			x.admitted[x.p("link", a.person, a.event)] = true
			admitted = append(admitted, a)
		}
	}
	return admitted
}
func (x *surfaceRun) consider(id string, weight float64, why model.SurfaceReason) {
	if x.exclude[id] {
		return
	}
	if old, ok := x.result[id]; ok && (old.Weight > weight || old.Weight == weight && old.Why.Path <= why.Path) {
		return
	}
	c := x.visible[id]
	x.result[id] = model.SurfaceCard{ID: id, Revision: c.Revision, Title: c.Title, Kind: c.Kind, Date: c.body.Date, EventStatus: c.body.EventStatus, Weight: weight, Why: why}
}
func (x *surfaceRun) candidates(r model.SurfaceCardsRequest) {
	type found struct {
		a    graphAlias
		form string
		amb  bool
	}
	var direct []found
	for id, c := range x.g.cards {
		if x.allowed(policy.MemoryHistory, id, x.cardOK) && x.cited(c.body.Sources) {
			x.visible[id] = c
		}
	}
	for _, id := range r.Exclude {
		if !x.allowed(policy.MemoryHistory, id, x.cardOK) {
			continue
		}
		if id = x.g.canonical(id); x.visible[id] != nil {
			x.exclude[id] = true
		}
	}
	for _, id := range r.ContextIDs {
		canonical := x.g.contextIDs[id]
		if canonical != "" && x.allowed(policy.MemoryHistory, id, x.contextOK) && x.contextVisible(canonical) {
			x.areas[canonical] = true
		}
	}
	var legacy string
	for _, id := range x.g.contextNames[model.NormalizeContextName(r.Context)] {
		if !x.contextVisible(id) {
			continue
		}
		if legacy != "" {
			legacy = ""
			break
		}
		legacy = id
	}
	if legacy != "" {
		x.areas[legacy] = true
	}
	x.g.lex.match(r.Text, func(k, form string) {
		choices := x.named(k)
		for _, a := range choices {
			direct = append(direct, found{a, form, len(choices) > 1})
			if len(choices) == 1 && x.visible[a.id].Kind == "person" {
				x.people[a.id] = true
			}
		}
	})
	if len(direct) == 0 {
		return
	}
	admitted := x.indexLinks()
	x.indexMentions()
	// Explicit bases run last: the mention groups they check must already be filled.
	for _, a := range admitted {
		x.explicit(x.p("link", a.person, a.event), a.e)
	}
	for _, d := range direct {
		a := d.a
		p := aliasCardPath(x.g.space, a.base, a.id)
		v := cardStrength{mentions: x.names[a.id], reads: x.uses(p)}
		seen := map[string]bool{}
		for _, b := range x.visible[a.id].body.Sources {
			if e, ok := x.basis(b); ok && !seen[e.id] {
				seen[e.id] = true
				v.explicit += cardDecay(e.at, x.now, 180)
			}
		}
		_, w := v.weights()
		base := .91
		if a.exact {
			base = .96
		}
		x.consider(a.id, base+.03*w/(1+w), model.SurfaceReason{Kind: "alias", Path: p.id(), Form: d.form, Ambiguous: d.amb})
	}
	type neighbor struct {
		p cardPath
		b float64
	}
	bySeed := map[string][]neighbor{}
	for p, v := range x.strength {
		b, _ := v.weights()
		if .8*b/(1+b) >= .15 {
			bySeed[p.From] = append(bySeed[p.From], neighbor{p, b})
		}
	}
	for _, batch := range bySeed {
		sort.Slice(batch, func(i, j int) bool {
			if batch[i].b == batch[j].b {
				return batch[i].p.To < batch[j].p.To
			}
			return batch[i].b > batch[j].b
		})
		for _, n := range batch[:min(32, len(batch))] {
			p := n.p
			v := x.strength[p]
			v.reads = x.uses(p)
			_, w := v.weights()
			x.consider(p.To, .8*w/(1+w), model.SurfaceReason{Kind: "link", Path: p.id(), Via: p.From, ViaTitle: x.visible[p.From].Title})
		}
	}
}
func (x *surfaceRun) state(id string) string {
	var state string
	for _, l := range x.visible[id].body.Lines {
		if x.cited(l.Sources) {
			state = l.Text
			break
		}
	}
	return state
}
func (x *surfaceRun) headers(r model.SurfaceCardsRequest) model.SurfaceCardsResult {
	out := model.SurfaceCardsResult{Cards: []model.SurfaceCard{}}
	x.candidates(r)
	ranked := make([]model.SurfaceCard, 0, len(x.result))
	for _, c := range x.result {
		ranked = append(ranked, c)
	}
	slices.SortFunc(ranked, func(a, b model.SurfaceCard) int {
		if a.Weight > b.Weight {
			return -1
		}
		if a.Weight < b.Weight {
			return 1
		}
		return strings.Compare(a.ID, b.ID)
	})
	n, remaining := r.MaxItems, r.MaxBytes
	if n == 0 {
		n = 3
	}
	if remaining == 0 {
		remaining = 1200
	}
	for _, c := range ranked {
		c.State = x.state(c.ID)
		available := remaining - len(c.Title)
		if len(c.State) > available {
			if len(out.Cards) > 0 {
				continue
			}
			end := max(available, 0)
			for end > 0 && !utf8.RuneStart(c.State[end]) {
				end--
			}
			c.State = c.State[:end]
		}
		out.Cards = append(out.Cards, c)
		remaining -= len(c.Title) + len(c.State)
		if len(out.Cards) == n {
			break
		}
	}
	return out
}
func (s *Store) SurfaceCards(ctx context.Context, a model.Auth, r model.SurfaceCardsRequest) (model.SurfaceCardsResult, error) {
	var out model.SurfaceCardsResult
	if err := r.Validate(); err != nil {
		return out, err
	}
	if err := s.authorize(ctx, a, r.SpaceID, policy.MemoryHistory, ""); err != nil {
		return out, err
	}
	err := s.readerSnapshot(ctx, func(q querier) error {
		now := time.Now()
		g, err := s.surfaceGraph(ctx, q, r.SpaceID, now)
		if err != nil {
			return err
		}
		x := surfaceRun{s: s, g: g, ctx: ctx, auth: a, now: now.Unix(), sourceOK: map[string]bool{}, cardOK: map[string]bool{}, contextOK: map[string]bool{}, visible: map[string]*graphCard{}, matches: map[string][]graphAlias{}, groupMembers: map[string]map[string]bool{}, names: map[string]float64{}, people: map[string]bool{}, areas: map[string]bool{}, exclude: map[string]bool{}, admitted: map[cardPath]bool{}, strength: map[cardPath]cardStrength{}, explicitEvents: map[cardPath]map[string]bool{}, result: map[string]model.SurfaceCard{}}
		out = x.headers(r)
		return ctx.Err()
	})
	return out, err
}
func (s *ReadStore) SurfaceCards(ctx context.Context, a model.Auth, r model.SurfaceCardsRequest) (model.SurfaceCardsResult, error) {
	return s.st.SurfaceCards(ctx, a, r)
}
