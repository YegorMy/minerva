# Memory structure: heap, cards, sleep (navigation experiments C1–C10)

Status: research notes, 2026-11-16. Nothing here is in Minerva's product code yet except the
`evidence open` date fix (trunk afa0670). This file keeps the ideas and the measured results in
one tracked place. The day-by-day log, with the owner's exact words, is
`.hive-workspace/notes/PLAN-minerva-navigation-20261115.md`. That file is not tracked. The
experiment scripts are in `.hive-workspace/navigation/c1/` (`c1_clusters.py` … `c10_categories.py`),
and private outputs are in the same folder (`*.private.*`).

**Product decision, 2026-11-19.** The owner retired automatic card generation for L1–L4.
In the retrieval experiment, the agent opened a marked source message in 41 of 80 attempts
with grouped search and in 5 of 80 with static L3/L4 cards. The search design keeps
distinctive terms and links to matching messages. The experiment covered agent retrieval.
Whether descriptions help a person browse the graph remains an open question.

**Search, 2026-11-19.** These results come from the same 40 questions (29 from the owner, 11 rare topics), on the live store. Stand: `.hive-workspace/navigation/cards-vs-search/`, runs 02–04.
- **The heap does not help search.** A flat list of the same hybrid ranking opened a marked source in 50 of 80 attempts. The grouped descent opened one in 42 of 80. The heap stays for sleep, gestalts and insights.
- **All semantic search goes through the local reranker** (bge-reranker-v2-m3). The pool is 20 dense plus 20 lexical candidates. Gold reached the top 6 in 23 of 40 questions with the reranker and in 19 without it. A pool of 50+50 added nothing and doubled latency (2.1 s against 4.2 s median). FTS5 and source search stay without the reranker. Trunk 9bfa222.
- **Showing the conversation around the top hits does not help.** At equal characters, ±1 to ±5 neighbours found gold in 26 of 40 questions. Simply showing more results found it in 27 to 29. Neighbours alone never found a gold message that the control missed.
- **Splitting the question into 3 sub-queries (Haiku) is at noise level.** It found gold in 29 of 40 questions, against 27 for the original search showing the same number of messages (sign test p = 0.69). Owner questions lean its way: 19 against 16, and the gold entered the candidate pool for 3 more questions. At an equal 6 messages there is no gain (22 against 23). Confirming this needs more composite questions under the same rule.
- In 9 of 40 questions the gold is in no pool at all.

Corpus: the owner's big-memory clone `store-big-v13.noindex` holds ChatGPT, Claude Code, Codex
and `.hive-workspace` documents up to 12–13.11. Message points: 176,489 (hivedocs 85.8k,
codex 58.3k, claude 29.6k, chatgpt 2.8k). Vectors are local bge-m3 (1024 dims).

## 1. Principles (owner decisions)

1. **Answers come from raw messages.** Facts and retellings hurt answers, both as text and as
   search keys (verdict 16.11). The best system so far is search over raw messages plus an agent
   with about 20 tool calls.
2. **Structure emerges from Minerva by meaning, not from folders or our scripts.** Metadata such
   as repo, cwd and document path is used only as an exam, never as structure.
3. **Categorization is the agent's own model.** A Minerva user's agent gets no categories out of
   the box. It builds them and rebuilds them when new input arrives.
4. **Sleep and daydream read only raw data, never LLM-generated content.** Otherwise "after three
   runs it is five-times-digested". The original card experiment used descriptions drawn from
   raw messages as navigation aids.
5. **Higher heap nodes get bigger, more diverse samples, but bounded.** Sleep descends top-down
   and reads all raw messages only at the leaves. Context stays constant per step and depth is
   logarithmic.
6. **Dates are true.** When there is no instant, an honest bound is shown ("~day",
   "not after <date>"). Raw data without dates is useless for sleep.
7. **Experiment hygiene.**
   - LLM input is the original visible text, never `index_documents.lexical_text`.
   - Look at 5–10 cases before trusting a judge.
   - Luna runs at reasoning effort xhigh.
   - Small paid runs are synchronous and parallel, not Batch.

## 2. The heap

Message vectors are centred per provider, with the top-10 principal components removed ("V2"),
then a kNN graph with k=15. Leiden finds L1 at about 10k clusters. The graph is then contracted
(edge weight = kNN edges between clusters) and Leiden runs again at each level.
Go C8 breaks ties at the k-th neighbor in favor of the smaller row index (owner decision B, 2026-11-19). The historical Python result depended on NumPy introselect.

