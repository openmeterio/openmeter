# Deploy OpenMeter

## Deploy OpenMeter to a local Kubernetes cluster

## Prerequisites

- [docker](https://www.docker.com/)
- [kind](https://kind.sigs.k8s.io/)
- [helm](https://helm.sh/)

## 1. Check out this repository

```shell
git clone git@github.com:openmeterio/openmeter.git
cd openmeter/deploy
```

## 2. Setup local cluster

```shell
kind create cluster --config ./kind.yaml
```

## 3. Install OpenMeter via Helm

```shell
helm upgrade --install --dependency-update -f ./charts/openmeter/values.example.yaml openmeter ./charts/openmeter
```

Once the `openmeter-api` pod is ready, we can use `port-forward` to access the API.
This might take a few minutes.

```shell
kubectl port-forward svc/openmeter-api 8888:80
```

## Custom root certificates

Both Helm charts accept PEM-encoded roots through `caRootCertificates`. For example, add
`--set-file caRootCertificates.company=company-root.crt` to your Helm command.
On pod startup, a non-root init container combines those roots with the ones shipped in
the application image. Updating the value rolls the affected pods.

Upgrade the charts and images together. The init container uses the application image
to read its Alpine roots and run the bundle helper.

For Compose, both the [server quickstart](../quickstart/docker-compose.ca.yaml) and
[collector quickstart](../collector/quickstart/docker-compose.ca.yaml) include an optional
override. From the corresponding quickstart directory, run

```sh
export CA_CERTIFICATES_DIR=/absolute/path/to/company-certs
docker compose -f docker-compose.yaml -f docker-compose.ca.yaml up -d
```

A one-shot service prepares the bundle in a named volume. The application services
wait for it to succeed and mount only the bundle file, read-only. Recreate the
helper and consumers with `up -d --force-recreate` after changing the certificates.
The collector override also applies the server override to its included OpenMeter stack.
Set `OPENMETER_IMAGE` and `COLLECTOR_IMAGE` to pin the application and helper to the
same release. The overrides require Compose and Engine support for volume file subpaths.

For plain Docker, bind-mount a combined PEM file read-only at
`/etc/ssl/certs/ca-certificates.crt`. Rebuild it from the deployed image when its
public roots or your custom roots change. Give UID/GID 10001 access to writable
data and log directories. The collector HTTP preset writes SQLite to its data volume (ephemeral
by default, persistent with `storage.enabled`). Plain Docker uses
`/var/lib/collector/buffer.db`. An explicit `BUFFER_PATH` takes precedence.
Drain or migrate an existing SQLite buffer in the old container working directory
before upgrading.

## Deploy on Railway (Community 1-Click Template)

If you want to evaluate OpenMeter without setting up a local Kubernetes cluster, you can deploy the core event-metering stack (`openmeter-api`, `openmeter-sink-worker`, PostgreSQL, ClickHouse, and Kafka in KRaft mode) on [Railway](https://railway.com) using the community 1-click template:

[![Deploy on Railway](https://railway.com/button.svg)](https://railway.com/deploy/openmeter-ai-and-api-usage-metering)

> [!WARNING]
> **Evaluation setup — do not expose unauthenticated in production.**
> Stock OpenMeter OSS API routes (including `/api/v1/events`, management endpoints, and `/api/v1/debug/metrics`, which returns per-subject event counts) do not enforce authentication by default; HTTPS alone does not authenticate callers. Use the generated public Railway domain only for initial smoke testing, then **remove the public domain** (keeping `openmeter-api` reachable strictly over Railway's private network `*.railway.internal`) or place it behind an authenticating reverse proxy / API gateway and block external access to `/api/v1/debug/metrics`.

### What is included

- **OpenMeter API (`openmeter-api`)** — pinned to `ghcr.io/openmeterio/openmeter:v1.0.0-beta.241`, configured with a startup healthcheck.
- **OpenMeter Sink Worker (`openmeter-sink-worker`)** — consumes events from Kafka and batch-inserts raw events into ClickHouse (meter aggregation is computed at query time).
- **PostgreSQL 18**, **ClickHouse**, and **Apache Kafka (KRaft mode)** — pre-wired over Railway's private network with zero manual configuration required.

> [!NOTE]
> This template runs the **core metering stack only** (`openmeter-api` + `openmeter-sink-worker`). It does not include the optional `billing-worker`, `balance-worker`, or `notification-service` processes—add those workers if you need automated subscription invoicing, entitlement balance refreshes, or webhook delivery.

### Verify ingestion

First, set your deployment URL and meter slug in your shell (required for both initial runs and reruns; requires `curl` and `jq`):

```sh
OPENMETER_URL="https://<your-openmeter-domain>"
METER_SLUG="api_requests_total"
```

1. Create a `COUNT` meter matching `eventType: "request"`. Run this step once per deployment—on repeat runs, posting an existing slug returns `HTTP 409 Conflict`, so skip step 1 and reuse `$METER_SLUG` (after confirming it uses `eventType: "request"` and `aggregation: "COUNT"`), or change `METER_SLUG` above so both meter creation and the query in step 2 use the new slug:

```sh
curl -fsS --connect-timeout 5 --max-time 10 -X POST "$OPENMETER_URL/api/v1/meters" \
  -H 'Content-Type: application/json' \
  --data-raw "{
    \"slug\": \"$METER_SLUG\",
    \"name\": \"API Requests Total\",
    \"eventType\": \"request\",
    \"aggregation\": \"COUNT\"
  }"
```

2. Send a CloudEvent using a **unique event ID and subject** for each smoke-test run (with the required `Content-Type: application/cloudevents+json` header):

```sh
RUN_ID="$(date +%s)"
SUBJECT="railway-smoke-$RUN_ID"

curl -fsS -i --connect-timeout 5 --max-time 10 -X POST "$OPENMETER_URL/api/v1/events" \
  -H 'Content-Type: application/cloudevents+json' \
  --data-raw "{
    \"specversion\": \"1.0\",
    \"type\": \"request\",
    \"id\": \"railway-smoke-$RUN_ID\",
    \"source\": \"railway-smoke\",
    \"subject\": \"$SUBJECT\",
    \"data\": { \"method\": \"GET\", \"route\": \"/hello\" }
  }"
```

An `HTTP 204` response confirms the API accepted and queued the event for Kafka delivery. Because Kafka-to-ClickHouse ingestion is asynchronous, poll `$METER_SLUG` for that unique subject with per-request timeouts and a bounded 10-attempt retry (exiting nonzero if the expected numeric `value` of `1` is not persisted in time):

```sh
(
  found=0
  response=""
  for attempt in 1 2 3 4 5 6 7 8 9 10; do
    if response=$(curl -fsS --connect-timeout 5 --max-time 10 "$OPENMETER_URL/api/v1/meters/$METER_SLUG/query?subject=$SUBJECT"); then
      if printf '%s' "$response" | jq -e '.data[0].value == 1' >/dev/null 2>&1; then
        found=1
        break
      fi
    fi
    sleep 1
  done
  printf '%s
' "$response"
  if [ "$found" -ne 1 ]; then
    printf 'Expected metered value 1 for subject %s was not found after 10 attempts.
' "$SUBJECT" >&2
    exit 1
  fi
)
```
