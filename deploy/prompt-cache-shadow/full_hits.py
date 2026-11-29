#!/usr/bin/env python3
"""Diagnose exact full hits of the legacy local_prefix_anchors_v3 predictor in schema 3/4 disk logs."""

import argparse
from collections import Counter
from contextlib import ExitStack
from dataclasses import dataclass
from datetime import datetime, timedelta
import gzip
import json
import math
import os
from pathlib import Path
import re
import stat
import sys
import tempfile
import zlib

from analyze import COMPONENT, DECISIONS, EVENT_NAME, MAX_TOKEN_COUNT, PREDICTION_BASES, STATS_NAME, bounded_int


NS = 10**9
EPOCH = datetime(1970, 1, 1)
UINT64 = 2**64 - 1
LINE_BYTES = 16 * 1024       # maxLogEventBytes in observer_log.go, including newline
MAX_DIR_ENTRIES = 16384
MAX_SEGMENTS = 1024
MAX_CHANNELS = 1024
MAX_GAP = 120 * NS           # production writes a snapshot every minute
INSTANCE = re.compile(r"[0-9a-f]{16}")
SEGMENT = re.compile(r"shadow-([0-9]{8}T[0-9]{6})\.([0-9]{9})Z-([a-f0-9]{16})-([0-9]{6,20})\.jsonl(\.gz)?")
STAMP = re.compile(r"([0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2})(?:\.([0-9]{1,9}))?(Z|[+-][0-9]{2}:[0-9]{2})")
COUNTERS = ("submitted_events", "written_events", "queue_dropped_events", "oversize_dropped_events",
            "write_failed_events", "maintenance_errors", "capacity_deleted_files", "age_deleted_files")
LOSSES = ("queue_dropped_events", "oversize_dropped_events", "write_failed_events")


class ReportError(ValueError):
    """Only fixed messages and validated numeric positions may reach stderr."""


def require(test, message):
    if not test:
        raise ReportError(message)


def integer(obj, key, minimum=0, maximum=MAX_TOKEN_COUNT):
    value = obj.get(key)
    require(type(value) is int and minimum <= value <= maximum, "invalid or missing " + key)
    return value


def flag(obj, key):
    value = obj.get(key)
    require(type(value) is bool, "invalid or missing " + key)
    return value


def choice(obj, key, allowed):
    value = obj.get(key)
    require(isinstance(value, str) and value in allowed, "invalid or missing " + key)
    return value


def observation_schema(obj):
    version = integer(obj, "schema_version")
    require(version in (3, 4) and obj.get("mode") == "observe_only"
            and obj.get("prediction_basis") == PREDICTION_BASES[version],
            "unsupported observation schema, basis, or mode")
    if version == 4:
        require(obj.get("legacy_prediction_basis") == PREDICTION_BASES[3], "unsupported legacy prediction basis")
    return version


def legacy_comparison(obj):
    """Project a schema 4 observation onto exactly the fields used by the v3 diagnostic."""
    shared = ("shadow_observation_id", "input_tokens", "upstream_cache_known", "upstream_cache_read_tokens",
              "estimated_input_tokens", "committed", "skip_reason")
    row = {key: obj[key] for key in shared if key in obj}
    for key in ("comparable", "decision", "simulated_cache_read_tokens", "raw_simulated_cache_read_tokens",
                "full_hit_trace", "measured_prefix_input_tokens", "measured_anchor_age_ms"):
        if "legacy_" + key in obj:
            row[key] = obj["legacy_" + key]
    if flag(row, "comparable"):
        require(flag(obj, "request_complete"), "declared legacy comparable without a completed request")
        if row.get("skip_reason") == "simulation_unknown":
            require(not flag(obj, "comparable") and not flag(obj, "simulation_known"),
                    "primary simulation_unknown disagrees with primary comparison flags")
            row["skip_reason"] = ""  # Only the primary prediction was skipped.
    return row


def instant(value, utc_only=False):
    m = STAMP.fullmatch(value) if isinstance(value, str) else None
    require(m is not None, "expected RFC3339 time with explicit offset and at most nine fractional digits")
    zone = m[3]
    require(not utc_only or zone in ("Z", "+00:00"), "expected a UTC timestamp")
    try:
        dt = datetime.fromisoformat(m[1])
        if zone != "Z":
            hours, minutes = int(zone[1:3]), int(zone[4:])
            require(hours <= 23 and minutes <= 59, "invalid timestamp offset")
            dt -= timedelta(minutes=(hours * 60 + minutes) * (1 if zone[0] == "+" else -1))
    except (ValueError, OverflowError):
        raise ReportError("invalid calendar date or timestamp offset") from None
    diff = dt - EPOCH
    return (diff.days * 86400 + diff.seconds) * NS + int((m[2] or "").ljust(9, "0"))


