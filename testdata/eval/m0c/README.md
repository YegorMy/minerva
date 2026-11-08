# Open RU/EN retrieval development set

These 48 source events and 48 queries are hand-authored fiction. There are eight
semantic families, each with one main source and five nearby distractors. Four
main sources are Russian and four English. Each family has five supported
queries and one absent-support probe. Cross-language directions, inflection,
paraphrase, negation and exact identifiers are represented. All cases are `dev`.
This is not the separately authored closed holdout and cannot establish a winner.

Only `corpus.json` is imported. `cases.json` supplies queries, categories and
independent source-ID support sets; none of that gold is indexed. Manifest SHA-256
pins the corpus bytes. Each event is short enough to fit in the shared default
1024-byte window. The complete chunk manifest must still be captured and checked
by every indexed profile: do not infer equal chunks merely from document counts.
The five-item result cap makes the 48-event corpus larger than the candidate page.

Positive metrics concern finding the exact source revision containing the needed
facts. They do not test whether an answering model interprets negation, combines
facts, or gives a correct answer. No answering model is used. Absent-support
probes ask about an unrecorded detail, sometimes in an otherwise relevant source;
returning related material is not proof that this detail was recorded. Dense KNN
has no calibrated abstention threshold in this experiment. Record its candidates
without claiming answerability or tuning a threshold on these cases.

Paired B1, B3-bge and B3-voyage runs must use identical source/projection/chunk
identities, RRF and output budgets. A profile failure remains in the denominator;
never compare only the successful subset. Report cases and semantic families,
not 48 independent samples. Do not alter these fixtures after inspecting a model
comparison and continue to call them the same experiment.

All names and identifiers, including TEST_TOKEN_42, are synthetic labels, not
credentials. Hosted-provider authorization for this fixture does not authorize
sending a private archive. A real archive/subset needs the owner's explicit
selection; this runner never accepts a database to reuse.
