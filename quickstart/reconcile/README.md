# Reconcile producer events before billing

Compare a producer's event log to the OpenMeter v3 event list for one source
and time window. The report identifies specific event IDs to investigate before
replaying usage or finalizing an invoice.

Export the intended events for that source and window as a JSON array. Preserve
the original CloudEvents IDs, subjects, and types. Include each intended event
once, even if the producer retried it. Use an empty array to check that a window
has no events. For example, save this as `expected.json`:

```json
[
  {"id": "request-001", "subject": "customer-1", "type": "request"},
  {"id": "request-002", "subject": "customer-1", "type": "request"}
]
```

Run from the repository root with Python 3.9 or later. Use a settled window to
allow asynchronous processing to complete. The start is inclusive and the end
is exclusive, based on the CloudEvent time.

```sh
python3 quickstart/reconcile/reconcile.py expected.json \
  --base-url http://localhost:48888 --source production-api \
  --from 2026-01-01T00:00:00Z --to 2026-01-02T00:00:00Z
```

For an authenticated instance, set `OPENMETER_API_KEY` and use an HTTPS base
URL. The script makes GET requests and follows all forward pagination cursors.

The report includes the queried window, expected count, and event IDs grouped
by finding. It separates missing IDs, unexpected IDs, duplicate stored rows,
subject or type mismatches, and event validation error codes. A missing
ID means it was absent from this query. Check for processing lag, an incorrect
scope, or expired data before replaying it.

Exit status is `0` if there are no findings, `1` if there are findings, and
`2` if the check could not complete. Incomplete queries produce no report.
This check covers stored event identity and routing. Meter aggregation, rates,
and invoice totals require separate checks.

Run the synthetic HTTP fixture tests with:

```sh
python3 -m unittest discover -s quickstart/reconcile
```