def utc(ns):
    sec, fraction = divmod(ns, NS)
    stamp = (EPOCH + timedelta(seconds=sec)).isoformat(timespec="seconds")
    return stamp + (("." + ("%09d" % fraction).rstrip("0")) if fraction else "") + "Z"


def unique_object(pairs):
    obj = dict(pairs)
    require(len(obj) == len(pairs), "duplicate JSON field")
    return obj


def finite(value):
    number = float(value)
    require(math.isfinite(number), "non-finite JSON number")
    return number


def decode(line):
    try:
        obj = json.loads(line.decode("utf-8"), object_pairs_hook=unique_object, parse_int=bounded_int,
                         parse_float=finite, parse_constant=finite)
    except (ValueError, RecursionError):
        raise ReportError("invalid, duplicate, or excessively nested JSON") from None
    require(isinstance(obj, dict) and obj.get("component") == COMPONENT
            and obj.get("state_scope") == "process" and obj.get("msg") in (EVENT_NAME, STATS_NAME),
            "expected a top-level dedicated shadow event or writer snapshot")
    return obj


@dataclass(frozen=True)
class Window:
    instance: str
    start: int
    end: int

    @classmethod
    def parse(cls, instance, start, end=None):
        require(isinstance(instance, str) and INSTANCE.fullmatch(instance), "expected 16 lowercase hex digits for instance")
        start = instant(start, utc_only=True)
        end = instant(end, utc_only=True) if end is not None else start + 7200 * NS
        require(start < end <= start + 7 * 86400 * NS, "window must be positive and at most seven days")
        try:
            utc(end)
        except OverflowError:
            raise ReportError("window exceeds supported calendar") from None
        return cls(instance, start, end)


@dataclass(frozen=True)
class Segment:
    number: int
    opened: int
    path: Path
    compressed: bool


def list_segments(instance, directory, paths=()):
    require(isinstance(instance, str) and INSTANCE.fullmatch(instance), "expected 16 lowercase hex digits for instance")
    require(bool(directory) != bool(paths), "supply one log directory or explicit segment paths")
    found = []

    def candidate(path, explicit):
        m = SEGMENT.fullmatch(path.name)
        if not m or m[3] != instance:
            require(not explicit, "segment name or instance does not match the dedicated writer")
            return
        number = int(m[4])
        require(0 < number <= UINT64 and m[4] == "%06d" % number, "invalid segment sequence number")
        s = m[1]
        opened = instant(f"{s[:4]}-{s[4:6]}-{s[6:11]}:{s[11:13]}:{s[13:15]}.{m[2]}Z")
        found.append(Segment(number, opened, path, bool(m[5])))
        require(len(found) <= MAX_SEGMENTS, "too many segments for the selected instance")

    if directory:
        with os.scandir(directory) as entries:
            for count, entry in enumerate(entries, 1):
                require(count <= MAX_DIR_ENTRIES, "log directory entry limit exceeded")
                candidate(Path(entry.path), False)
    else:
        for path in paths:
            candidate(Path(path), True)

    found.sort(key=lambda segment: segment.number)
    for prev, cur in zip(found, found[1:]):
        require(cur.number != prev.number, "duplicate segment sequence (possibly both gzip and plain); retry after rotation")
        require(cur.opened >= prev.opened, "segment opening times run backwards")
    require(found, "no dedicated segments for the pinned instance")
    return found


def select_segments(window, found):
    # File timestamps select a conservative read bracket. Only event times select hits.
    # Include the segment already open before the earliest possible baseline.
    first = max((i for i, seg in enumerate(found) if seg.opened <= window.start - MAX_GAP), default=0)
    chosen = [seg for seg in found[first:] if seg.opened <= window.end + MAX_GAP]
    require(chosen, "no matching segments cover the requested window")
    for prev, cur in zip(chosen, chosen[1:]):
        require(cur.number == prev.number + 1, "missing dedicated disk segment")
    return chosen


