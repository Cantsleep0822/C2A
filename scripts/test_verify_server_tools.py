"""Offline tests for the deployment probe; never contact an external account."""
import io
import json
import os
import re
import unittest
from unittest.mock import patch

from verify_server_tools import verify


class Response(io.BytesIO):
    headers = {"X-Tool-Protocol": "native-web", "X-Native-Session-ID": "test-session"}


class ProbeTest(unittest.TestCase):
    def response(self, request, **kwargs):
        if request.get_method() == "DELETE":
            self.deleted += 1
            return Response(b"")
        data = json.loads(request.data)
        kind = data["tools"][0]["name"]
        content = [{"type": "text", "text": "actual fetched content"}]
        name = kind
        if kind == "code_execution":
            a, b = map(int, re.search(r"print\((\d+) \* (\d+)\)", data["messages"][0]["content"]).groups())
            content = {"type": "bash_code_execution_result", "stdout": str(a * b), "stderr": "", "return_code": 0}
            name = "bash_code_execution"
        if self.failure == "tool_error":
            content = {"type": "web_search_tool_result_error", "error_code": "unavailable"}
        blocks = [
            {"type": "server_tool_use", "id": "server-1", "name": name, "input": {}},
            {"type": name + "_tool_result", "tool_use_id": "server-1", "content": content},
            {"type": "text", "text": "Final answer"},
        ]
        if self.failure == "no_result":
            blocks.pop(1)
        if self.failure == "client_call":
            blocks[0]["type"] = "tool_use"
        if self.failure == "text_only":
            blocks = blocks[-1:]
        if not data["stream"]:
            return Response(json.dumps({"content": blocks, "stop_reason": "end_turn"}).encode())
        events = [{"type": "message_start", "message": {}}]
        for index, block in enumerate(blocks):
            events.extend([{"type": "content_block_start", "index": index, "content_block": block}, {"type": "content_block_stop", "index": index}])
        events.extend([{"type": "message_delta", "delta": {"stop_reason": "end_turn"}}, {"type": "message_stop"}])
        return Response("".join("data: " + json.dumps(event) + "\n\n" for event in events).encode())

    def setUp(self):
        self.deleted = 0
        self.failure = ""
        environment = patch.dict(os.environ, {"GATEWAY_BASE_URL": "https://fixture.invalid", "GATEWAY_API_KEY": "test", "GATEWAY_MODEL": "test"})
        environment.start()
        self.addCleanup(environment.stop)
        network = patch("urllib.request.urlopen", self.response)
        network.start()
        self.addCleanup(network.stop)

    def test_json_and_sse_for_each_server_tool(self):
        for tool in ("web_search", "web_fetch", "code_execution"):
            for stream in (False, True):
                with self.subTest(tool=tool, stream=stream):
                    self.assertEqual(verify(tool, stream)["status"], "passed")
        self.assertEqual(self.deleted, 6)

    def test_rejects_configuration_only_and_failed_execution(self):
        for failure in ("no_result", "client_call", "text_only", "tool_error"):
            for stream in (False, True):
                self.failure = failure
                with self.subTest(failure=failure, stream=stream):
                    with self.assertRaises(RuntimeError):
                        verify("web_search", stream)
        self.assertEqual(self.deleted, 8)


if __name__ == "__main__":
    unittest.main()
