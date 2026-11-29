# Legacy full-hit source diagnostics on boscserver

`full_hits.py` explains exact full hits from the `local_prefix_anchors_v3` predictor. In schema 4 this predictor is the legacy baseline. The summary identifies the diagnostic as `legacy_full_hit_source`. Each detail row carries its original `observation_schema_version` and the diagnostic's `prediction_basis`. For schema 4 primary predictions, use the `anchor_latest_v1` group in `analyze.py` and the event's `simulation_status` and `simulation_anchor_*` fields.

The reader uses the dedicated shadow writer's files in place. Its default window starts at the first writer snapshot after a new OpenAI observation for the pinned process and ends exactly two hours later. It reports the exact-hit count, its share of comparable completions, upstream usage on those hits, and the evidence about their historical source. Each channel uses its own denominator. These figures describe the observations that reached disk.

Run the reader on the host that holds the segments, with Python 3.9+ and the adjacent `analyze.py`. Set `SHADOW_LOG_DIR` to the actual dedicated writer directory and `SHADOW_INSTANCE` to the 16 lowercase hex digits of the deployed process. The operator supplies the site and deployment identity. The segment records carry a process identity but do not authenticate a hostname.

```sh
python3 -B deploy/prompt-cache-shadow/full_hits.py \
  --log-dir "${SHADOW_LOG_DIR:?}" --instance "${SHADOW_INSTANCE:?}"
```

To investigate individual hits or repeat a previously pinned interval, set `START_UTC` and `END_UTC` to RFC3339 UTC timestamps. Up to nine fractional digits are preserved. Omitting `--end` selects exactly two hours from the start. `--details` includes one sanitized row per exact hit, including hits with missing traces. A private local output file is convenient for a large report.

```sh
umask 077
python3 -B deploy/prompt-cache-shadow/full_hits.py \
  --log-dir "${SHADOW_LOG_DIR:?}" --instance "${SHADOW_INSTANCE:?}" \
  --start "${START_UTC:?}" --end "${END_UTC:?}" --details > full-hit-report.json
```

Only the directory or file paths travel in the command line. Explicit, writer-named segment paths can replace `--log-dir`. Both active plain JSONL and closed gzip segments are supported. Directory scans skip the private `state/` directory and files belonging to other instances. Input comes exclusively from regular files matching the writer's naming convention. Ordinary application logs, wrapped collector messages, and stdin are unsupported.

**Population and rates.** A completion belongs to `[start_inclusive, end_exclusive)` by the observation's `time`, converted to UTC. The reader accepts schema 3 and 4 OpenAI observations in process scope and observe-only mode. Schema 3 supplies `prediction_basis=local_prefix_anchors_v3`. Schema 4 supplies `prediction_basis=anchor_latest_v1` and `legacy_prediction_basis=local_prefix_anchors_v3`. The reader applies the following mapping before selecting hits or interpreting traces.

| Diagnostic input | Schema 3 event field | Schema 4 event field |
| --- | --- | --- |
| Eligible completion | `comparable` | `legacy_comparable` |
| Decision | `decision` | `legacy_decision` |
| Prediction to compare with `input_tokens` | `simulated_cache_read_tokens` | `legacy_simulated_cache_read_tokens` |
| Matched local tokens | `raw_simulated_cache_read_tokens` | `legacy_raw_simulated_cache_read_tokens` |
| Winning entry and producer | `full_hit_trace` | `legacy_full_hit_trace` |
| Measured value and age | `measured_prefix_input_tokens`, `measured_anchor_age_ms` | `legacy_measured_prefix_input_tokens`, `legacy_measured_anchor_age_ms` |

Both versions use the same upstream usage, input total, local estimate, channel and observation identity. The reader requires a numeric channel, a committed completion, explicit known upstream usage, positive integer input and read counts between zero and input inclusive for a comparable row. Schema 4 also records completion explicitly in `request_complete`. A primary-only `skip_reason=simulation_unknown` leaves the legacy pair eligible when `legacy_comparable=true`. Other skip reasons still exclude a pair.

An exact hit satisfies integer equality between the mapped prediction and total input. Detail rows expose this mapped value as `simulated_cache_read_tokens`. For example, a schema 4 event with 5,000 input tokens, a null primary prediction and a 5,000-token legacy prediction can supply a legacy full hit. A primary full hit with a 4,999-token legacy prediction contributes only to the legacy comparable denominator. A missing legacy trace yields `trace_missing` even if the predicted count is full. Every source attribution in this report applies exclusively to the legacy prediction. A real cache count of zero is a measured upstream miss.

| JSON field under `summary.overall` or each channel | Interpretation |
| --- | --- |
| `full_hit_share_of_comparable` | Exact simulated full hits divided by comparable completed observations |
| `comparable_upstream_token_rate`, `comparable_simulated_token_rate` | Respective sums of cache reads divided by the sum of positive input tokens across the comparable cohort |
| `full_hits_upstream_token_rate` | Sum of real cache reads on exact simulated hits divided by their input tokens |
| `full_hits_upstream_requests` | Counts with real reads equal to zero, strictly between zero and input, or exactly equal to input |
| `full_hits_upstream_rate_histogram` | Disjoint per-request bins for zero, (0%, 25%), [25%, 50%), [50%, 75%), [75%, 90%), [90%, 99%), [99%, 100%), and exact 100%. Each `partial_below_N` key names the upper edge of its bin. |
| `full_hits_by_basis_and_upstream` | Counts pairing the predictor's winning basis with the upstream zero/partial/full result |

