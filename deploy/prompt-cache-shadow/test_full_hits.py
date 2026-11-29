"""Synthetic dedicated disk records only. No gateway, network, or third-party packages."""

from contextlib import redirect_stderr, redirect_stdout
from datetime import datetime, timedelta, timezone
import gzip
import io
import json
from pathlib import Path
import tempfile
import unittest

import full_hits as fh


INSTANCE = "0123456789abcdef"
OTHER = "0123456789abcdee"
BASE = datetime(2026, 11, 28, 23, 59, tzinfo=timezone.utc)
SECRET = "PRIVATE-content-session-key"
TAG = "17beef33" * 3
SOURCE_ID = 2**64 - 2
CURRENT_ID = 2**64 - 1


def when(seconds=0, fraction=""):
    return (BASE + timedelta(seconds=seconds)).strftime("%Y-%m-%dT%H:%M:%S") + fraction + "Z"


def event(sec=1, **changes):
    obj = {"time": when(sec), "msg": "prompt_cache.shadow", "component": "service.prompt_cache_shadow",
           "instance_id": INSTANCE, "state_scope": "process", "schema_version": 3, "mode": "observe_only",
           "prediction_basis": "local_prefix_anchors_v3", "platform": "openai", "upstream_channel_id": 7,
           "upstream_cache_known": True, "comparable": True, "skip_reason": "", "decision": "hit",
           "committed": True, "input_tokens": 5000, "simulated_cache_read_tokens": 5000,
           "upstream_cache_read_tokens": 1250, "raw_simulated_cache_read_tokens": 30, "estimated_input_tokens": 50,
           "shadow_observation_id": CURRENT_ID, "measured_prefix_input_tokens": 6300, "measured_anchor_age_ms": 1000,
           "account_id": 988876333, "api_key_id": 988876332, "group_id": 988876331, "request_id": SECRET,
           "model": SECRET, "prefix_fingerprint": TAG, "routing_fingerprint": TAG}
    obj.update(changes)
    return obj


def event_v4(sec=1, **changes):
    obj = event(sec, schema_version=4, request_complete=True, simulation_algorithm="anchor_latest_v1",
                prediction_basis="anchor_latest_v1", simulation_known=True, simulated_cache_read_tokens=250,
                legacy_prediction_basis="local_prefix_anchors_v3", legacy_decision="hit", legacy_comparable=True,
                legacy_simulated_cache_read_tokens=5000, legacy_raw_simulated_cache_read_tokens=30,
                legacy_measured_prefix_input_tokens=6300, legacy_measured_anchor_age_ms=17)
    for key in ("raw_simulated_cache_read_tokens", "measured_prefix_input_tokens", "measured_anchor_age_ms"):
        del obj[key]
    obj.update(changes)
    return obj


def snapshot(sec, sequence, written, **changes):
    counters = {k: 0 for k in fh.COUNTERS}
    counters.update(written_events=written, retained_bytes=50000, retention_shortened=False, oldest_segment_time="")
    counters.update(changes)
    if "submitted_events" not in changes:
        counters["submitted_events"] = counters["written_events"] + sum(counters[k] for k in fh.LOSSES)
    return {"time": when(sec), "msg": "prompt_cache.shadow_stats", "component": "service.prompt_cache_shadow",
            "schema_version": 1, "instance_id": INSTANCE, "state_scope": "process", "sequence": sequence,
            "final": False, "logging": counters}


def delta(**changes):
    obj = {"source_input_blocks": 2, "source_output_blocks": 1, "current_blocks": 4,
           "known_prefix_blocks": 3, "raw_prefix_blocks": 1, "matched_output_blocks": 1,
           "input_relation": "extended", "output_relation": "appended", "prefix_kinds": ["assistant", "user"],
           "new_kinds": ["tool_result", "text"], "truncated": False, "middle_unknown": False,
           "first_divergence": {"index": 3, "section": "append", "source_kinds": [], "current_kinds": ["tool_result"]},
           "first_raw_divergence": {"index": 1, "section": "input", "source_kinds": ["assistant"],
                                    "current_kinds": ["assistant"], "assistant_prefix_bytes_at_least": 16},
           "blocks": [{"side": "source_output", "index": 2, "type": "message", "role": "assistant",
                       "raw_tag": TAG, "normalized_tag": TAG, "raw_bytes": 42, "extra": SECRET}]}
    obj.update(changes)
    return obj


