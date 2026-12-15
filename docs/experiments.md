# Experiments and changes

Every retrieval change in this repo was measured with the eval in [eval.md](eval.md) before it could ship, compared question by question with the build before it (`go run ./cmd/eval -compare a.json b.json`: recall flips with a McNemar test, MRR difference with a 95% bootstrap interval). An improvement is claimed only when that paired test supports it, not from one aggregate number. Where a section says the ship rule was written down first, it was fixed before the first run.

| Section | Outcome |
| --- | --- |
| [Declaration-aware chunking](#change-declaration-aware-chunking-shipped) | Shipped. Recall@5 0.573 → 0.718, MRR +0.123 [+0.036, +0.205], p = 0.005 |
| [Embedding task prefixes](#experiment-embedding-task-prefixes-no-significant-gain-not-shipped) | Not shipped. No significant gain, twice |
| [The relevance floor gates the question](#change-the-relevance-floor-gates-the-question-shipped-no-metric-change) | Shipped. No metric change at the shipped floor |
| [A wider HNSW search, and an index check](#change-a-wider-hnsw-search-and-an-index-check-in-the-report-shipped) | Shipped, later replaced by exact search. Fixed an eval whose numbers depended on the index |
| [Exact search, no HNSW index](#change-exact-search-no-hnsw-index-shipped) | Shipped. With five projects in one table, HNSW matched exact search for 152 of 232 questions; now 232 |
| [Hybrid full-text + vector search](#experiment-hybrid-full-text--vector-search-no-significant-gain-not-shipped) | Not shipped. Failed its ship rule |
| [Hybrid search, second attempt](#experiment-hybrid-search-second-attempt-no-gain-not-shipped) | Not shipped. Failed its ship rule |

## Change: declaration-aware chunking (shipped)

`go doc` output is split into one chunk per declaration (a function, method, type, or const/var block with its doc comment), and every chunk starts with the `package x // import "x"` line. Byte windows cut across neighbouring signatures, so dense listings all embed alike. Each variant was measured with a full re-index and no relevance floor, so only ranking differs, and compared question by question against the old byte windows:

| Chunking | Chunks | Recall@1 | Recall@5 | MRR | Separation AUC | vs byte windows: recall@5 flips (McNemar p) | MRR Δ, 95% bootstrap CI |
| --- | ---: | ---: | ---: | ---: | ---: | --- | --- |
| Byte windows (before) | 832 | 0.299 | 0.573 | 0.410 | 0.977 | | |
| Windows + package line | 863 | 0.368 | 0.684 | 0.468 | 0.966 | +18 −5 (0.011) | +0.058 [+0.002, +0.111] |
| Declarations, no package line | 1,907 | 0.325 | 0.573 | 0.412 | 0.963 | +20 −20 (1.00) | +0.003 [−0.084, +0.090] |
| **Declarations + package line (shipped)** | 1,923 | 0.410 | 0.718 | 0.532 | 0.972 | +25 −8 (0.005) | +0.123 [+0.036, +0.205] |

- **The package line does the work.** Splitting alone changes nothing on average (20 questions gained, 20 lost): a short chunk without its package is easy to confuse with a similar function from another package.
- **Splitting on top of the package line is not proven.** It adds +0.056 MRR over windows with the line, but not significantly (recall@5 flips +13 −10, p = 0.68; CI [−0.011, +0.126]). It stays because it scored higher on every metric and gives hybrid search and citations one declaration per chunk. A one-line "package line on every window" is the simpler alternative.
- **Recall@1 alone is weaker evidence:** +26 −13 against byte windows (p = 0.053). The gain is in recall@5 and MRR.
- **It costs something.** 8 questions got worse (25 got better), and wrong-file misses went from 1 to 4. Short chunks whose names echo the question (`MarshalBinary` for "binary", `Exit` for "program exit") now outrank the package overview or `Flush`. Chunks are also smaller (median 297 bytes, was 905), so each excerpt gives the model less context. The eval scores retrieval, not answers.
- The relevance floor stayed 0.55: on the dev half of the original index, recall was flat up to 0.55 and dropped at 0.575 (on the corrected index it drops at 0.55, see [Relevance floor](eval.md#relevance-floor)). The same run twice is identical (0 flips).
- **Re-measured after the index fix below.** The byte-window and shipped rows were run again on the corrected index with the current eval (the published version was +25 −9, p = 0.009, MRR +0.114). The two middle rows, the +13 −10 comparison above and the prefix experiment were made before the fix, each arm on its own index, and have not been re-run, so read their small differences as untested.

The two ablation rows are throwaway builds with one line of the chunker changed, not code in this repo. Reproduce the headline rows with `go run ./cmd/eval -min-score 0 -out a.json` on each side of the change, then `go run ./cmd/eval -compare a.json b.json`.

## Experiment: embedding task prefixes (no significant gain, not shipped)

`nomic-embed-text` was trained with `search_query: ` / `search_document: ` prefixes, and its model card says inputs must include them. Before testing them, the served model was checked against Nomic's reference implementation: Ollama's vectors match `nomic-embed-text-v1.5` (sentence-transformers) at cosine 1.00000 on 20 texts with and without prefixes, and 0.81–0.88 against v1. Every variant was then measured with a full re-index, with no relevance floor so they compete on ranking alone, and compared question by question against no prefix:

| Variant | Recall@1 | Recall@5 | MRR | Separation AUC | vs none: R@1 flips (McNemar p) | MRR Δ, 95% bootstrap CI |
| --- | ---: | ---: | ---: | ---: | --- | --- |
| No prefix (run twice: identical) | 0.299 | 0.573 | 0.410 | 0.977 | | |
| Query only | 0.308 | 0.581 | 0.412 | 0.983 | +3 −2 (1.00) | +0.002 [−0.022, +0.026] |
| Document only | 0.333 | 0.598 | 0.424 | 0.957 | +8 −4 (0.39) | +0.014 [−0.025, +0.055] |
| **Both, as documented** (run twice: identical) | 0.342 | 0.564 | 0.421 | 0.978 | +8 −3 (0.23) | +0.012 [−0.027, +0.051] |
| Swapped (negative control) | 0.231 | 0.573 | 0.356 | 0.929 | +1 −9 (**0.02**) | **−0.053 [−0.093, −0.016]** |

The swapped control is significantly worse, so the eval can detect a prefix mistake. The documented prefixes lean better at rank 1 but no difference is significant, so the default stays unprefixed. The prefixes remain switchable (`EMBEDDING_QUERY_PREFIX`, `EMBEDDING_DOCUMENT_PREFIX`). Reproduce with `go run ./cmd/eval -min-score 0 -out a.json` per variant and `go run ./cmd/eval -compare a.json b.json`.

**Re-test after declaration-aware chunking** (same method, 1,923 chunks):

| Variant | Recall@1 | Recall@5 | MRR | Separation AUC | vs none: R@1 flips (McNemar p) | MRR Δ, 95% bootstrap CI |
| --- | ---: | ---: | ---: | ---: | --- | --- |
| No prefix (run twice: identical) | 0.402 | 0.709 | 0.524 | 0.977 | | |
| Both, as documented | 0.410 | 0.684 | 0.508 | 0.977 | +5 −4 (1.00) | −0.016 [−0.052, +0.020] |
| Swapped (negative control) | 0.419 | 0.667 | 0.516 | 0.930 | +7 −5 (0.77) | −0.008 [−0.050, +0.035] |

Still no gain, so the default stays unprefixed. But the control is weaker evidence now: with short, package-labelled chunks the swapped prefixes are not significantly worse on recall (only the separation AUC drops, 0.977 to 0.930), so this test can no longer show that a wrong prefix hurts ranking.

## Change: the relevance floor gates the question (shipped, no metric change)

The floor used to drop hits one by one. It now looks only at the best hit: if that is below the floor the question counts as out of scope and nothing is returned, otherwise all top-k hits go to the model. Hybrid search will return keyword-only matches that score low on cosine but are still wanted, and a per-hit floor would delete them. Each row ran on the same index and was compared question by question with the per-hit rule at the same floor:

| Floor | Rule | Recall@5 | MRR | Abstention | Recall flips (McNemar p) | Abstention flips (p) |
| ---: | --- | ---: | ---: | ---: | --- | --- |
| 0.55 | per hit | 0.709 | 0.524 | 0.500 | | |
| 0.55 | per query | 0.709 | 0.524 | 0.500 | +0 −0 (1.00) | 0 refused, 0 answered (1.00) |
| 0.575 | per hit | 0.675 | 0.505 | 0.733 | | |
| 0.575 | per query | 0.692 | 0.511 | 0.733 | +2 −0 (0.50) | 0 refused, 0 answered (1.00) |

- **Nothing moves at the shipped floor.** At 0.55 both rules agree on all 147 questions, so this change leaves the metrics as they were. Where the dev rule lands is covered in [Relevance floor](eval.md#relevance-floor).
- **No recall gain is claimed.** The new rule can only keep more hits, never fewer. At 0.575 it recovers 2 of the 4 hits the per-hit floor lost, but two questions cannot be significant (p = 0.50).
- **It costs prompt size.** At 0.55, 23 weak excerpts (below the floor) now reach the prompt across 116 answered in-scope questions: 5.0 excerpts each, was 4.8. The eval scores retrieval, not answers, so the effect on answers is unmeasured.
- **The limit is overlap, not the rule.** In-scope best scores run from 0.547 (median 0.664); out-of-scope ones reach 0.622 (median 0.551). Between 0.547 and 0.622 no floor can separate them. A floor of 0.575 would trade 2 in-scope hits (p = 0.50) for 7 more refused out-of-scope questions with none going the other way (p = 0.016). That is a policy choice, so it is not shipped here.

Reproduce with `go run ./cmd/eval -out a.json` on a build before and after the change, then `go run ./cmd/eval -compare a.json b.json` (it now also pairs out-of-scope questions by abstention).

**Correction.** This section first reported abstention 0.533 at 0.55 and 0.833 at 0.575, and 9 more refusals (p = 0.004) for the 0.575 trade. Those were measured on an index that returned a worse nearest neighbour for 4 of 147 questions (the bcrypt question scored 0.501 instead of 0.592). The rows and bullets above are re-measured on a correct index, and the conclusions are unchanged. See the next section.

## Change: a wider HNSW search, and an index check in the report (shipped)

**Replaced.** This held for one project of 1,923 chunks. On a larger table it did not, and the index and the report row are gone: see [the next section](#change-exact-search-no-hnsw-index-shipped).

The same retrieval code gave recall@5 0.709 in one session and 0.718 in another. The cause was the index, not the model. Postgres chooses between a sequential scan (exact) and the HNSW index (approximate) by estimated cost, and a sequential scan looks dearer as the table fills with dead rows from re-ingests. At pgvector's default `ef_search` of 40, the index then returned a different top-5 than exact search for 7–10% of the questions. With the index forced on, across seven index states (fresh builds in shuffled order, churn, `REINDEX`), the number of questions out of 147 whose top-5 matched exact search was 132–136 at ef 40, 142–146 at 100, 146–147 at 200 and 147 in every state at 400, 800 and 1000. The store now runs every connection with `hnsw.ef_search` 800: twice the smallest value that matched everywhere, a rule written down before the measurement. It costs about 1.2 ms more per query on the index path (0.6–0.8 ms → 1.9–2.4 ms).

One database, deliberately churned (40 rounds of deleting and re-inserting 30% of the chunks), three builds, no floor:

| Build | Recall@5 | MRR | AUC | Recall@5 flips vs exact search (p) |
| --- | ---: | ---: | ---: | --- |
| Exact scan (ground truth) | 0.718 | 0.532 | 0.972 | |
| Before: `ef_search` 40 | 0.624 | 0.459 | 0.951 | +0 −11 (0.001) |
| **After: `ef_search` 800** | 0.709 | 0.528 | 0.972 | +0 −1 (1.00); 0 in a re-run |

At the shipped floor the old build reported abstention 0.667 on that database; the truth is 0.500. On a fresh index nothing changes: ef 40 → 800 gives 0 flips either way. The report now has a row, `Index matches exact search (top-5 scores)`, that compares the index with a sequential scan for every question and prints a warning under the table when they differ (ef 40 on the churned database: 131 of 147; the shipped build: 147 of 147).

What moved in the published numbers: abstention 0.533 → 0.500 (15 of 30 refused, 4 of the 18 near-domain questions), AUC 0.977 → 0.972, and `eval/baseline.json` was re-written (only abstention changed). The committed baseline failed its own gate on every fresh index. This was checked on one 1,923-chunk corpus; on a much larger one the planner uses the index, so re-run the check there.

## Change: exact search, no HNSW index (shipped)

When one table holds the docs of several projects, a search must still return the true top 5. The rule was written down before the first run: for all 232 eval questions, the top-5 scores must equal exact search, for the whole table and for each project. If a row fails, double `hnsw.max_scan_tuples` up to 640,000; if nothing passes, stop. (Whether the hits answer the question doesn't matter here, only whether they are the nearest.)

The data was real: the standard library, then four projects pushed with `rag push`: `google/uuid`, `spf13/cobra`, this repo's 17 dependency packages, and last a large one (the AWS EC2 client, its types, and the Kubernetes core API).

**With 6,572 chunks (without the large project) every row passed, but for the wrong reason.** Postgres had used the HNSW index for 0 searches: it read the chunks and sorted them, which is exact. So the same index was also measured with the planner forced onto HNSW, and then again with the large project added:

| Scope | Chunks | HNSW build, as Postgres planned it | Same build, forced onto HNSW | Exact search (shipped) | Median time before → after |
| --- | ---: | ---: | ---: | ---: | --- |
| All | 26,583 | **152 / 232** | 152 / 232 | 232 / 232 | 5 → 54 ms |
| Large project | 20,011 | 232 / 232 | 140 / 232 | 232 / 232 | 47 → 42 ms |
| This repo's dependencies | 4,391 | 232 / 232 | 140 / 232 | 232 / 232 | 10 → 10 ms |
| Standard library | 1,923 | 232 / 232 | 153 / 232 | 232 / 232 | 5 → 5 ms |
| `spf13/cobra` | 188 | 232 / 232 | 89 / 232 | 232 / 232 | 1 → 1 ms |
| `google/uuid` | 70 | 232 / 232 | 136 / 232 | 232 / 232 | under 1 ms |

- **It lost answers, not only rank order.** Searching everything, no floor, the right passage was in the top 5 for 114 of the 202 in-scope questions with HNSW and for 163 with exact search. The first graph was measured as totals only. On a rebuilt graph the questions were paired: 128 → 163, +35 −0 (McNemar p < 0.001).
- **The projects passed because of the planner's choice.** Nothing guarantees it. In a synthetic test (30,000 chunks) Postgres chose HNSW for a 10-chunk project, and the search returned 3 hits instead of 5.
- **No setting fixed it.** `max_scan_tuples` from 40,000 to 640,000: 152 every time. `ef_search` 1000, the maximum: 165. `REINDEX`: 139. Larger graphs (`m` / `ef_construction`): 205 at 16 / 256, 209 at 32 / 256, 218 at 48 / 400. Iterative scans do return five hits, but not the nearest five.
- **Cause.** Not unreachable chunks: a scan without limits reached 26,581 of the 26,583. The search seems to end inside the large packages before it gets to the small one that holds the answer. One likely reason is that every chunk starts with its package line, so each package forms a tight group; that was not tested.

So migration 6 drops the index, and the `ef_search` and `iterative_scan` settings are gone. The "exact" column above was checked against a cosine computed in Go from the stored vectors, not against the same SQL; the same check gives 162 / 232 when an HNSW index is put back. The eval did not change (0 flips on 232 questions), because on 1,923 chunks Postgres was already reading them all.

**The cost** is time that grows with the chunks in scope, and CPU: searching all 26,583 chunks with 16 searches at once takes 149 ms (median), about 100 searches per second on a 20-thread laptop. At a few hundred thousand chunks in one scope this choice should be measured again.

## Experiment: hybrid full-text + vector search (no significant gain, not shipped)

Vector search can miss exact identifiers, so Postgres full-text search (a generated `tsvector` column with a GIN index) was fused with it by reciprocal rank fusion (RRF, k = 60, 40 candidates per list). The ship rule was written down before the first run: the variant with the best dev-half MRR ships only if, on all in-scope questions with the floor off, recall@5 flips are significant (McNemar p < 0.05) or the MRR interval excludes zero, and separation AUC does not drop. Every arm was compared question by question with vector-only search on the same accurate index:

| Arm | Recall@1 | Recall@5 | MRR | Recall@5 flips vs vector-only (p) | MRR Δ, 95% bootstrap CI |
| --- | ---: | ---: | ---: | --- | --- |
| Vector only | 0.410 | 0.718 | 0.532 | | |
| Full-text OR of the question's words (textbook form) | 0.291 | 0.607 | 0.405 | +6 −19 (0.015) | −0.127 [−0.194, −0.060] |
| **Full-text AND (`websearch_to_tsquery`)** | 0.393 | 0.761 | 0.539 | +6 −1 (0.125) | +0.007 [−0.038, +0.053] |
| Full-text OR, `simple` dictionary | 0.214 | 0.581 | 0.332 | +10 −26 (0.011) | −0.200 [−0.272, −0.128] |
| Full-text only, no vectors | 0.128 | 0.376 | 0.209 | +5 −45 (< 0.001) | −0.323 [−0.404, −0.241] |
| Control: AND with the previous question's words | 0.359 | 0.701 | 0.485 | +1 −3 (0.63) | −0.047 [−0.078, −0.022] |

- **The textbook form hurts.** OR-ing every word of a natural-language question is significantly worse on recall and MRR. A likely reason (not isolated): RRF gives both lists the same vote, so a noisy keyword list puts wrong chunks into the five slots.
- **AND is the only arm above vector-only, and it is not proven.** 6 questions gained, 1 lost, but p = 0.125 and the MRR interval includes zero; recall@1 is slightly lower. The gain sits in the test half (+5 −0, p = 0.0625); the dev half it was picked on shows +1 −1. Not shipped.
- **The control behaves.** The same AND query with another question's words gives no gain (+1 −3), so a gain needs relevant words. The OR form with another question's words drops recall@5 to 0.462.
- **Task 4's gate matters once keyword hits exist.** With the AND variant, a per-hit floor deletes hits the per-query rule keeps: +2 recall@5 at 0.55 (p = 0.50) and +4 at 0.575 (p = 0.125). Directional only.
- **The eval cannot settle it.** 117 in-scope questions cannot show +6 −1 at p < 0.05, and the golden set had almost no identifier-style questions, which are what hybrid targets. Those slices have since been added (see [Identifier slices](eval.md#identifier-slices)). Vector-only already finds nearly all of them in the top 5, so a second attempt has to show its gain in ranking (Recall@1 and MRR). The variants were throwaway `go build -overlay` builds; the implementation is not in this repo.

## Experiment: hybrid search, second attempt (no gain, not shipped)

The first attempt could not be judged: the question set had few identifier questions, and 117 questions are too few. So the set was extended (50 `identifier` + 35 `opaque` questions) and the AND variant was retried with a weight on the keyword list: reciprocal rank fusion `1/(60+rank_vector) + w/(60+rank_keyword)`, 40 candidates per list. The ship rule was written before the first run: the chosen variant must show an MRR interval above zero on all 202 in-scope questions, no significant harm on the original 117, no AUC loss, no abstention loss and at most +15 ms p95. Variants were fixed in advance (w = 1.0 and 0.5) and picked on the dev half; the test half only confirms direction. All runs used the same database, floor off, and the production vector-only binary as the baseline.

| Run (floor off, 202 in-scope) | Recall@1 | Recall@5 | MRR | Recall@5 flips vs vector-only | MRR change [95% CI] |
| --- | ---: | ---: | ---: | --- | --- |
| Vector-only | 0.589 | 0.827 | 0.685 | | |
| **Hybrid, w = 1.0 (dev pick)** | 0.564 | 0.851 | 0.679 | +6 −1 (p = 0.125) | −0.005 [−0.033, +0.023] |
| Hybrid, w = 0.5 | 0.564 | 0.842 | 0.673 | +4 −1 (p = 0.375) | −0.011 [−0.038, +0.015] |
| Control: keyword leg fed another question | 0.559 | 0.817 | 0.656 | +1 −3 (p = 0.625) | −0.028 [−0.046, −0.013] |
| Control: w = 0 through the hybrid code | 0.589 | 0.827 | 0.685 | +0 −0 | 0.000 |

- **The rule fails.** The MRR interval for the chosen variant includes zero, so nothing ships.
- **The controls behave.** With w = 0 the hybrid code reproduces vector-only exactly, and a keyword leg that sees the wrong question significantly hurts MRR, so the keyword leg is doing real work.
- **It trades rank 1 for recall.** Hybrid finds six passages the vectors ranked below 5 (reading a file line by line, creating a temporary directory, HTTP client timeouts), but it also pushes correct passages out of first place (`strconv.ParseBool` 1 → 4, setting a cookie 1 → 5). On the identifier slice MRR falls 0.950 → 0.913 (−0.037 [−0.083, 0.000]; three questions lose rank 1). On the opaque slice nothing changes (0 flips, identical MRR).
- **Dev and test disagree on size, not direction of recall.** Recall@5: dev +1 −1, test +5 −0 (p = 0.0625). MRR: dev 0.000, test −0.010.
- **What this suggests (not shown).** The extra passages sit at rank 2 to 5, so a second stage that reorders the top 20, such as an LLM rerank, could keep them without losing rank 1. That is the next experiment, with the same kind of rule.
