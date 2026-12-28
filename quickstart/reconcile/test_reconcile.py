import json
import os
import subprocess
import sys
import tempfile
import threading
import unittest
from http.server import BaseHTTPRequestHandler, HTTPServer
from pathlib import Path
from urllib.parse import parse_qs, urlsplit


def event(event_id, subject="customer-1", **metadata):
    return {
        "event": {
            "source": "producer+api",
            "id": event_id,
            "subject": subject,
            "type": "request",
        },
        **metadata,
    }


def page(rows, next_cursor=None):
    return {"data": rows, "meta": {"page": {"next": next_cursor}}}


class ReconcileTest(unittest.TestCase):
    def setUp(self):
        pages = self.pages = []
        queries = self.queries = []
        self.missing_bytes = 0
        test = self

        class Handler(BaseHTTPRequestHandler):
            def do_GET(self):
                url = urlsplit(self.path)
                queries.append((url.path, parse_qs(url.query)))
                status, body = pages.pop(0) if pages else (500, {})
                content = json.dumps(body).encode()
                self.send_response(status)
                self.send_header(
                    "Content-Length", str(len(content) + test.missing_bytes)
                )
                self.end_headers()
                self.wfile.write(content)

            def log_message(self, *_args):
                pass

        server = HTTPServer(("127.0.0.1", 0), Handler)
        self.addCleanup(server.server_close)
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()
        self.addCleanup(thread.join)
        self.addCleanup(server.shutdown)

        self.base_url = f"http://127.0.0.1:{server.server_port}"
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.manifest = Path(directory.name) / "expected.json"

    def run_cli(self, ids, source="producer+api"):
        self.manifest.write_text(
            json.dumps(
                [
                    {"id": event_id, "subject": "customer-1", "type": "request"}
                    for event_id in ids
                ]
            ),
            encoding="utf-8",
        )
        env = os.environ.copy()
        env.pop("OPENMETER_API_KEY", None)
        return subprocess.run(
            [
                sys.executable,
                str(Path(__file__).with_name("reconcile.py")),
                str(self.manifest),
                "--base-url",
                self.base_url,
                "--source",
                source,
                "--from",
                "2026-01-01T01:00:00+01:00",
                "--to",
                "2026-01-02T00:00:00Z",
            ],
            check=False,
            capture_output=True,
            text=True,
            env=env,
            timeout=10,
        )

    def test_reconciles_matching_manifest(self):
        self.pages.append((200, page([event("matched")])))
        result = self.run_cli(["matched"])
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertFalse(any(json.loads(result.stdout)["findings"].values()))

    def test_reports_discrepancies_across_pages(self):
        self.pages.extend(
            [
                (200, page([event("duplicate"), event("unexpected")], "opaque/+==")),
                (
                    200,
                    page(
                        [
                            event("duplicate"),
                            event(
                                "misrouted",
                                "customer-2",
                                validation_errors=[{"code": "validation_error"}],
                            ),
                        ],
                        "end",
                    ),
                ),
                (200, page(None)),
            ]
        )
        result = self.run_cli(["missing", "duplicate", "misrouted"])

        self.assertEqual(result.returncode, 1, result.stderr)
        report = json.loads(result.stdout)
        self.assertEqual(report["expected_count"], 3)
        self.assertEqual(
            report["findings"],
            {
                "missing": ["missing"],
                "unexpected": ["unexpected"],
                "duplicates": {"duplicate": 2},
                "mismatched_fields": {"misrouted": ["subject"]},
                "validation_errors": {"misrouted": ["validation_error"]},
            },
        )
        expected_query = {
            "filter[source][eq]": ["producer+api"],
            "filter[time][gte]": ["2026-01-01T00:00:00+00:00"],
            "filter[time][lt]": ["2026-01-02T00:00:00+00:00"],
            "page[size]": ["100"],
        }
        self.assertEqual(
            self.queries,
            [
                ("/api/v3/openmeter/events", expected_query),
                (
                    "/api/v3/openmeter/events",
                    {**expected_query, "page[after]": ["opaque/+=="]},
                ),
                (
                    "/api/v3/openmeter/events",
                    {**expected_query, "page[after]": ["end"]},
                ),
            ],
        )

    def test_failed_or_repeated_next_page_suppresses_partial_report(self):
        for status, body in [(503, {}), (200, page([], "cursor"))]:
            with self.subTest(status=status):
                self.pages.extend(
                    [
                        (200, page([event("matched")], "cursor")),
                        (status, body),
                    ]
                )
                result = self.run_cli(["matched"])
                self.assertEqual(result.returncode, 2)
                self.assertEqual(result.stdout, "")
                self.assertIn("Reconciliation could not complete", result.stderr)

    def test_empty_manifest_checks_that_a_window_is_quiet(self):
        self.pages.append((200, page([])))
        result = self.run_cli([])
        self.assertEqual(result.returncode, 0, result.stderr)

        self.pages.append((200, page([event("unexpected")])))
        result = self.run_cli([])
        self.assertEqual(result.returncode, 1, result.stderr)
        findings = json.loads(result.stdout)["findings"]
        self.assertEqual(findings["unexpected"], ["unexpected"])

    def test_truncated_response_suppresses_partial_report(self):
        self.missing_bytes = 10
        self.pages.append((200, page([event("matched")])))
        result = self.run_cli(["matched"])
        self.assertEqual(result.returncode, 2, result.stderr)
        self.assertEqual(result.stdout, "")
        self.assertIn("Reconciliation could not complete", result.stderr)

    def test_blank_source_fails_before_the_api_call(self):
        for source in ["", " ", "\t"]:
            with self.subTest(source=source):
                self.pages.append((200, page([])))
                result = self.run_cli([], source=source)
                self.assertEqual(result.returncode, 2, result.stdout)
                self.assertIn("--source must not be blank", result.stderr)
                self.assertEqual(self.queries, [])

    def test_duplicate_manifest_fails_before_the_api_call(self):
        result = self.run_cli(["duplicate", "duplicate"])
        self.assertEqual(result.returncode, 2)
        self.assertEqual(self.queries, [])


if __name__ == "__main__":
    unittest.main()