@dataclass(frozen=True)
class Snapshot:
    time: int
    sequence: int
    final: bool
    counters: dict
    retention_shortened: bool
    retained_bytes: int
    oldest: str
    rows: int

    @classmethod
    def parse(cls, obj, time, rows):
        require(integer(obj, "schema_version") == 1, "unsupported writer snapshot schema")
        logging = obj.get("logging")
        require(isinstance(logging, dict), "missing logging counters")
        counters = {key: integer(logging, key, maximum=UINT64) for key in COUNTERS}
        require(counters["written_events"] + counters["write_failed_events"] <= counters["submitted_events"],
                "writer accounted for more writes than submissions")
        oldest = logging.get("oldest_segment_time")
        if oldest != "":
            oldest = utc(instant(oldest, utc_only=True))
        snap = cls(time, integer(obj, "sequence", 1, UINT64), flag(obj, "final"), counters,
                   flag(logging, "retention_shortened"), integer(logging, "retained_bytes"), oldest, rows)
        require(snap.outstanding() >= 0, "writer snapshot outcomes exceed submissions")
        require(not snap.final or snap.outstanding() == 0, "unbalanced final writer counters")
        return snap

    def outstanding(self):
        c = self.counters
        return c["submitted_events"] - c["written_events"] - sum(c[key] for key in LOSSES)

    def public(self):
        return {"time": utc(self.time), "sequence": self.sequence, "final": self.final,
                **self.counters, "retention_shortened": self.retention_shortened,
                "retained_bytes": self.retained_bytes, "oldest_segment_time": self.oldest or None}


class Coverage:
    def __init__(self, window):
        self.window = window
        self.first = self.last = self.previous = None
        self.rows = self.max_gap = 0

    def snapshot(self, obj, time):
        cur = Snapshot.parse(obj, time, self.rows)
        prev = self.previous
        if prev:
            require(not prev.final and cur.time > prev.time and cur.sequence > prev.sequence,
                    "writer snapshots repeated, reversed, or continued after final")
        self.previous = cur
        if time <= self.window.start:
            self.first = cur
            return
        if self.last:
            return
        require(self.first is not None, "missing writer snapshot at or before start")
        gap = time - prev.time
        require(gap <= MAX_GAP and cur.sequence == prev.sequence + 1, "writer snapshot time or sequence gap")
        require(all(cur.counters[k] >= prev.counters[k] for k in COUNTERS), "cumulative writer counter decreased")
        require(cur.counters["written_events"] - prev.counters["written_events"] == cur.rows - prev.rows,
                "written_events delta does not match the number of disk event rows")
        self.max_gap = max(self.max_gap, gap)
        if time >= self.window.end:
            require(time - self.window.end <= MAX_GAP, "no settled writer snapshot close enough to end")
            # Producer atomics are sampled separately. Wait for an observed balanced
            # snapshot; a nonempty queue at the first post-end tick can contain window events.
            if cur.outstanding() == 0:
                self.last = cur

    def report(self):
        require(self.first is not None, "missing writer snapshot at or before start")
        require(self.last is not None, "missing balanced writer snapshot at or after end")
        delta = {k: self.last.counters[k] - self.first.counters[k] for k in COUNTERS}
        lost = sum(delta[k] for k in LOSSES)
        return {"before": self.first.public(), "after": self.last.public(),
                "snapshot_count": self.last.sequence - self.first.sequence + 1,
                "max_snapshot_gap_ns": self.max_gap, "bracketing_counter_deltas": delta,
                "lost_events_in_snapshot_bracket": lost,
                "loss_evidence": "writer_losses_in_bracket" if lost else "no_loss_counter_increment_in_bracket"}


KINDS = ("controls", "tools", "instructions", "system", "developer", "user", "assistant", "tool_call",
         "tool_result", "reasoning", "compaction", "opaque", "text", "other", "unknown")
BLOCK_TYPES = ("string", "array", "object", "other", "controls", "tools", "message", "text", "input_text",
               "output_text", "summary_text", "refusal", "reasoning", "thinking", "redacted_thinking",
               "compaction", "function_call", "function_call_output", "custom_tool_call", "custom_tool_call_output",
               "tool_use", "tool_result", "server_tool_use")


def kinds(obj, name):
    values = obj.get(name)
    require(isinstance(values, list) and len(values) <= len(KINDS)
            and all(isinstance(v, str) and v in KINDS for v in values) and len(set(values)) == len(values),
            "invalid segment kinds in " + name)
    return values