def trace(**changes):
    obj = {"version": 1, "basis": "partial_anchor_cap", "source_status": "available", "source_kind": "input_output",
           "shape_status": "compared", "source_observation_id": SOURCE_ID, "match_boundary": "record_end",
           "matched_record": 6, "matched_local_tokens": 27, "match_store": "protected", "match_fingerprint": TAG,
           "source_committed_at": when(-3600), "entry_last_written_at": when(-4), "lookup_at": when(-3),
           "source_input_tokens": 6100, "source_output_tokens": 200, "source_anchor_value": 6300,
           "source_opaque_blocks": 1, "source_output_indexed": True, "delta": delta(), "extra": SECRET}
    obj.update(changes)
    return obj


def unavailable(status):
    t = trace(source_status=status, shape_status="unavailable", source_input_tokens=0, source_output_tokens=0,
              source_opaque_blocks=0, source_output_indexed=False)
    for key in ("source_committed_at", "delta"):
        del t[key]
    if status != "history_evicted":
        del t["source_kind"], t["source_observation_id"]
    if status == "no_anchor":
        del t["match_store"], t["match_boundary"], t["entry_last_written_at"]
        t.update(matched_record=0, matched_local_tokens=0, source_anchor_value=0)
    return t


def lines(records):
    return b"".join(json.dumps(r, separators=(",", ":")).encode() + b"\n" for r in records)


def segment(root, n, sec, data, instance=INSTANCE, compressed=False):
    stamp = (BASE + timedelta(seconds=sec)).strftime("%Y%m%dT%H%M%S.000000000Z")
    p = root / ("shadow-%s-%s-%06d.jsonl%s" % (stamp, instance, n, ".gz" if compressed else ""))
    raw = data if isinstance(data, bytes) else lines(data)
    p.write_bytes(gzip.compress(raw) if compressed else raw)
    return p


def cli(args):
    out, err = io.StringIO(), io.StringIO()
    with redirect_stdout(out), redirect_stderr(err):
        rc = fh.main(["--instance", INSTANCE, *args])
    return rc, out.getvalue(), err.getvalue()