| level | nodes | median size | project purity* |
|---|---|---|---|
| L1 | 9,727 | 17 | 0.881 |
| L2 | 2,842 | 49 | 0.842 |
| L3 | 324 | 463 | 0.776 |
| L4 | 31 | 892 | 0.696 |

\*Project means the top folder of the session cwd or of the document path. It is exam only.

A full build takes 6 minutes, peaks at 5.1 GB and is local and free.

**A project is not one node at any level.** Covering 80% of a project's messages takes:

| project | L3 nodes | L4 nodes |
|---|---|---|
| project A | 80 | 7 |
| hive-workspace | 84 | 6 |
| aluna | 35 | 4 |
| project B | 33 | 4 |

The heap cuts by kind of work (CI, review, deploy, planning), not by project. So project
categories are a separate layer that the agent builds over L3 cards (C10).

## 3. Cards (node labels)

- **What a card is.** Name and description from Luna xhigh, written over a raw sample of the node.
  Sample sizes: L1 8, L2 25, L3 60. The sample is temperature-drawn over cosine to the node
  centroid, takes at most 2 messages per conversation and at least 1 per child.
- **Faithfulness.** 95% of claims are supported and 0.6% contradicted (C7).
- **Stability (C8).** Two random samples of the same node give similar cards: TF-IDF cosine
  0.38–0.48, against 0.07–0.09 for random other nodes. A card describes the node, not the sample.
  Disagreement between two samples can flag a mixed node.
- **The owner could not tell the A/B/C sample variants apart.** One sample is enough.
- **The owner's "parent/child collapse" worry depends on the data.** On documents it was not
  observed (C8 M1 0.52 < 0.60). On repetitive agent sessions it is real: with centroid sampling,
  parent and child cards are more alike, and random draws reduce that (C8b M1 0.669). So keep
  temperature sampling.
- **A design to avoid.** C6 built L2 cards from L1 card texts, which is LLM over LLM.
- **The judges were weak.**
  - The intruder test reached 0.78 against another parent.
  - The link test reached 0.763.
  - Some "false" cross-parent links are real.
  - These tests are health metrics, not gates.

## 4. Sleep and prospective memory

- **An item is a pointer record, not a retelling.** It holds what to do; the actor (owner /
  agent / external / none); the trigger; the status; and an evidence chain
  (opened → progressed → closed), each link a verbatim quote with a date and an event ref.
  Status follows the newest evidence.
- **Progress lives outside the item's subtree.** In C9, 30 of 43 evidence messages (70%) were in
  a different L3 branch, and only 2 were in the same leaf. So closure is searched over the whole
  store after the item's date, with Minerva search. The heap only supplies the candidates.
- **These links come from real work, not from text similarity.** Closes, continues and
  supersedes make the heap multi-parent: the "куча" with typed relations.
- **Sleep is the skeptical auditor of the fast, optimistic day.**
  - When an item was closed during the day, sleep looks for closing evidence and checks that
    nothing later contradicts it. If the evidence holds, the item is reinforced and nothing is
    rewritten.
  - When an item was claimed done without evidence, or the evidence was contradicted, sleep
    reopens it with a quote.
  - When an item has been open for weeks with no activity, sleep asks whether it was abandoned.
- **C9 measurements on 68 leaf-level "open" items.**
  - Verdicts: closed 10, superseded 3, still open 30 (actor: owner 14, agent 13, external 2),
    unknown 25.
  - Quotes: 42 of 43 were verbatim.
  - A single-leaf sleep marks about one open item in five wrongly.

## 5. Experiment log