def segment_delta(obj):
    require(isinstance(obj, dict), "compared shape lacks delta object")
    delta = {k: integer(obj, k) for k in ("source_input_blocks", "source_output_blocks", "current_blocks",
                                          "known_prefix_blocks", "raw_prefix_blocks", "matched_output_blocks")}
    inputs, outputs, current = (delta[k] for k in ("source_input_blocks", "source_output_blocks", "current_blocks"))
    history = inputs + outputs
    overlap = min(history, current)
    prefix = delta["known_prefix_blocks"]
    require(prefix <= overlap and delta["raw_prefix_blocks"] <= overlap
            and delta["matched_output_blocks"] == max(0, prefix - inputs), "impossible delta prefix bounds")
    delta.update(input_relation=choice(obj, "input_relation", ("unavailable", "unknown", "changed", "extended", "shortened", "equal")),
                 output_relation=choice(obj, "output_relation", ("unavailable", "unknown", "omitted", "equal", "appended", "partial", "replaced")),
                 prefix_kinds=kinds(obj, "prefix_kinds"), new_kinds=kinds(obj, "new_kinds"),
                 truncated=flag(obj, "truncated"), middle_unknown=flag(obj, "middle_unknown"))
    relation = delta["input_relation"]
    if relation in ("equal", "extended", "shortened"):
        length_relation = "equal" if inputs == current else "extended" if current > inputs else "shortened"
        require(relation == length_relation and prefix >= min(inputs, current), "input relation disagrees with block counts")
    elif relation == "unavailable":
        require(prefix == delta["raw_prefix_blocks"] == 0 and delta["output_relation"] == "unavailable"
                and not delta["prefix_kinds"] and not delta["new_kinds"]
                and "first_divergence" not in obj and "first_raw_divergence" not in obj,
                "unavailable comparison contains prefix or divergence evidence")
    else:
        require(prefix < min(inputs, current), "input relation contradicts proven prefix")
    if delta["output_relation"] in ("equal", "appended"):
        require(outputs > 0 and prefix == history and (current == history) == (delta["output_relation"] == "equal"),
                "output relation disagrees with block counts")
    if outputs and prefix == history and relation != "unavailable":
        require(delta["output_relation"] == ("equal" if current == history else "appended"),
                "output relation contradicts proven history prefix")
    for key, known in (("first_divergence", prefix), ("first_raw_divergence", delta["raw_prefix_blocks"])):
        if key not in obj:
            continue
        d = obj[key]
        require(isinstance(d, dict), "invalid divergence object")
        index = integer(d, "index")
        section = choice(d, "section", ("input", "output", "append"))
        expected = "input" if index < inputs else "output" if index < history else "append"
        require(index == known and index < max(history, current) and section == expected,
                "divergence outside compared block boundary")
        evidence = {"index": index, "section": section, "source_kinds": kinds(d, "source_kinds"),
                    "current_kinds": kinds(d, "current_kinds")}
        if "assistant_prefix_bytes_at_least" in d:
            size = integer(d, "assistant_prefix_bytes_at_least")
            require(size in (1, 4, 16, 64, 256), "unsupported assistant text prefix checkpoint")
            evidence["assistant_prefix_bytes_at_least"] = size
        delta[key] = evidence

    samples = obj.get("blocks", [])
    require(isinstance(samples, list) and len(samples) <= 4, "invalid number of delta block samples")
    delta["blocks"] = []
    for block in samples:
        require(isinstance(block, dict), "invalid delta block sample")
        side = choice(block, "side", ("source_input", "source_output", "current"))
        lo, hi = {"source_input": (0, inputs), "source_output": (inputs, history), "current": (0, current)}[side]
        sample = {"side": side, "index": integer(block, "index", lo, hi - 1), "type": choice(block, "type", BLOCK_TYPES)}
        if "role" in block:
            sample["role"] = choice(block, "role", ("assistant", "user", "developer", "system", "tool", "function", "other"))
        for name in ("raw_bytes", "normalized_bytes"):
            if name in block:
                sample[name] = integer(block, name)
        delta["blocks"].append(sample)

    # new_kinds describes the whole suffix after a localized difference. It
    # describes appended kinds only when the entire captured history matched.
    first = delta.get("first_divergence")
    delta["observed_append_kinds"] = []
    if first and first["section"] == "append":
        evidence = "append_known"
        delta["appended_blocks_after_captured_history"] = current - history
        delta["observed_append_kinds"] = [k for k in delta["new_kinds"] if k != "unknown"]
    elif first:
        evidence = "localized_end" if first["index"] == current else "localized_difference"
    elif delta["input_relation"] != "unavailable" and prefix == history == current:
        evidence = "equal_normalized_blocks"
    else:
        evidence = "indeterminate"
    return delta, evidence