class FullHitTests(unittest.TestCase):
    def run_records(self, records, extra=(), valid=True):
        with tempfile.TemporaryDirectory() as directory:
            path = segment(Path(directory), 1, -60, records)
            rc, out, err = cli(["--start", when(), "--end", when(120), "--details", *extra, str(path)])
        if valid:
            self.assertEqual((rc, err), (0, ""), err)
            return json.loads(out)
        self.assertEqual(rc, 1)
        self.assertEqual(out, "")
        self.assertNotIn(SECRET, err)
        return err

    def test_v4_automatic_window_and_mixed_legacy_full_hit_population(self):
        unknown = event_v4(1, simulation_known=False, comparable=False, skip_reason="simulation_unknown",
                           simulated_cache_read_tokens=None, upstream_cache_read_tokens=0, legacy_full_hit_trace=trace())
        primary_full = event_v4(2, simulated_cache_read_tokens=5000, legacy_simulated_cache_read_tokens=250)
        missing_trace = event_v4(3, full_hit_trace=trace())  # An unprefixed trace cannot supply v4 legacy evidence.
        skipped = event_v4(4, request_complete=False, comparable=False, legacy_comparable=False,
                           committed=False, skip_reason="incomplete_request")
        old = event(5, simulated_cache_read_tokens=1000)
        rows = [event_v4(-2), snapshot(0, 1, 1), unknown, primary_full, missing_trace, skipped, old,
                snapshot(120, 2, 6)]
        with tempfile.TemporaryDirectory() as directory:
            p = segment(Path(directory), 1, -60, rows, compressed=True)
            rc, out, err = cli(["--end", when(120), "--details", str(p)])
        self.assertEqual((rc, err), (0, ""))
        result = json.loads(out)
        summary = result["summary"]
        self.assertEqual(summary["start_inclusive"], when())
        self.assertEqual(summary["diagnostic"], "legacy_full_hit_source")
        self.assertEqual(summary["prediction_basis"], "local_prefix_anchors_v3")
        for cohort in (summary["overall"], summary["channels"][0]):
            self.assertEqual(cohort["full_hit_share_of_comparable"], {"numerator": 2, "denominator": 4})
            self.assertEqual(cohort["comparable_simulated_token_rate"], {"numerator": 11250, "denominator": 20000})
            self.assertEqual(cohort["incomparable"], 1)
        hit, missing = result["hits"]
        self.assertEqual((hit["time"], hit["prediction_basis"], hit["observation_schema_version"]),
                         (when(1), "local_prefix_anchors_v3", 4))
        self.assertEqual((hit["simulated_cache_read_tokens"], hit["raw_simulated_cache_read_tokens"],
                          hit["upstream_cache_read_tokens"], hit["measured_anchor_refresh_age_ms_at_lookup"]),
                         (5000, 30, 0, 17))
        self.assertEqual((hit["source_status"], missing["source_status"]), ("available", "trace_missing"))
        self.assertEqual(missing["time"], when(3))

    def test_v4_rejects_invalid_legacy_evidence_even_with_valid_primary_values(self):
        traced = event_v4(legacy_full_hit_trace=trace(), simulated_cache_read_tokens=5000,
                          raw_simulated_cache_read_tokens=30, measured_prefix_input_tokens=6300)
        bad = [traced | change for change in (
            {"legacy_prediction_basis": "anchor_latest_v1"}, {"request_complete": False},
            {"legacy_comparable": False}, {"legacy_simulated_cache_read_tokens": 4999},
            {"legacy_measured_prefix_input_tokens": 1}, {"skip_reason": "incomplete_request"},
        )]
        for missing in ("legacy_comparable", "legacy_simulated_cache_read_tokens", "legacy_raw_simulated_cache_read_tokens"):
            bad.append({k: v for k, v in traced.items() if k != missing})
        for index, row in enumerate(bad):
            with self.subTest(index=index):
                self.run_records([snapshot(0, 1, 0), row, snapshot(120, 2, 1)], valid=False)

    def test_two_hour_automatic_start_mixed_segments_scope_and_exact_counter_math(self):
        big = 2**62
        legacy = event(-76)
        del legacy["shadow_observation_id"]
        first = [legacy, snapshot(-70, 1, 1), event(-12), snapshot(0, 2, 2, queue_dropped_events=4),
                 event(0, full_hit_trace=trace(), upstream_cache_read_tokens=0),
                 event(50, platform="anthropic"), event(55, comparable=False, upstream_cache_known=False,
                                                       upstream_cache_read_tokens=None, skip_reason="upstream_cache_unknown"),
                 snapshot(60, 3, 5, queue_dropped_events=4)]
        last = [event(60, input_tokens=big, simulated_cache_read_tokens=big,
                      upstream_cache_read_tokens=big-1, upstream_channel_id=11),
                event(80, input_tokens=big, simulated_cache_read_tokens=big-1, raw_simulated_cache_read_tokens=big,
                      upstream_cache_read_tokens=big, upstream_cache_hit_rate=1.0, simulated_cache_hit_rate=1.0)]
        last += [snapshot(sec, sec//60+2, 7, queue_dropped_events=4) for sec in range(120, 7200, 60)]
        last += [event(time=when(7199, ".999999999"), upstream_cache_read_tokens=5000),
                 event(time=when(7199, ".999999998"), comparable=False, committed=False, skip_reason="incomplete_request"),
                 event(7200), snapshot(7200, 122, 10, queue_dropped_events=4)]
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            a = segment(root, 1, -90, first, compressed=True)
            b = segment(root, 2, 60, last)
            segment(root, 1, -90, b"not even JSON", instance=OTHER)
            (root / "state").mkdir()
            (root / "docker.json").write_text(SECRET)
            rc, out, err = cli(["--log-dir", directory, "--details"])
            self.assertEqual((rc, err), (0, ""), err)
            self.assertEqual(cli(["--details", str(b), str(a)])[1], out)
        summary = json.loads(out)["summary"]
        self.assertEqual((summary["start_inclusive"], summary["end_exclusive"]), (when(), when(7200)))
        self.assertEqual(summary["other_platform_observations"], 1)
        self.assertEqual(summary["coverage"]["snapshot_count"], 121)
        self.assertEqual(summary["coverage"]["lost_events_in_snapshot_bracket"], 0)
        s = summary["overall"]
        self.assertEqual((s["openai_observations"], s["comparable_completed"], s["exact_simulated_full_hits"]), (6, 4, 3))
        self.assertEqual(s["full_hit_share_of_comparable"], {"numerator": 3, "denominator": 4})
        self.assertEqual(s["full_hits_upstream_token_rate"], {"numerator": big+4999, "denominator": big+10000})
        self.assertEqual(s["full_hits_upstream_requests"], {"zero": 1, "partial": 1, "full": 1})
        self.assertEqual(s["full_hits_upstream_rate_histogram"], {"zero": 1, "partial_99_to_below_100": 1, "full": 1})
        self.assertEqual([(c["upstream_channel_id"], c["exact_simulated_full_hits"]) for c in summary["channels"]],
                         [(7, 2), (11, 1)])
        for private in (SECRET, TAG, "98887633", str(SOURCE_ID), str(CURRENT_ID), "account_id", "request_id",
                        "api_key_id", "group_id", "raw_tag", "normalized_tag", "fingerprint", "shadow_observation_id"):
            self.assertNotIn(private, out)

    def test_producer_and_refresh_are_separate_token_checkpoint_is_real_local_win(self):
        t = trace(basis="all_local_tokens_matched", source_kind="input", source_anchor_value=0,
                  match_store="account", match_boundary="token_step", matched_record=4, matched_local_tokens=50)
        result = self.run_records([snapshot(0, 3, 2), event(full_hit_trace=trace()),
                                   event(2, raw_simulated_cache_read_tokens=50, full_hit_trace=t), snapshot(120, 4, 4)])
        partial, local = result["hits"]
        self.assertEqual((partial["source_input_tokens"], partial["source_output_tokens"], partial["source_anchor_value"]),
                         (6100, 200, 6300))
        self.assertEqual((partial["source_committed_at"], partial["entry_last_written_at"], partial["lookup_at"]),
                         (when(-3600), when(-4), when(-3)))
        self.assertEqual(partial["measured_anchor_refresh_age_ms_at_lookup"], 1000)
        self.assertEqual(partial["entry_write_vs_producer"], "later_than_commit")
        self.assertEqual((local["matched_record"], local["match_boundary"], local["source_anchor_value"]), (4, "token_step", 0))
        self.assertNotIn("measured_anchor_refresh_age_ms_at_lookup", local)
        self.assertEqual(partial["matched_record"], 6)
        self.assertEqual(partial["delta"]["first_divergence"]["index"], 3)
        self.assertEqual(partial["delta"]["first_raw_divergence"]["index"], 1)
        self.assertEqual(local["raw_simulated_cache_read_tokens"], 50)
        self.assertEqual(local["input_tokens"], 5000)
        self.assertEqual(result["summary"]["overall"]["full_hits_by"]["source_kind"], {"input_output": 1, "input": 1})

    def test_missing_evicted_and_uncaptured_sources_preserve_all_hits(self):
        rows = [event(5), *(event(6, full_hit_trace=unavailable(s)) for s in ("history_evicted", "origin_unavailable", "no_anchor"))]
        for status in ("source_not_captured", "current_not_captured"):
            t = trace(shape_status=status, source_kind="input", source_input_tokens=6300)
            del t["delta"]
            rows.append(event(7, full_hit_trace=t))
        result = self.run_records([snapshot(0, 1, 0), *rows, snapshot(120, 2, len(rows))])
        hits = result["hits"]
        self.assertEqual([h["source_status"] for h in hits],
                         ["trace_missing", "history_evicted", "origin_unavailable", "no_anchor", "available", "available"])
        self.assertEqual(hits[1]["source_kind"], "input_output")
        self.assertIsNone(hits[2]["source_kind"])
        for hit in hits[:4]:
            self.assertNotIn("source_input_tokens", hit)
            self.assertNotIn("source_committed_at", hit)
        for hit in hits:
            self.assertEqual(hit["segment_evidence"], "indeterminate")
            self.assertNotIn("delta", hit)

    def test_coverage_is_disk_order_even_when_queue_runs_past_end(self):
        # A submitted event just before end is still queued at the end tick.
        data = [snapshot(-1, 10, 18, queue_dropped_events=7, retained_bytes=800),
                event(45), snapshot(60, 11, 19, queue_dropped_events=8, retained_bytes=50),
                snapshot(120, 12, 19, queue_dropped_events=9, submitted_events=29),
                event(time=when(119, ".999999999")), snapshot(180, 13, 20, queue_dropped_events=9)]
        result = self.run_records(data)["summary"]
        self.assertEqual(result["overall"]["exact_simulated_full_hits"], 2)
        c = result["coverage"]
        self.assertEqual(c["after"]["time"], when(180))
        self.assertEqual(c["bracketing_counter_deltas"]["queue_dropped_events"], 2)
        self.assertEqual(c["lost_events_in_snapshot_bracket"], 2)

    def test_invalid_coverage_has_no_partial_output(self):
        for reason, data in (
            ("before start", [event(1), snapshot(120, 3, 1)]),
            ("at or after end", [snapshot(0, 1, 0), event(1), snapshot(60, 2, 1)]),
            ("counter decreased", [snapshot(0, 1, 0), snapshot(60, 2, 0, queue_dropped_events=4),
                                   snapshot(120, 3, 0, queue_dropped_events=2)]),
            ("time or sequence gap", [snapshot(0, 1, 0), snapshot(121, 2, 0)]),
            ("time or sequence gap", [snapshot(0, 1, 0), snapshot(60, 3, 0), snapshot(120, 4, 0)]),
            ("written_events delta", [snapshot(0, 1, 0), event(2), snapshot(120, 2, 2)]),
            ("balanced", [snapshot(0, 1, 0), snapshot(120, 2, 0, submitted_events=1)]),
            ("after balanced", [snapshot(0, 1, 0), snapshot(120, 2, 0), event(119)]),
            ("repeated, reversed", [snapshot(0, 1, 0), snapshot(60, 2, 0), snapshot(59, 3, 0)]),
        ):
            with self.subTest(reason=reason):
                self.assertIn(reason, self.run_records(data, valid=False))

    def test_known_partial_and_truncated_shapes_do_not_label_suffix_as_changed(self):
        uncertain = delta(known_prefix_blocks=1, raw_prefix_blocks=1, matched_output_blocks=0,
                          input_relation="changed", output_relation="unknown", new_kinds=["unknown"],
                          truncated=True, middle_unknown=True)
        del uncertain["first_divergence"], uncertain["first_raw_divergence"]
        omitted = delta(known_prefix_blocks=2, matched_output_blocks=0, output_relation="omitted",
                        first_divergence={"index": 2, "section": "output", "source_kinds": ["assistant"],
                                          "current_kinds": ["user"]}, new_kinds=["user", "tool_result"])
        appended = delta(new_kinds=["tool_result", "unknown"], truncated=True, middle_unknown=True)
        data = [event(i, full_hit_trace=trace(delta=d)) for i, d in enumerate((uncertain, omitted, appended), 1)]
        result = self.run_records([snapshot(0, 1, 0), *data, snapshot(120, 2, 3)])
        self.assertEqual([r["segment_evidence"] for r in result["hits"]], ["indeterminate", "localized_difference", "append_known"])
        s = result["summary"]["overall"]
        self.assertEqual(s["hits_with_observed_append_by_kind"], {"tool_result": 1})
        self.assertEqual(s["compared_shapes_by"]["middle_unknown"], {"false": 1, "true": 2})
        self.assertEqual(s["compared_shapes_by"]["output_relation"], {"unknown": 1, "omitted": 1, "appended": 1})

    def test_noncomparable_is_not_a_zero_comparator_and_empty_rate_is_null(self):
        ineligible = event(10, decision="skipped", skip_reason=SECRET, comparable=False, upstream_cache_known=False,
                           committed=False, input_tokens=None, upstream_cache_read_tokens=None, simulated_cache_read_tokens=None)
        report = self.run_records([snapshot(0, 1, 0), ineligible, snapshot(120, 2, 1)])
        self.assertEqual(report["hits"], [])
        summary = report["summary"]["overall"]
        self.assertEqual((summary["openai_observations"], summary["comparable_completed"]), (1, 0))
        self.assertIsNone(summary["comparable_upstream_token_rate"])
        self.assertIsNone(summary["full_hit_share_of_comparable"])

    def test_invalid_metadata_rejected_without_echoing_content(self):
        bad = [event(schema_version=True), event(upstream_cache_known=False), event(input_tokens=0),
               event(upstream_cache_read_tokens=None), event(upstream_cache_read_tokens=-1), event(comparable=1),
               event(upstream_cache_read_tokens=True), event(upstream_cache_read_tokens=5001), event(skip_reason=SECRET),
               event(instance_id=OTHER), {"log": event()}, event(upstream_channel_id=SECRET),
               event(full_hit_trace=trace(source_observation_id=2**64)), event(full_hit_trace=trace(source_observation_id=True)),
               event(full_hit_trace=trace(source_observation_id=CURRENT_ID)), event(full_hit_trace=trace(match_boundary="token_step")),
               event(full_hit_trace=trace(version=2)), event(full_hit_trace=trace(shape_status="source_not_captured")),
               event(full_hit_trace=trace(entry_last_written_at=when(-4000))), event(full_hit_trace=trace(delta=delta(new_kinds=[SECRET]))),
               event(full_hit_trace=trace(delta=delta(input_relation=SECRET))), event(full_hit_trace=trace(delta=delta(raw_prefix_blocks=88))),
               event(full_hit_trace=trace(delta=delta(input_relation="unavailable"))),
               event(full_hit_trace=trace(delta=delta(output_relation="omitted"))),
               event(full_hit_trace=trace(delta=delta(blocks=[{"side": SECRET}]))),
               event(full_hit_trace=trace(delta=delta(truncated="true"))), event(time=when().replace("Z", ""))]
        missing = event()
        del missing["upstream_cache_read_tokens"]
        bad.append(missing)
        for index, row in enumerate(bad):
            with self.subTest(index=index):
                self.run_records([snapshot(0, 1, 0), event(1), row, snapshot(120, 2, 2)], valid=False)

    def test_nanosecond_offsets_and_empty_interval(self):
        rows = [snapshot(-1, 1, 0), event(time=when(0, ".000000001")),
                event(time="2026-11-29T07:59:00.000000002+08:00"),
                event(time=when(0, ".000000003")), snapshot(1, 2, 3)]
        result = self.run_records(rows, ["--start", when(0, ".000000002"), "--end", when(0, ".000000003")])
        self.assertEqual([h["time"] for h in result["hits"]], [when(0, ".000000002")])
        for start, end in ((when(), when()), (when(2), when(1)), ("2026-11-29T07:59:00+08:00", when(120)),
                           ("2026-11-28", when()), (when(0, ".1234567890"), when(120))):
            with self.subTest(start=start):
                self.run_records(rows, ["--start", start, "--end", end], valid=False)

    def test_strict_segment_sources_rotation_bounds_and_partial_lines(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            args = ["--start", when(), "--end", when(120)]
            a = segment(root, 1, -60, [snapshot(0, 1, 0)])
            b = segment(root, 3, 60, [snapshot(120, 2, 0)])
            alias = root / (a.name + ".gz")
            for paths, reason in (([a, b], "missing dedicated"), ([a, a], "duplicate segment"),
                                  ([root/"docker.json"], "segment name"), ([alias], "file I/O")):
                rc, out, err = cli([*args, *map(str, paths)])
                self.assertEqual((rc, out), (1, ""))
                self.assertIn(reason, err)
            b.unlink()
            alias.symlink_to(a)
            self.assertIn("file I/O", cli([*args, str(alias)])[2])
            self.assertIn("duplicate segment", cli([*args, "--log-dir", directory])[2])
            alias.unlink()
            for raw in (lines([snapshot(0, 1, 0)])[:-1], b"x" * (fh.LINE_BYTES + 1) + b"\n", b"\n",
                        b'{"time":1,"time":2}\n', b"[]" + b"\n"):
                a.write_bytes(raw)
                rc, out, err = cli([*args, str(a)])
                self.assertEqual((rc, out), (1, ""))
                self.assertIn("segment 1 line 1", err)
            a.unlink()
            gz = segment(root, 1, -60, [snapshot(0, 1, 0), snapshot(120, 2, 0)], compressed=True)
            gz.write_bytes(gz.read_bytes()[:-5])
            self.assertIn("gzip integrity", cli([*args, str(gz)])[2])
            segment(root, 1, -60, lines([event(-1)]) * 1800, compressed=True)
            self.assertIn("uncompressed byte budget", cli([*args, "--max-mib", "1", str(gz)])[2])

    def test_auto_start_needs_new_instrumentation_and_complete_initial_history(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            old = event(-20)
            del old["shadow_observation_id"]
            p = segment(root, 1, -60, [old, snapshot(0, 1, 1)])
            self.assertIn("after a new shadow observation", cli([str(p)])[2])
            p = segment(root, 1, -60, [event(-20), snapshot(0, 2, 9)])
            self.assertIn("incomplete instance history", cli([str(p)])[2])
            p.rename(root/p.name.replace("000001.jsonl", "000003.jsonl"))
            self.assertIn("from sequence one", cli(["--log-dir", directory])[2])


if __name__ == "__main__":
    unittest.main()
