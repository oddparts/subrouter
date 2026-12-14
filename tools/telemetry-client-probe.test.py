"""Check the fixture's content filtering and exact request joins."""

import importlib.util
from pathlib import Path
import unittest

spec = importlib.util.spec_from_file_location("probe", Path(__file__).with_name("telemetry-client-probe.py"))
probe = importlib.util.module_from_spec(spec)
spec.loader.exec_module(probe)


class EvidenceTests(unittest.TestCase):
    def test_otel_reader_only_keeps_allowlisted_request_evidence(self):
        attributes = [
            {"key": key, "value": {"stringValue": value}}
            for key, value in {
                "event.name": "api_request",
                "request_id": "synthetic-request",
                "agent_id": "synthetic-agent",
                "prompt": "synthetic-prompt",
                "authorization": "synthetic-auth",
            }.items()
        ]
        payload = {"resourceLogs": [{"scopeLogs": [{"logRecords": [{
            "attributes": attributes, "body": {"stringValue": "synthetic-body"},
        }]}]}]}
        self.assertEqual(list(probe.otel_records(payload)), [{
            "kind": "api_request", "request_id": "synthetic-request", "agent_id": "synthetic-agent",
        }])

    def test_exact_joins_reject_duplicate_or_trace_only_matches(self):
        trace, parent, other = "2" * 32, "3" * 16, "4" * 16
        header = f"00-{trace}-{parent}-01"
        span = {"traceId": trace, "spanId": parent}
        self.assertTrue(probe.trace_join(header, [span, {"traceId": trace, "spanId": other}]))
        self.assertFalse(probe.trace_join(header, [{"traceId": trace, "spanId": other}]))
        self.assertFalse(probe.trace_join(header, [span, span]))
        self.assertFalse(probe.trace_join(f"00-{'0' * 32}-{parent}-01", [span]))
        self.assertEqual(probe.unique_matches([{"id": "a"}], "id", [{"id": "a"}, {"id": "a"}]), 0)
        self.assertEqual(probe.unique_matches([{"id": "a"}], "id", [{"ref": "a"}], "ref"), 1)

    def test_inline_anthropic_tool_updates_modify_the_initial_tools(self):
        body = {
            "tools": [{"name": "read"}, {"name": "subagents_enable"}],
            "messages": [{"role": "system", "content": [
                {"type": "tool_removal", "tool": {"name": "subagents_enable"}},
                {"type": "tool_addition", "tool": {"definition": {"name": "subagent"}}},
            ]}],
        }
        self.assertEqual(set(probe.available_tools(body)), {"read", "subagent"})


if __name__ == "__main__":
    unittest.main()