def trace_evidence(event, time, total):
    traced = "full_hit_trace" in event
    raw = integer(event, "raw_simulated_cache_read_tokens") if traced or "raw_simulated_cache_read_tokens" in event else None
    estimated = integer(event, "estimated_input_tokens", 1) if traced or "estimated_input_tokens" in event else None
    result = {"raw_simulated_cache_read_tokens": raw, "estimated_input_tokens": estimated,
              "basis": None, "source_status": "trace_missing", "source_kind": None,
              "shape_status": "unavailable", "segment_evidence": "indeterminate",
              "entry_write_vs_producer": "unknown", "append_to_captured_history": "unknown"}
    if not traced:
        return result
    current_id = integer(event, "shadow_observation_id", 1, UINT64)
    trace = event["full_hit_trace"]
    require(isinstance(trace, dict) and integer(trace, "version") == 1, "unsupported full_hit_trace")
    basis = choice(trace, "basis", ("partial_anchor_cap", "all_local_tokens_matched"))
    status = choice(trace, "source_status", ("available", "history_evicted", "origin_unavailable", "no_anchor"))
    shape = choice(trace, "shape_status", ("compared", "current_not_captured", "source_not_captured", "unavailable"))
    partial = basis == "partial_anchor_cap"
    require(partial == (raw < estimated), "trace basis disagrees with local token match")
    lookup = instant(trace.get("lookup_at"), utc_only=True)
    require(lookup <= time, "trace lookup is later than completion")
    result.update(basis=basis, source_status=status, shape_status=shape, lookup_at=utc(lookup))
    if status != "no_anchor":
        written = instant(trace.get("entry_last_written_at"), utc_only=True)
        require(written <= lookup, "entry last write is later than lookup")
        result["entry_last_written_at"] = utc(written)
        boundary = choice(trace, "match_boundary", ("record_end", "token_step"))
        local = integer(trace, "matched_local_tokens", 1)
        value = integer(trace, "source_anchor_value")
        if partial:
            require(boundary == "record_end" and value >= total, "partial cap lacks a winning measured record")
            if "measured_prefix_input_tokens" in event:
                require(integer(event, "measured_prefix_input_tokens") == value, "winning measured value mismatch")
            if "measured_anchor_age_ms" in event:
                result["measured_anchor_refresh_age_ms_at_lookup"] = integer(event, "measured_anchor_age_ms")
        else:
            require(local == raw, "winning full local match disagrees with raw prefix")
        result.update(match_boundary=boundary, matched_record=integer(trace, "matched_record", 1),
                      matched_local_tokens=local, source_anchor_value=value)
        if "match_store" in trace:
            result["match_store"] = choice(trace, "match_store", ("protected", "account", "shared"))
    else:
        require("match_boundary" not in trace and "match_store" not in trace and "entry_last_written_at" not in trace
                and all(integer(trace, k) == 0 for k in ("matched_record", "matched_local_tokens", "source_anchor_value")),
                "no_anchor trace contains a winning match")

    if status in ("available", "history_evicted"):
        require(integer(trace, "source_observation_id", 1, UINT64) != current_id, "self-referential trace")
        result["source_kind"] = choice(trace, "source_kind", ("input", "input_output"))
    else:
        require("source_observation_id" not in trace and "source_kind" not in trace,
                "unavailable origin contains a producer identity")
    if status == "available":
        at = instant(trace.get("source_committed_at"), utc_only=True)
        require(at <= written, "producer commit is later than entry last write")
        result["entry_write_vs_producer"] = "later_than_commit" if written > at else "same_timestamp"
        source_input = integer(trace, "source_input_tokens", 1)
        source_output = integer(trace, "source_output_tokens")
        result.update(source_committed_at=utc(at), source_input_tokens=source_input, source_output_tokens=source_output)
        for key in ("source_estimated_input_tokens", "source_opaque_blocks"):
            if key in trace:
                result[key] = integer(trace, key)
        if "source_output_indexed" in trace:
            result["source_output_indexed"] = flag(trace, "source_output_indexed")
            require(result["source_kind"] != "input_output" or result["source_output_indexed"],
                    "input_output source lacks indexed output")
        if partial:
            measured = source_input + (source_output if result["source_kind"] == "input_output" else 0)
            require(measured == result["source_anchor_value"], "retained producer usage disagrees with winning value")
    else:
        require(shape == "unavailable" and "source_committed_at" not in trace,
                "unavailable producer has retained shape or time")
        # V1 emits numeric zero defaults even without a retained producer.
        for key in ("source_input_tokens", "source_output_tokens", "source_estimated_input_tokens", "source_opaque_blocks"):
            if key in trace:
                require(integer(trace, key) == 0, "unavailable producer has retained usage")

    if shape == "compared":
        result["delta"], result["segment_evidence"] = segment_delta(trace.get("delta"))
        if result["segment_evidence"] == "append_known":
            result["append_to_captured_history"] = "known"
        elif result["segment_evidence"] != "indeterminate":
            result["append_to_captured_history"] = "not_a_pure_append"
    else:
        require("delta" not in trace, "unexpected delta without a shape comparison")
    return result


