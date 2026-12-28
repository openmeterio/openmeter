"""Compare a producer manifest with OpenMeter's stored events."""

import argparse
import json
import os
import sys
from collections import Counter
from datetime import datetime, timezone
from http.client import HTTPException
from pathlib import Path
from urllib.parse import urlencode, urlsplit
from urllib.request import Request, urlopen


def timestamp(value):
    try:
        result = datetime.fromisoformat(value.replace("Z", "+00:00"))
    except ValueError as error:
        raise argparse.ArgumentTypeError("use an RFC 3339 timestamp") from error
    if result.tzinfo is None:
        raise argparse.ArgumentTypeError("include a timezone offset")
    if result.microsecond:
        raise argparse.ArgumentTypeError("use whole-second timestamps")
    return result.astimezone(timezone.utc).isoformat(timespec="seconds")


def load_manifest(path):
    with path.open(encoding="utf-8") as file:
        rows = json.load(file)
    if not isinstance(rows, list):
        raise TypeError("the manifest must be a JSON array")
    expected = {}
    fields = ("id", "subject", "type")
    for index, row in enumerate(rows, start=1):
        if not isinstance(row, dict) or not all(
            isinstance(row.get(field), str) and row[field].strip() for field in fields
        ):
            raise ValueError(f"manifest row {index} needs id, subject, and type")
        if row["id"] in expected:
            raise ValueError(f"manifest row {index} has a duplicate id")
        expected[row["id"]] = row
    return expected


def list_events(base_url, source, start, end, token):
    url = urlsplit(base_url)
    if (
        url.scheme not in ("http", "https")
        or not url.hostname
        or url.username is not None
        or url.query
        or url.fragment
    ):
        raise ValueError(
            "use an HTTP(S) base URL without credentials, query, or fragment"
        )
    if token and url.scheme != "https":
        raise ValueError("use HTTPS when supplying an API token")

    endpoint = base_url.rstrip("/") + "/api/v3/openmeter/events"
    query = {
        "filter[source][eq]": source,
        "filter[time][gte]": start,
        "filter[time][lt]": end,
        "page[size]": 100,
    }
    cursors = set()
    while True:
        request = Request(endpoint + "?" + urlencode(query))
        if token:
            request.add_unredirected_header("Authorization", f"Bearer {token}")
        with urlopen(request, timeout=30) as response:
            page = json.load(response)
        rows = page["data"]
        next_cursor = page["meta"]["page"]["next"]
        if rows is not None and not isinstance(rows, list):
            raise ValueError("invalid event list")
        yield from rows or []
        if next_cursor is None:
            return
        if (
            not isinstance(next_cursor, str)
            or not next_cursor
            or next_cursor in cursors
        ):
            raise ValueError("invalid or repeated page cursor")
        cursors.add(next_cursor)
        query["page[after]"] = next_cursor


def reconcile(expected, rows, source):
    counts = Counter()
    mismatched_fields = {}
    validation_codes = {}
    for row in rows:
        event = row["event"]
        event_id = event["id"]
        if event["source"] != source or not isinstance(event_id, str) or not event_id:
            raise ValueError(
                "event response is outside the requested source or lacks an id"
            )
        counts[event_id] += 1
        if event_id in expected:
            fields = {
                field
                for field in ("subject", "type")
                if event[field] != expected[event_id][field]
            }
            if fields:
                mismatched_fields.setdefault(event_id, set()).update(fields)
        errors = row.get("validation_errors", [])
        if not isinstance(errors, list):
            raise TypeError("invalid event validation errors")
        if errors:
            validation_codes.setdefault(event_id, set()).update(
                error["code"] for error in errors
            )

    return {
        "missing": sorted(expected.keys() - counts.keys()),
        "unexpected": sorted(counts.keys() - expected.keys()),
        "duplicates": {
            key: count for key, count in sorted(counts.items()) if count > 1
        },
        "mismatched_fields": {
            key: sorted(fields) for key, fields in sorted(mismatched_fields.items())
        },
        "validation_errors": {
            key: sorted(codes) for key, codes in sorted(validation_codes.items())
        },
    }


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("manifest", type=Path)
    parser.add_argument("--base-url", default="http://localhost:48888")
    parser.add_argument("--source", required=True)
    parser.add_argument("--from", dest="start", type=timestamp, required=True)
    parser.add_argument("--to", dest="end", type=timestamp, required=True)
    args = parser.parse_args(argv)
    if not args.source.strip():
        parser.error("--source must not be blank")
    if args.start >= args.end:
        parser.error("--from must precede --to")

    try:
        expected = load_manifest(args.manifest)
        rows = list_events(
            args.base_url,
            args.source,
            args.start,
            args.end,
            os.environ.get("OPENMETER_API_KEY"),
        )
        findings = reconcile(expected, rows, args.source)
    except (OSError, HTTPException, ValueError, KeyError, TypeError) as error:
        print(f"Reconciliation could not complete: {error}", file=sys.stderr)
        return 2

    report = {
        "source": args.source,
        "from": args.start,
        "to": args.end,
        "expected_count": len(expected),
        "findings": findings,
    }
    print(json.dumps(report, indent=2))
    return 1 if any(findings.values()) else 0


if __name__ == "__main__":
    sys.exit(main())
