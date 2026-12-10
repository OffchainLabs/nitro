"""Read-only interpretation of sanitized FullSyncProgressMap observations.

Input: JSON object {source: str, observed_at: ISO timestamp, fields: {...}}.
Only allowlisted counters are copied; remote error text is not exported.
Run: python3 sync_progress_review.py < sample.json
Tests: python3 sync_progress_review.py --test
"""
import datetime as dt
import json
import sys
import unittest

PAIRS = (
    ("consensus_target_gap", "consensusSyncTargetMsgCount", "msgCount", ("err", "msgCountError")),
    ("observed_message_gap", "maxMessageCount", "msgCount", ("err", "maxMessageCountError", "msgCountError")),
    ("batch_gap", "batchSeen", "batchProcessed", ("err", "batchMetadataError")),
)

def gap(record, label, target, current, errors):
    fields = record["fields"]
    refs = [target, current]
    result = {"finding": label, "source": record["source"], "observed_at": record["observed_at"], "fields": refs}
    if any(key in fields for key in errors):
        return {**result, "status": "error", "error_fields": [key for key in errors if key in fields]}
    a, b = fields.get(target), fields.get(current)
    if any(type(v) is not int or v < 0 for v in (a, b)):
        return {**result, "status": "unknown"}
    if a < b:
        return {**result, "status": "inconsistent", "target": str(a), "current": str(b)}
    return {**result, "status": "observed", "target": str(a), "current": str(b), "gap": str(a-b)}

def review(record):
    if not isinstance(record.get("fields"), dict) or not isinstance(record.get("source"), str):
        raise ValueError("source and fields are required")
    stamp = dt.datetime.fromisoformat(record["observed_at"].replace("Z", "+00:00"))
    if stamp.tzinfo is None:
        raise ValueError("timestamp must have an offset")
    return {"schema_version": 1, "findings": [gap(record, *pair) for pair in PAIRS],
            "limitations": ["one observation only; not an atomic snapshot", "no execution or consensus safety conclusion"]}

def compare_samples(first, second):
    # A caller may compare only same-source observations at increasing times.
    if first["source"] != second["source"]:
        return "unknown"
    a = dt.datetime.fromisoformat(first["observed_at"].replace("Z", "+00:00"))
    b = dt.datetime.fromisoformat(second["observed_at"].replace("Z", "+00:00"))
    return "ordered" if a.tzinfo and b.tzinfo and b > a else "unknown"

class Tests(unittest.TestCase):
    def sample(self, fields):
        return {"source": "local-test", "observed_at": "2025-01-01T00:00:00Z", "fields": fields}
    def test_gaps_and_missing(self):
        result = review(self.sample({"consensusSyncTargetMsgCount": 20, "msgCount": 12}))
        self.assertEqual(result["findings"][0]["gap"], "8")
        self.assertEqual(result["findings"][2]["status"], "unknown")
    def test_error(self):
        result = review(self.sample({"maxMessageCountError": "private", "maxMessageCount": 20, "msgCount": 12}))
        self.assertEqual(result["findings"][1]["status"], "error")
        self.assertNotIn("private", json.dumps(result))
    def test_inconsistent(self):
        self.assertEqual(review(self.sample({"batchSeen": 1, "batchProcessed": 2}))["findings"][2]["status"], "inconsistent")
    def test_different_samples(self):
        a = self.sample({})
        self.assertEqual(compare_samples(a, {**a, "source": "other"}), "unknown")
        self.assertEqual(compare_samples(a, a), "unknown")

if __name__ == "__main__":
    if sys.argv[1:] == ["--test"]:
        unittest.main(argv=[sys.argv[0]])
    else:
        print(json.dumps(review(json.load(sys.stdin)), indent=2))