def ratio(numerator, denominator):
    return {"numerator": numerator, "denominator": denominator} if denominator else None


def upstream_bin(real, total):
    if real == 0:
        return "zero"
    if real == total:
        return "full"
    for percent in (25, 50, 75, 90, 99):
        if real * 100 < total * percent:
            return "partial_below_" + str(percent)
    return "partial_99_to_below_100"


class Cohort:
    def __init__(self):
        self.observations = self.comparable = self.hits = 0
        self.total = self.sim = self.real = self.hit_input = self.hit_real = 0
        self.upstream = Counter()
        self.histogram = Counter()
        self.dimensions = {k: Counter() for k in ("basis", "source_status", "source_kind", "match_boundary",
                                                 "shape_status", "segment_evidence", "entry_write_vs_producer",
                                                 "append_to_captured_history")}
        self.relations = {k: Counter() for k in ("input_relation", "output_relation", "truncated", "middle_unknown")}
        self.appended_kinds = Counter()
        self.prefix_kinds = Counter()
        self.first_sections = Counter()
        self.by_basis_upstream = Counter()

    def add_comparable(self, total, predicted, real):
        self.comparable += 1
        self.total += total
        self.sim += predicted
        self.real += real

    def add_hit(self, total, real, trace):
        self.hits += 1
        self.hit_input += total
        self.hit_real += real
        bucket = upstream_bin(real, total)
        upstream = bucket if bucket in ("zero", "full") else "partial"
        self.histogram[bucket] += 1
        self.upstream[upstream] += 1
        self.by_basis_upstream[trace["basis"] or "unknown", upstream] += 1
        for name, counter in self.dimensions.items():
            counter[trace.get(name) or "unknown"] += 1
        if "delta" in trace:
            delta = trace["delta"]
            self.appended_kinds.update(delta["observed_append_kinds"])
            self.prefix_kinds.update(delta["prefix_kinds"])
            first = delta.get("first_divergence")
            if first:
                self.first_sections[first["section"]] += 1
            for name, counter in self.relations.items():
                val = delta[name]
                counter[str(val).lower() if isinstance(val, bool) else val] += 1

    def report(self):
        return {
            "openai_observations": self.observations, "comparable_completed": self.comparable,
            "incomparable": self.observations - self.comparable, "exact_simulated_full_hits": self.hits,
            "full_hit_share_of_comparable": ratio(self.hits, self.comparable),
            "comparable_upstream_token_rate": ratio(self.real, self.total),
            "comparable_simulated_token_rate": ratio(self.sim, self.total),
            "full_hits_upstream_token_rate": ratio(self.hit_real, self.hit_input),
            "full_hits_upstream_requests": {k: self.upstream[k] for k in ("zero", "partial", "full")},
            "full_hits_upstream_rate_histogram": dict(sorted(self.histogram.items())),
            "full_hits_by_basis_and_upstream": [
                {"basis": basis, "upstream": upstream, "requests": n}
                for (basis, upstream), n in sorted(self.by_basis_upstream.items())],
            "full_hits_by": {k: dict(sorted(counts.items())) for k, counts in self.dimensions.items()},
            "compared_shapes_by": {k: dict(sorted(counts.items())) for k, counts in self.relations.items()},
            "compared_shapes_by_first_divergence_section": dict(sorted(self.first_sections.items())),
            "hits_with_observed_prefix_by_kind": dict(sorted(self.prefix_kinds.items())),
            "hits_with_observed_append_by_kind": dict(sorted(self.appended_kinds.items())),
        }


