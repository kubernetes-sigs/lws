# Prepared harness scenarios

`scenarios/small/`, `scenarios/large/`, and `scenarios/canary/` contain one gzip-compressed drawing per recorded scenario. The catalog is `site/data/trace_player.json`; documentation examples reuse `/animations/*.json`.

These assets replay historical harness recordings, not a live cluster connection. They preserve the original Canvas renderer's observations, event explanations, readiness/limit metrics, outcomes, and inspection details. API snapshots and planner previews were captured independently; the diagrams do not invent intermediate states or make them atomic. They use the same finite drawing format as the documentation animations. Every file includes original provenance, source trace and renderer hashes, and observation/card references. No controller calculations, trace-normalization engine, videos, or duplicate source traces are shipped here.

The original **64 live recordings** were refreshed on November 30–December 1, 2026:

- **28 small and 20 large non-canary cases:** refreshed on `main` at `acd3375`. This includes the optional larger rename and all large A→B/A→B→C scaling, ordinary-rollout and virtual-role cases, starting at 37 Prefill / 19 Decode. The small cases use the first 48-case run; all large cases use complete reruns after fixing Event accumulation in the recorder (details below).
- **Four live Slices canaries:** one 4/4 passing run on the same production code. Ordinal/Hash and ordinary/virtual roles, with eight Static slices. Each slice has one Prefill/Decode pair. Promote B through 0→25→50%, replace B with C while A stays fixed, then complete at 100%. Check exact slice assignments, serving capacity and surge in each slice, A's workload specs/Pod identities/child assignments, rejected hold edits and final cleanup. Slice autoscaling is not simulated or claimed. Playback is 1:49–2:14 per case, about 7:59 total, retaining all 433 successful API views.
- **Twelve Groups canaries:** recorded on November 30 at `207689c`, unchanged by this refresh. These cover forward promotion and rejection of decreases, External scaler handoff, Immediate resizing versus Deferred queued demand, retained A/B pairs, and a singleton peer resuming from zero. Four keep A's half unchanged while B rolls to C. Ordinal virtual-role compaction may reassign already-running Pods without starting new ones. Playback is 25:39 total, retaining all 1,552 successful API views.

The player clock measures presentation time. Each view retains its acquisition time and planner-preview age. All successful API views remain in sequence; unchanged canary waits use a short dwell, while changed Pod states, counts, percentages or planner fields remain visible for at least one second. A one-second capture target is not a claim of continuous or atomic observations.

The twelve Groups cases combine an 11/12 full run with one successful focused rerun, not one uninterrupted green run. Hash Deferred exposed a harness assumption: it rejected a bounded extra group explicitly authorized by a `BootstrapSurge` Event. The corrected assertion retains the availability and excess-capacity checks and requires fresh, matching controller evidence. The focused rerun uses the same production controller. Replacements use complete scenarios; observations from separate attempts are never spliced. Each drawing records its integration commit, raw-input hashes and component commits in `provenance` and `source.components`:

| Selected cases | Implementation | Harness |
| --- | --- | --- |
| Eleven cases from the full run | `207689c` | `704d5d8` |
| Ordinary Hash Deferred, focused rerun | `207689c` | `8eaf478` |
| All 28 small non-canary cases | `acd3375` | `93e7a9e` |
| Sixteen large scaling/ordinary cases, re-recorded | `acd3375` | `b92fadf` |
| Four large virtual-role cases, re-recorded | `acd3375` | `df25ce9` |
| Four Slices cases | `acd3375` | `e910b53` |

All 48 scenario checks passed in the first non-canary run, but accumulated
Events eventually made periodic API reads exceed their timeout. The final
eight large cases had no successful periodic views. A passing test without
observations is not published as a recording. The harness now clears earlier
Events only after their workloads drain, keeps the raw evidence, and requires
a periodic view of the current scenario's DisaggregatedSet UID. All twenty
large cases were re-recorded with unchanged controller code: thirteen completed
before a user-requested pause on November 30, and seven complete replacement
cases ran on December 1. The interrupted case is replaced in full, not spliced.
The original and interrupted attempts remain in local evidence; the small/Slices
recordings are unaffected.

The resumed virtual-role run exposed another harness assumption: its midpoint
wait required exactly five Ready groups in one child, even after six became
Ready while A still served. Readiness probes and assignments settle
asynchronously, so exact equality can stall the scenario trigger. The check now
requires at least the intended progress, keeps B within the existing one-third
to two-thirds band, preserves substantial Ready A capacity, and requires another
scheduled batch still loading. Availability and surge checks are unchanged.
The four virtual-role cases were then re-recorded in full with this correction;
the stalled attempt remains in local evidence.

Two ordinary-rollout captures include a final API read canceled during shutdown,
after the scenario passed and its final Ready target state was recorded. Their
outcome cards state the passing test verdict explicitly and retain the capture
warning separately; a recorder error is not presented as a controller failure.