| exp | question | result | cost |
|---|---|---|---|
| C1–C3 | Do window/document clusters follow projects and features? | ~300 clusters: repo purity 0.71 → 0.79 with V2, feature 0.42 → 0.50 | free |
| C4 / C4b | Does a per-chunk LLM facet beat vectors? | FAIL: loses specifics, clusters only at project level | $0.30 / $0.35 |
| C5 | Do message-level clusters, and clusters of clusters, help? | H1 FAIL (300 clusters, feature 0.37), H2 FAIL (L2 ≈ L1); about 17 messages per leaf is fine (feature 0.69) | free |
| C6 / C6b | Do LLM cards identify their group? | intruder 0.78 against another parent, 0.51 against a sibling; C6 fed lexical_text (defect), C6b reran on original text | $0.18 / $0.42 |
| C7 | Are cards faithful, and are links right? | faithfulness PASS (95%), links 0.763 | $0.42 |
| C8 | Heap of 4 levels, 3 sample variants, top-down sleep | stability strong; A/B/C indistinguishable; quotes 93% verbatim, rest lightly stitched | $0.42 |
| C9 | Audit sleep's "open" items against later raw messages | 13/68 flipped; 70% of evidence in other branches; found the evidence-open date defect | $0.06 |
| C8b | C8 on Hive session nodes (L3:4, 51, 69) | owner's collapse theory **supported** on sessions: parent–child similarity 0.669 share lower with random draws (A 0.259 vs B 0.188); not on documents (C8) | $0.28 |
| C9b | C9 on C8b's 30 open items | closed 1, superseded 2, still open 23 (agent 11, owner 7, external 5), unknown 4; quotes 26/26 verbatim; evidence mostly in other L3 | $0.03 |
| C10 | Agent-built categories over all 324 L3 cards (L5, agent layer) | 19 categories, 86 L3 nodes in 2+; project purity 0.628 < L4 0.696; FAIL as *project* categories — the agent grouped by kind of work; prompts said "work history", so personal topics had no chance (ChatGPT = 1.6% of points, squeezed into 3 L3 nodes). Owner: "the categories look meaningful but make no sense as L5" | $0.25 |
| C10b | Same, neutral prompt plus zoom on demand (the agent opens mixed L3 nodes into their L2 cards) | opened 4 nodes, all document-heavy or tiny; none of the 3 ChatGPT nodes; purity 0.604; 2 units left unassigned. Zoom by self-judgement does not find small worlds | $0.03 |

### EXP1 — does sleep keep an item registry correct? (night 16→17.11, $4.01)

The goal comes from the owner: retrieval is already good, so this tests sleep, not answers.

**Setup.**
- **Gold.** 31 items with raw evidence chains (project A 13, hive 18). Built by Sonnet, independently
  reviewed by Sol (22 accept, 9 fix, 2 drop).
- **Transitions.** promise and progress keep an item open; report_done gives reported_done;
  confirm gives done; reopen gives open; cancel and supersede are terminal.
- **Windows.** One window per item around one tested transition: 19 change items, 7 controls and
  5 t2_only.
- **Auditor.** Luna xhigh with 12 steps and 60 messages read per item.
- **Access arms.**
  - A: search.
  - B: an anchor-first chronological stream with no heap.
  - C: lazy, day-floored cards and descent.

**Results.**

| arm | T2 status correct | correct + supported (strict / semantic) | changed items vs keep-T1 | false updates on controls | repeat changes |
|---|---|---|---|---|---|
| A | 0.742 | 0.484 / 0.677 | 13 vs 5 | 0 | 0 |
| B | 0.774 | 0.613 / 0.742 | 15 vs 7 | 0 | 0 |
| C | 0.516 | 0.323 / 0.355 | 7 vs 2 | 0 | 1 |

- **PASS v2 (all four conditions, best arm).** Combined FAIL on (a). Project A with arm B PASS
  (semantic 12/13). Hive FAIL (best 11/18).
- **Main error source.** Most wrong statuses are forced finals: the budget ran out (C 14/14,
  B 5/6). There were 14 dangerous closures over all slices: 11 auditor errors and 3 gold errors.
- **Readings for sleep.**
  - Reading raw forward from the item's anchor is the cheapest and best way to evidence.
  - Card descent is the worst. The auditor seldom reaches raw and answers "open".
  - Updating works and is stable.
  - The evidence chain, and the budget behind it, is the weak spot.

### EXP1 follow-ups (same night)

- **Gold v3.** Sol's raw review added 4 fixes, plus neutral seeds (title, object, scope and
  completion criterion as known at the origin). Before that, the items' scope text leaked
  outcomes for 2 items.
- **Harness bug.** The harness bug (progress after a terminal event reopened an item) is fixed.
  Its effect on v2 was 0.
- **Rescore on v3 with saved cuts.** Strict correct + supported: A 16, B 17, C 9 of 31.
- **EXP1b (seed v3, A and B, $3.92).**
  - Strict count: budget 12/60 → 24/150 gave no gain (A 17 → 17, B 18 → 17).
  - Dangerous closures rose: A 2 → 3, B 1 → 2.
  - The pre-registered composite criterion "budget helps safely" is not met. This shows that no
    safe gain was found. It does not show that budget has no effect: A gains semantically (see
    below).
  - B is stable on repeat; A is not (2 unsupported changes).
  - **Semantic check of EXP1b** (independent).

    | cell | arm | correct + supported at t2 | dangerous closures |
    |---|---|---|---|
    | S12 | A | 19 | 2 |
    | S12 | B | **24** | 1 |
    | S24 | A | 24 | 3 |
    | S24 | B | 23 | 2 |

    - All 15 dangerous closures are auditor errors, and no gold errors were found.
    - Budget helps safely: no for both arms. A gains +5 correct + supported but closes more items
      wrongly (2 → 3). B goes 24 → 23.
    - The best balance is B at 12/60: reading raw forward from the anchor gives 24/31 semantic,
      1 dangerous closure, no change on repeat, and 12 vs 3 on changed items. It is one item
      short of PASS (a).