class Reader:
    def __init__(self, window, limit_bytes, details=None):
        self.window = window
        self.coverage = Coverage(window)
        self.limit_bytes = limit_bytes
        self.details = details
        self.detail_bytes = 0
        self.foreign_platform = 0
        self.overall = Cohort()
        self.channels = {}

    def record(self, obj):
        require(obj.get("instance_id") == self.window.instance, "row instance differs from pinned segment")
        time = instant(obj.get("time"))
        if obj["msg"] == STATS_NAME:
            self.coverage.snapshot(obj, time)
            return
        require(not self.coverage.previous or not self.coverage.previous.final, "event after final writer snapshot")
        self.coverage.rows += 1  # written_events counts every event, even outside the cohort
        if not self.window.start <= time < self.window.end:
            return
        require(not self.coverage.last, "in-window completion after balanced closing snapshot")
        version = observation_schema(obj)
        require(isinstance(obj.get("platform"), str) and obj["platform"], "missing platform")
        if obj["platform"] != "openai":
            self.foreign_platform += 1
            return
        channel = integer(obj, "upstream_channel_id", 1)
        if channel not in self.channels:
            require(len(self.channels) < MAX_CHANNELS, "channel limit exceeded")
            self.channels[channel] = Cohort()
        cohorts = (self.overall, self.channels[channel])
        for cohort in cohorts:
            cohort.observations += 1
        if version == 4:
            obj = legacy_comparison(obj)
        comparable = flag(obj, "comparable")
        known = flag(obj, "upstream_cache_known")
        committed = flag(obj, "committed")
        if "shadow_observation_id" in obj:
            integer(obj, "shadow_observation_id", 1, UINT64)
        decision = choice(obj, "decision", DECISIONS)
        require(isinstance(obj.get("skip_reason"), str), "invalid or missing skip_reason")
        if not comparable:
            require("full_hit_trace" not in obj, "trace on incomparable observation")
            return
        # The v3 producer gates comparable on successful completion, while commit
        # independently records whether it updated the prefix cache.
        require(known and committed and not obj["skip_reason"] and decision != "skipped",
                "declared comparable without a committed completion, with unknown upstream usage, or with a skip")
        total = integer(obj, "input_tokens", 1)
        real = integer(obj, "upstream_cache_read_tokens", maximum=total)
        predicted = integer(obj, "simulated_cache_read_tokens", maximum=total)
        for cohort in cohorts:
            cohort.add_comparable(total, predicted, real)
        if predicted != total:
            require("full_hit_trace" not in obj, "trace on a non-full prediction")
            return
        evidence = trace_evidence(obj, time, total)
        for cohort in cohorts:
            cohort.add_hit(total, real, evidence)
        if self.details is not None:
            row = {"time": utc(time), "upstream_channel_id": channel, "input_tokens": total,
                   "observation_schema_version": version, "prediction_basis": PREDICTION_BASES[3],
                   "simulated_cache_read_tokens": predicted, "upstream_cache_read_tokens": real, **evidence}
            line = json.dumps(row, separators=(",", ":"), allow_nan=False)
            self.detail_bytes += len(line) + 1
            require(self.detail_bytes <= self.limit_bytes, "sanitized detail byte budget exceeded")
            self.details.write(line + "\n")

    def report(self):
        return {"report_version": 1, "population": "logged_comparable_completed_openai_observations",
                "diagnostic": "legacy_full_hit_source", "prediction_basis": PREDICTION_BASES[3],
                "instance_id": self.window.instance,
                "start_inclusive": utc(self.window.start), "end_exclusive": utc(self.window.end),
                "coverage": self.coverage.report(), "other_platform_observations": self.foreign_platform,
                "overall": self.overall.report(),
                "channels": [{"upstream_channel_id": key, **val.report()} for key, val in sorted(self.channels.items())]}


class DiskInput:
    def __init__(self, limit_bytes):
        self.limit_bytes = limit_bytes
        self.disk_bytes = self.decoded_bytes = 0

    def visit(self, segment, record):
        # Do not follow a matching symlink or block opening a named pipe.
        fd = os.open(segment.path, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK)
        with ExitStack() as stack:
            raw = stack.enter_context(os.fdopen(fd, "rb"))
            info = os.fstat(fd)
            require(stat.S_ISREG(info.st_mode), "expected a regular dedicated segment")
            self.disk_bytes += info.st_size
            require(self.disk_bytes <= self.limit_bytes, "on-disk byte budget exceeded")
            stream = stack.enter_context(gzip.GzipFile(fileobj=raw)) if segment.compressed else raw
            # The plain active segment may grow while we read. Pin its byte extent.
            left = info.st_size
            number = 0
            while segment.compressed or left:
                line = stream.readline(LINE_BYTES + 1 if segment.compressed else min(left, LINE_BYTES + 1))
                if not line:
                    require(segment.compressed or left == 0, "plain segment shortened during read")
                    break
                number += 1
                left -= len(line)
                self.decoded_bytes += len(line)
                require(self.decoded_bytes <= self.limit_bytes, "uncompressed byte budget exceeded")
                try:
                    require(len(line) <= LINE_BYTES and line.endswith(b"\n"), "oversized or incomplete disk record")
                    obj = decode(line)
                    if record(obj):
                        return True
                except ReportError as exc:
                    raise ReportError(f"segment {segment.number} line {number}: {exc}") from None
            require(number > 0, "empty dedicated segment")
        return False