Slices now has live recordings in the Canary Harness, distinct from the teaching animations in the documentation. Its board has one row per slice, with Prefill and Decode side by side. Temporarily unassigned virtual Pods remain visible in a separate lane. The metrics table keeps each logical role's per-slice budgets separate; it never compares an aggregate count with a per-slice floor. Empty physical-parent placeholders have no separate budget columns. Unknown observations are not replaced with zero.

Revision display names are scoped to the scenario's DisaggregatedSet owner.
Earlier workloads still visible during setup are labeled `cleanup A`, etc.,
instead of making the current scenario's real A/B/C appear as A2/B2/C2.
Cleanup Pods remain in the observations; only empty cleanup rows are hidden.
The normalizer adapter's hash is included in the drawing provenance.

The canary presentation removes repeated passing-check pages, duplicate trigger explanations and separate pages for recurring Events. Recorded steps, verdicts, per-frame evidence, failed checks and failed-read markers are retained. Displayed percentages and structured canary status come from the matching API sample; introductions describe expectations. Any observed cleanup Pods remain visible. Use `site/scripts/canary-presentation.mjs` and apply `site/scripts/canary-renderer.mjs` to the standalone render source in memory. For Slices, wrap the single-slice normalizer with `site/scripts/slice-trace-adapter.mjs` before export. These adapters change presentation and split resources into per-slice views, not source observations or controller behavior. The normalizer also accepts a signed `pendingGrowthLimit`: `surgeCeiling - oldSpec` can legitimately be negative during shrink. Values are not clamped; replica counts remain nonnegative. Adapted source hashes are retained in every drawing.

Regenerate the bundled small/large recordings from a separate `disaggregatedset-trace-player` checkout:

```sh
pnpm install --frozen-lockfile
pnpm exec playwright install chromium
pnpm export:harness \
  --out /path/to/lws/site/static/trace-player \
  --manifest /path/to/lws/site/data/trace_player.json
```

The exporter invokes the original renderer in all six verified LWS, Mistral, and llm-d light/dark palettes. It verifies source observation coverage, matching geometry, and pixels for every presentation card in every palette. The 52 refreshed small, large and Slices recordings retain all 3,788 successful API views and all 115,015 Pod observations, with no omissions or duplication. All 48,948 frame/palette comparisons passed with zero differing pixels. Every large case's final API view shows exactly the desired Ready target groups and no old or extra Pods. The earlier twelve Groups recordings remain unchanged. The `themes` array fixes palette order; color arrays retain the original scene's exact ink, including green/red metric semantics. There is no heuristic recoloring. Output gzip timestamps are fixed and decoded assets must fit within 16 MiB. Only the selected scenario is downloaded and decompressed in the browser.

These are **prepared drawings**, not normalized traces. Import new normalized traces into the standalone tool; the small site player does not interpret cluster observations. See that tool's `docs/PREPARED_DRAWINGS.md` for details.

Packaged drawings use the shared top-level `hits` dictionary and integer frame
references. Older inline-hit imports are normalized after validation. When
regenerating, compact each decoded drawing with `scripts/compact-animation-hits.mjs`
before deterministic gzip compression; timing and inspection order are unchanged.

## Role-count transitions

The **Role Changes** tab adds four recordings captured on December 16, 2026,
at `fa6359d` (4/4 passing): `role-split` (8 Aggregate → 3 Prefill +
5 Decode Pods) and `role-add` (Prefill + Decode → Encode + Prefill + Decode),
each in Ordinal and Hash mode. Each group has one Pod; the add case uses two
Pods per role. Both use `maxSurge=2` and `maxUnavailable=0`. Removed roles receive
the controller's minimum one-group unavailability allowance, so one of the eight
aggregate Pods can drain early, leaving seven Ready.
The remaining old capacity is checked while a required new role is held unready.

The board keeps old removed roles visible while their Pods drain and introduces
new roles as they are observed. Requested roles come from each API sample;
missing budgets remain unknown. The final checks require all desired groups
Ready and no old Pods. This is workload-controller evidence, not a routing or
in-flight request-draining test.

Regenerate these examples after running the harness (commit the harness changes
first, because the launcher tests `HEAD`):

```sh
./test/disaggregatedset_harness/run.sh role-split role-add --auto
node site/scripts/export-role-change-recordings.mjs \
  --renderer /path/to/disaggregatedset-trace-player \
  --run "$(cat test/disaggregatedset_harness/.state/last-run)"
```

Install the standalone renderer's dependencies first, as above. The exporter
uses its normalizer and renderer without modifying that checkout. It excludes
previous-test cleanup before each initial role-set checkpoint, keeps every API
view after that point, and verifies every drawing frame in all six palettes.
Every asset records the controller commit, raw evidence hashes, renderer hashes,
exporter hash, and observed outcome. Playback time is compressed; unchanged
observations remain present with a shorter dwell.