### EXP2 — do upper labels let daydream reach small worlds? (night 16→17.11, ~$0.62)

**Setup.**
- **Gold.** 11 rare topics: 571 witness points (0.32%) in 70 leaves. Sol reviewed it.
- **Night.** One leaf opened.
- **Runs.** 3 runs × 30 nights per policy.
- **Pre-registered threshold.** At least 4 topic touches over 3 runs; P < 0.5% under both the
  uniform-leaf null and the label-blind-descent null.

**Results.**
- P1 (label-guided descent, neutral review task) touched **0** topics.
- P2 (half queue, half P1) touched 2 at first. Sol found one rare-09 witness to be generic text.
  With it moved to support (gold v2.1), P2 touched 0/1/0: the remaining hit (rare-01, night 5)
  came from a queue night. Against the nulls it is P ≈ 0.47, which is descriptive only.
- A total of zero over 3 runs is common under both nulls (P ≈ 52%). The result is "advantage not
  shown", not "bias against the rare".
- **Where it is lost** (topic–node pairs, Sol's recount).
  - The card sample holds a witness at L4 2/26, L3 14/42, L2 42/59 and L1 48/72.
  - The card names the topic at L4 0/26, L3 2/42, L2 6/59 and L1 16/72 (judge false positives
    0/44).
  - At the top the sample dominates the loss; lower down the card compresses further.
- **Conclusion.**
  - Upper-level labels did not make small worlds reachable in 90 label-guided nights.

### EXP3 — can the card sample keep minorities? (night 16→17.11, free)

**Setup.**
- Schemes for the raw sample behind a card, all under the same constraints (≤2 per
  conversation, ≥1 per child, same size):
  - S0: the current scheme;
  - S1: uniform;
  - S2: round-robin over leaves;
  - S3: k-center on V2;
  - S4: a mix.
- The 11 EXP2 topics were the dev set. 10 new hidden topics were the holdout, built
  independently and frozen before any count.

**Dev results.**
- The pre-registered rule failed: no candidate.
- S3 looked best on three aggregates: at L4, rare-topic coverage went 0.03 → 0.42.
  Its points are geometrically isolated, but a blind check found them no worse as text.

**Holdout results (S3 frozen).**
- L4 coverage went 0.033 → 0.067 and L3 0.465 → 0.483 (holdout v1).
- This is a FAIL under the frozen rule: the dev gain was not confirmed. Topic differences or
  low power may also explain it; tuning is not proven.
- Sol found 8 false witnesses and visibility issues in the holdout. A symmetric recount on
  holdout v1.1 (229 witnesses) gave the same FAIL: L4 0.033 → 0.067 (1 → 2 of 19 pairs) and
  L3 0.500 → 0.512. Stage 2 was not run.

**Conclusion (limited to what was tested).**
- S0 and S3 were checked on the holdout; S0–S4 on dev.
- There is a capacity limit: 60 sampled messages cannot represent each of ~300 leaves under an
  L4 node. This does not prove that no sampler, prompt or navigation could cover specific rare
  topics.
- For now, small worlds are reached more reliably by label-independent traversal (a queue of
  unread leaves) or at L2/L1, where samples already hold them (L2 coverage 0.74–0.82).

### EXP4 — economics of sleep and daydream (free calculation)

**Corpus size.** The heap holds 9,727 leaves and 116M chars (each message capped at 1,500), about
32M tokens (estimated as chars/3.6). An average leaf is 18 messages, about 3.3k tokens.

**Price.** Luna in our ledger costs $0.10 per 1M input tokens and $0.50 per 1M output tokens.
- One call over a leaf is about $0.0006.
- A full pass over the whole memory is about $5.7.

**Daydream with a queue of unread leaves:**

| leaves per night | full pass | cost per night | 90% of 21 rare topics touched |
|---|---|---|---|
| 200 | ~7 weeks | $0.12 | ~33 nights |
| 50 | ~195 nights | $0.03 | ~129 nights |

**New data per day.** About 2.5k visible messages and 1.5M chars a day (30-day mean). Reading
them once in one batch costs about $0.04 per night.

**Conclusion.**
- This is the estimated cost of one pass over the trimmed heap pool. Storing and checking cards
  and updating the registry are not measured here.
- On these estimates, money does not limit either the raw registry or full traversal.
- Labels are not the way to reach small worlds; reading everything in queue order is cheap.
- Labels are for describing the large and steering.
- Caveat: token counts are estimated, and xhigh reasoning adds output tokens. The measured card
  call cost ($0.00044) is of the same order.
  - Coverage needs a label-independent share (a queue of unread leaves, random restarts), or an
    upper level built so that minorities survive.
  - This must be a general mechanism, not a hint about any specific source.

Hive sessions were missing from C8/C9. Repo labels from touched paths cover only 1.3% of the
29.8k Hive session messages. Area must come from the conversation cwd. A rerun on Hive session
nodes (L3:4, L3:69, L3:51) is C8b/C9b.

## 5a. Review by Sol (T0047.M021): corrections and narrower conclusions

- **Top of the heap.** Keep the math hierarchy for slicing and traversal. Do not make L5
  mandatory. The top is an access front: nodes at mixed depth, areas not read for a long time,
  jumps along links. Agent categories are swappable, overlapping views, not a level. The evidence
  graph (closes / continues / supersedes) is separate. Only "contains" must be a DAG.
- **Item identity is the core.** An item fixes what exactly was promised or decided, for which
  object and scope, by whom, and on which trigger. The model must tell a promise, a completion
  report and a confirming result apart. The generated item text is a query, not evidence. With
  no new evidence, the last confirmed state is kept with its date and marked "not re-verified".
  At scale, each sleep processes new raw events and the items they touch, plus a bounded queue
  of old items. Items are anchored on event and span refs, never on cluster ids. Inactivity is
  not abandonment.
- **C9 limits.**
  - Global dense top-30 runs before the time filter, and 52 of 69 items hit the cap of 8, so
    recall of closures is unmeasured.
  - Non-instant precision was marked not_after in c8 (a defect), and 50 of 69 items carry it.
    Time needs intervals and partial order.
  - Only "open" items were audited, so false "done" is invisible. 13/68 counts revisions, not a
    measured sleep error rate.
- **Small worlds.**
  - Coverage must not depend on labels: keep a queue of leaves not read for a long time and use
    random restarts.
  - In C10 samples the three ChatGPT-heavy L3 nodes held 25, 31 and 38 ChatGPT messages out
    of 40, so the loss happens at card or routing. Measure sample → card → route separately.
  - C10b reused the "work history" cards, so it is not a clean counterfactual.
- **Measures.**
  - C10 purity compares overlapping categories with disjoint L4.
  - C7 measures agreement with the partition, not the accuracy of typed links.
  - C8 M1 confounds several sampling changes. M2 shows stability, not completeness.
  - C8 and C8b read only 16 of 219 and 10 of 196 leaves: a pilot of descent, not a full sleep.
  - C5 dropped 22,480 short replies ("done", "cancel", "yes"). These must stay reachable
    through raw context.
- **Proposed next experiments.**
  1. Take 20–30 items with verifiable raw chains: done, reopened, same-named tasks, a promise
     without execution, uncertain dates. Compare raw search, leaf traversal without cards, and
     card descent, all with one auditor and an equal budget. Repeat with no new data, and again
     after adding the next time slice. Gold comes from checking the raw messages, not from the
     owner's memory.
  2. Take rare topics hidden from the agent and trace sample → card → route → raw actually
     read. Compare label-guided descent with a dedicated coverage budget.

## 6. Ideas backlog (not lost, not started)

- **FTS5 exact search next to vectors,** for code identifiers and financial data. Exact search
  has never been tested.
- **Daydream:** random walks over raw clusters that ignore labels, to catch clusters hidden
  behind bad labels and to find cross-branch links (example: a delivery-feature review and the
  Hive verification manifest, both effects of one Hive verification layer).
- **Prospective memory per project:** a working memory of open items, reminders and
  commitments, built from the item ledger above.
- **Link types.** Split "same topic" into "same area of work" and "same task". Add "common cause"
  and "symptom of the same".
- **Card prompt fix:** name the system being changed, not something mentioned in passing.
- **The agent's own model of the owner,** of people and of its own stance, recomputed in sleep.
- **Book corpus test** (one book at a time; who is the main villain after each). Needs a
  contamination check first.
- **`memory recall` items still carry no `source_time`** (RecallItem), so recall over documents
  can be undated.
- **SEC EDGAR filings** as a sellable corpus (research only).