def first_observation_snapshot(instance, segments, limit):
    # Prove "first" from this instance's first segment. A retained suffix can
    # still be used with an explicit start, but cannot establish this origin.
    rows = sequence = 0
    first_observation = start = None

    def locate(obj):
        nonlocal rows, sequence, first_observation, start
        require(obj.get("instance_id") == instance, "row instance differs from pinned segment")
        time = instant(obj.get("time"))
        if obj["msg"] == STATS_NAME:
            snap = Snapshot.parse(obj, time, rows)
            require(snap.sequence == sequence + 1 and snap.counters["written_events"] == rows,
                    "cannot establish first snapshot from an incomplete instance history")
            sequence = snap.sequence
            if first_observation is not None and time > first_observation:
                start = time
                return True
        else:
            rows += 1
            if obj.get("platform") == "openai" and "shadow_observation_id" in obj:
                observation_schema(obj)
                integer(obj, "shadow_observation_id", 1, UINT64)
                first_observation = time if first_observation is None else min(time, first_observation)
        return False

    disk = DiskInput(limit)
    for expected, segment in enumerate(segments, 1):
        require(segment.number == expected, "automatic start requires continuous segments from sequence one")
        if disk.visit(segment, locate):
            return utc(start)
    raise ReportError("missing first writer snapshot after a new shadow observation")


def main(argv=None):
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument("--instance", "--instance-id", required=True, help="observer process instance, 16 lowercase hex digits")
    p.add_argument("--start", help="inclusive RFC3339 UTC start (default: first snapshot after a new observation)")
    p.add_argument("--end", help="exclusive RFC3339 UTC end (default: two hours after start)")
    p.add_argument("--log-dir", help="read the dedicated log directory in place")
    p.add_argument("segments", nargs="*", help="alternatively, named dedicated .jsonl or .jsonl.gz files")
    p.add_argument("--max-mib", type=int, default=512, help="on-disk, decompressed and optional detail budget each (default 512 MiB)")
    p.add_argument("--details", action="store_true", help="include a sanitized row for every exact full hit")
    args = p.parse_args(argv)
    try:
        require(1 <= args.max_mib <= 5120, "max-mib must be 1 through 5120")
        limit = args.max_mib << 20
        found = list_segments(args.instance, args.log_dir, args.segments)
        start = args.start if args.start is not None else first_observation_snapshot(args.instance, found, limit)
        window = Window.parse(args.instance, start, args.end)
        segments = select_segments(window, found)
        with ExitStack() as stack:
            details = stack.enter_context(tempfile.TemporaryFile(mode="w+t", encoding="ascii")) if args.details else None
            reader = Reader(window, limit, details)
            disk = DiskInput(limit)
            for segment in segments:
                disk.visit(segment, reader.record)
            report = reader.report()  # Validate before writing anything to stdout.
            report.update(segments_read=len(segments), start_selection="explicit" if args.start is not None
                          else "first_snapshot_after_new_observation")
            sys.stdout.write('{"summary":')
            json.dump(report, sys.stdout, separators=(",", ":"), allow_nan=False)
            if details is not None:
                sys.stdout.write(',"hits":[')
                details.seek(0)
                for i, line in enumerate(details):
                    if i:
                        sys.stdout.write(",")
                    sys.stdout.write(line.rstrip("\n"))
                sys.stdout.write("]")
            sys.stdout.write("}\n")
    except ReportError as exc:
        print("full_hits.py:", exc, file=sys.stderr)
        return 1
    except (OSError, EOFError, zlib.error):
        # gzip and OS exception strings may contain arbitrary bytes or path names.
        print("full_hits.py: file I/O, rotation, or gzip integrity error", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