Rates are exact integer numerator/denominator pairs. An empty denominator yields JSON `null`. Populated histogram and diagnostic keys carry exact request counts. Kind counts may overlap because one request can contain several kinds.

**The winning source.** `partial_anchor_cap` means a historical measured record supplied at least this request's input count and the predictor capped the result at input. A retained `input` origin supplied its measured input. An `input_output` origin supplied its input plus indexed output. For `all_local_tokens_matched`, the diagnostic follows the actual longest matching local prefix entry. A token checkpoint can have `source_anchor_value=0` and still identify that entry's producer.

The v1 trace captures the winning entry at lookup. `source_committed_at` dates its producer. `entry_last_written_at` dates the entry's most recent write as seen at `lookup_at`. A later entry write is evidence of a subsequent write to that entry. Equal timestamps establish only timestamp equality. For a partial cap, `measured_anchor_refresh_age_ms_at_lookup` is the producer's existing cache-entry age measurement. Producer and source details can predate the audit window.

| Source status | Evidence preserved |
| --- | --- |
| `available` | The trace directly identifies a retained historical producer and carries its usage and commit time. Shape capture has its own status. |
| `history_evicted` | The winning entry retained its origin and kind. The producer's detailed history was unavailable at diagnostic lookup. Zero defaults for that history are excluded from the report. |
| `origin_unavailable` | The matched entry has no recorded origin. A restored weight is one possible cause. |
| `no_anchor` | The trace identified no winning entry for attribution. |
| `trace_missing` | The exact numeric observation exists without a trace. Its source and basis remain unknown. |

Source attribution comes from the explicit process-local origin in the trace. The report never pairs requests by matching token totals, timestamps, accounts, or fingerprints. Observation IDs are checked internally. Report rows contain no account, key, group, request or observation IDs, model labels, conversation text, or fingerprint/tag values.

**Reading the segment evidence.** `matched_record` is a **1-based canonical tokenizer record**, including control and field-marker records. It identifies the enclosing record for both `record_end` and `token_step`. Delta indexes are **0-based history blocks**. They omit empty controls and field markers and span source input followed by captured source output. A `source_output` sample's index is absolute in that combined history. The two numbering systems cannot be joined numerically.

`shape_status=compared` carries the normalized and raw prefix lower bounds in whole blocks. Here “raw” means canonical decoded JSON before content normalization. `matched_output_blocks` gives the proven normalized overlap into captured output. `output_relation=omitted` applies only at the expected output position. Later occurrences and other turns remain outside that finding. An assistant text prefix witness gives a lower bound in bytes.

An append is known when the normalized comparison proves the whole captured history matched and locates additional current blocks after it. When source output was uncaptured, this comparison covers the captured input. `new_kinds` describes the current suffix starting at the localized difference. A suffix after a replacement can contain reused material. Only a proven append contributes to `hits_with_observed_append_by_kind`. A localized difference, a localized end, and equality of the compared normalized blocks have separate labels. A proven input difference with an unlocalized first block can still have `segment_evidence=indeterminate`.

`truncated` and `middle_unknown` are preserved independently. A prefix commitment can prove an append through a truncated middle while some of the kinds remain unknown. The block examples and assistant byte witnesses give limited evidence at specific positions. `current_not_captured`, `source_not_captured`, or an unavailable source yields unknown append evidence. Missing evidence establishes neither equality nor a content change. These diagnostics explain the local simulation. The upstream provider's cache implementation and the cause of an upstream miss are unobserved.

**Coverage and limits.** Automatic start discovery requires segment sequence one, continuous initial segments and snapshot counts consistent with the physical rows. It looks for a written schema 3 or 4 OpenAI observation with a positive uint64 `shadow_observation_id`. An explicit start can use a retained subset of segments if the writer snapshots still cover the window. The reader checks both time edges, consecutive sequence numbers, at most 120 seconds between adjacent snapshots, monotone cumulative counters, and agreement between `written_events` increments and counts of *all* physical event rows. It accounts for a queued completion by its own time even if written after the end tick. A closing snapshot within 120 seconds of the end must show submissions balanced by writes and losses. The writer samples producer counters separately, so this is observed accounting evidence.

`coverage.before` and `coverage.after` are cumulative writer snapshots. `bracketing_counter_deltas` subtracts them. Queue drops, oversize drops and failed writes are summed in `lost_events_in_snapshot_bracket`. A positive delta limits the count to observed hits. Losses have no recoverable channel, request time, or full-hit classification. Maintenance errors, retention deletions and retained bytes have different units and are shown separately. A zero loss delta applies to that snapshot bracket and this writer. Traffic that never entered the observer is outside its coverage.

The default 512 MiB budget applies independently to on-disk and decompressed input per pass and to optional sanitized detail output. Automatic start discovery reads only through its first qualifying snapshot before the report pass. `--max-mib` accepts 1–5120. The reader streams one segment and one writer-sized line (16 KiB) at a time, with at most 16,384 directory entries, 1,024 segments for the instance, 1,024 channels and a seven-day interval. Detail mode spools only allowlisted output in a temporary file and closes it at exit. Plain segment reads stop at the size observed on opening.

A malformed record, truncated gzip or plain line, duplicate segment, limit violation, contradictory metadata, counter reset, or insufficient time coverage exits nonzero without a partial report. If compression briefly exposes both forms of a segment, retry once rotation finishes. If the closing snapshot is missing, wait for the writer's next snapshot and use the original pinned start. Explicit paths must include the intervening segments and both bracketing snapshots.

```sh
python3 -B -m unittest discover -s deploy/prompt-cache-shadow -p 'test_full_hits.py' -v
```
