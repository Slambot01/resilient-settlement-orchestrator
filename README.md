# Resilient Settlement Orchestrator

A **Payment Orchestration and Ledger System** built in Go that handles multi-PSP routing, double-entry bookkeeping, asynchronous webhook management, and automated reconciliation - with full distributed tracing, metrics, and Helm-based Kubernetes deployment.

Built for scale, fault tolerance, and high availability on Google Cloud Platform using Google Kubernetes Engine, Cloud SQL, and Pub/Sub.

## Key Capabilities

* **Multi-PSP Abstraction** : Unified interface for Stripe, Razorpay, and other PSPs.
* **Intelligent Routing** : Rule-based payment routing with cost optimization and automatic fallback capabilities.
* **Double-Entry Ledger** : Financial-grade bookkeeping guaranteeing atomic consistency and balance integrity.
* **Resilience Patterns** : Circuit breakers, retries with exponential backoff, and distributed idempotency.
* **Asynchronous Webhook Processing** : High-throughput, signature-verified webhook handling with Dead Letter Queues (DLQ) via Google Cloud Pub/Sub.
* **Reconciliation Engine** : Automated detection of discrepancies between internal ledger records and external PSP settlements.
* **Complete Audit Trail** : Immutable records of every state transition, ledger entry, and incoming webhook.
* **Enterprise Security** : Google Workload Identity Federation, GCP Secret Manager integration, TLS at the load balancer, and Redis-backed rate limiting.
* **Full Observability** : OpenTelemetry distributed tracing, Prometheus metrics, Jaeger trace visualization, and Grafana dashboards.
* **Helm Chart Deployment** : Parameterized Kubernetes deployment with environment-specific overrides (dev/staging/prod).

## Technology Stack

| Domain | Technology |
|---|---|
| **Application Core** | Go 1.26, go-chi/chi v5 |
| **Database** | Google Cloud SQL (PostgreSQL 16), pgx v5 |
| **Caching & Idempotency** | Google Cloud Memorystore (Redis 7) |
| **Event Streaming** | Google Cloud Pub/Sub |
| **Distributed Tracing** | OpenTelemetry SDK → Jaeger (OTLP/HTTP) |
| **Metrics & Monitoring** | Prometheus (scraping) → Grafana (dashboards) |
| **Infrastructure as Code** | Terraform |
| **Container Orchestration** | Google Kubernetes Engine (GKE), Helm v3 |
| **CI/CD Pipeline** | GitHub Actions, Trivy Security Scans, Govulncheck |

## Correctness Under Concurrency

Payments are where race conditions cost real money, so every money-moving path has a test that fires concurrent or repeated requests at the real service, Postgres and Redis, and counts how often the PSP was actually called. CI runs them with the race detector on every push. The first group below were real bugs, each proven by its test failing on the old code before it was fixed.

| Bug | Fix | Proving test |
|---|---|---|
| A capture and a cancel arriving together **both reached the PSP**: the card was captured and a cancel was still sent | `CancelPayment` takes the same `SELECT ... FOR UPDATE` row lock as capture and refund | `TestCaptureVsCancel_OnlyOneReachesPSP` |
| A client retry after a failed DB commit could capture or refund **twice at the PSP** | Deterministic PSP idempotency keys (`capture:<id>`, `refund:<id>:<refunded-so-far>:<amount>`), sent to Stripe as `Idempotency-Key` | `TestPSPIdempotencyKeys` |
| An `Idempotency-Key` reused on another endpoint replayed the first endpoint's response | Redis key scoped by merchant, method and path | `TestIdempotency_SameKeyOnAnotherEndpointIsNotReplayed` |
| The same key with a different body silently returned the old response | SHA-256 of the body stored with the key; a mismatch returns 422 | `TestIdempotency_SameKeyDifferentBodyIsRejected` |
| A panic left the key "processing" for 24 hours, so every retry got 409 | Deferred cleanup releases the key | `TestIdempotency_PanicReleasesKey` |
| Two deliveries of one webhook arriving together: the second hit the unique index and returned an error | `INSERT ... ON CONFLICT DO NOTHING` decides atomically | `TestWebhook_DuplicateDeliveriesProcessedOnce` |
| `GET` on a PSP-declined payment failed on its NULL `psp_payment_id` | Nullable columns read with `COALESCE` | `TestGetPayment_DeclinedPaymentIsReadable` |
| A capture made through the API **never reached the ledger** (only the webhook booked it, and it skipped already-captured payments); refunds were never booked | Capture and refund write their ledger entries in the same DB transaction as the status change, through one shared posting function | `TestLedger_APIAndWebhookBookEachEventOnce`, `TestLedger_ParallelRefundsBookOnlyWhatWasRefunded` |
| A refund made through the API and then confirmed by the PSP's webhook would be **booked twice** | Ledger transactions carry a unique idempotency key (`capture:<id>`, `refund:<psp-refund-id>`); the webhook books only refunds we have not seen, e.g. ones made in the PSP dashboard | `TestLedger_APIAndWebhookBookEachEventOnce` |
| Two postings touching the same accounts in opposite order **deadlocked** | Accounts are locked in account-code order | `TestLedger_OppositeOrderPostingsDoNotDeadlock` |
| Reconciliation flagged every partially refunded payment, because PSPs keep those in their captured state | Refunded states match a captured or refunded PSP status | `TestReconciliation_FlagsOnlyRealDiscrepancies` |
| A PSP outage during reconciliation flagged every payment as "missing in PSP" | Only a PSP "not found" is a discrepancy; any other error fails the run | `TestReconciliation_PSPOutageFailsTheRunInsteadOfFlaggingPayments` |
| With no matching rule, the router picked a PSP at random (Go map order) | Last resort picks the first available PSP by name | `TestRoute_LastResortIsDeterministic` |

Already correct, now proven: 5 parallel captures charge once (`TestCapture_ParallelCapturesChargeOnce`), 10 parallel refunds never exceed the payment amount (`TestRefund_ParallelRefundsNeverExceedAmount`), 6 parallel requests with one key run the handler once (`TestIdempotency_ConcurrentSameKeyRunsOnce`), and every illegal state transition is rejected (`TestValidateTransition`).

Known limits: the PSP call happens while the payment row is locked, so a slow PSP holds a database connection for its round trip. Routing rules run in list order; their `priority` and country conditions are not used yet. The Razorpay SDK has no idempotency header, so Razorpay refunds carry the key in `notes` for reconciliation instead.

## Architecture

### 1. High-Level System Flow

```mermaid
graph TD
    Client["Client App / Web"] -->|"HTTPS POST"| API["Go Payment API :8080"]
    API -->|"Check Cache"| Redis[("Redis: Idempotency")]
    API -->|"1. Route Payment"| Router["Payment Router"]
    
    Router -->|"2. Authorize"| PSP_Stripe["Stripe Adapter"]
    Router -->|"2. Fallback"| PSP_Razor["Razorpay Adapter"]
    
    PSP_Stripe -.->|"Webhooks"| API
    PSP_Razor -.->|"Webhooks"| API
    
    API -->|"3. Publish Event"| PubSub{"GCP Pub/Sub"}
    PubSub -->|"Async Subscribe"| Worker["Webhook Worker"]
    
    Worker -->|"4. Record Ledger"| Ledger["Double-Entry Ledger"]
    Ledger -->|"Atomic TX"| DB[("Cloud SQL: Postgres")]
    API -->|"Sync Write"| DB
```

### 2. Observability Architecture

```mermaid
graph LR
    subgraph App ["Go Application"]
        OTelSDK["OTel SDK"]
        PromClient["Prometheus Client"]
    end

    subgraph Observability ["Observability Stack"]
        Jaeger["Jaeger UI :16686"]
        Prometheus["Prometheus :9090"]
        Grafana["Grafana :3000"]
    end

    OTelSDK -->|"OTLP/HTTP :4318"| Jaeger
    PromClient -->|"Expose /metrics :9091"| Prometheus
    Prometheus -->|"Data Source"| Grafana

    style Jaeger fill:#4a9,stroke:#333,color:#fff
    style Prometheus fill:#e63,stroke:#333,color:#fff
    style Grafana fill:#f80,stroke:#333,color:#fff
```

### 3. Cloud Infrastructure Diagram (GCP)

```mermaid
graph TD
    subgraph GCP ["Google Cloud Platform"]
        LB["Cloud Load Balancing"]
        
        subgraph VPC ["GKE Cluster (VPC)"]
            HPA["Horizontal Pod Autoscaler"] --> Pods["App Pods"]
            Pods -->|"Workload Identity"| SA["Service Account"]
            Pods --> SecretOperator["External Secrets Operator"]
        end
        
        LB -->|"Ingress"| Pods
        
        SA -->|"IAM"| SecretManager["Secret Manager"]
        SecretManager -.->|"Injects Secrets"| SecretOperator
        
        Pods -->|"Private IP"| CloudSQL[("Cloud SQL PostgreSQL HA")]
        Pods -->|"Private IP"| Redis[("Memorystore Redis HA")]
        Pods -->|"Publish/Subscribe"| PubSub["Pub/Sub Topics"]
        
        PubSub -->|"DLQ"| DLQ["Dead Letter Queue"]
    end
```

### 4. Payment State Machine

Matches `internal/service/statemachine.go`; any transition not drawn here is rejected.

```mermaid
stateDiagram-v2
    [*] --> created : "API Init"
    created --> pending : "PSP processing"
    created --> authorized : "PSP Success"
    created --> failed : "PSP Reject/Timeout"

    pending --> authorized
    pending --> captured
    pending --> failed

    authorized --> captured : "Capture"
    authorized --> cancelled : "Cancel"
    authorized --> failed

    captured --> partially_refunded : "Partial Refund"
    captured --> refunded : "Full Refund"
    partially_refunded --> partially_refunded : "Another Partial Refund"
    partially_refunded --> refunded : "Remaining Amount Refunded"
```

### 5. Helm Chart Deployment Flow

```mermaid
graph LR
    subgraph Developer
        ValDev["values-dev.yaml"]
        ValProd["values-prod.yaml"]
    end

    subgraph HelmChart ["Helm Chart"]
        Templates["Parameterized Templates"]
        Values["values.yaml (defaults)"]
    end

    subgraph K8s ["Kubernetes Cluster"]
        Deploy["Deployment (3 replicas)"]
        Svc["Service"]
        HPA["HPA (3→15 pods)"]
        Ingress["Ingress (GCP LB)"]
        PDB["PodDisruptionBudget"]
        NetPol["NetworkPolicy"]
        ExtSec["ExternalSecret"]
    end

    ValDev --> Templates
    ValProd --> Templates
    Values --> Templates
    Templates --> Deploy
    Templates --> Svc
    Templates --> HPA
    Templates --> Ingress
    Templates --> PDB
    Templates --> NetPol
    Templates --> ExtSec
```

## Project Structure

```
.
├── cmd/server/              # Application entrypoint
│   └── main.go              # Server bootstrap, DI, route registration
├── internal/
│   ├── adapter/             # PSP adapters (Stripe, Razorpay, Mock)
│   ├── config/              # Environment-based configuration
│   ├── handler/             # HTTP handlers (payment, webhook, ledger, health)
│   ├── middleware/          # Auth, CORS, rate-limiting, idempotency, logging, security
│   ├── models/              # Domain models (Payment, LedgerEntry, etc.)
│   ├── pkg/
│   │   ├── circuitbreaker/  # Circuit breaker implementation
│   │   ├── metrics/         # Prometheus metrics (counters, histograms, gauges)
│   │   ├── retry/           # Exponential backoff retry logic
│   │   └── tracing/         # OpenTelemetry tracer + HTTP middleware
│   ├── pubsub/              # GCP Pub/Sub publisher and subscriber
│   └── service/             # Business logic (payment, ledger, router, webhook)
├── migrations/              # PostgreSQL schema migrations
├── scripts/loadtest/        # Load test client and sample payload
├── monitoring/
│   ├── prometheus.yml       # Prometheus scrape config
│   └── grafana/             # Grafana dashboards and provisioning
│       ├── dashboards/      # Payment Orchestrator dashboard JSON
│       └── provisioning/    # Auto-provisioned datasources and dashboards
├── helm/
│   └── payment-orchestrator/
│       ├── Chart.yaml       # Helm chart metadata
│       ├── values.yaml      # Default configuration
│       ├── values-dev.yaml  # Dev/local overrides
│       ├── values-prod.yaml # Production overrides
│       └── templates/       # Parameterized K8s manifests
├── k8s/                     # Raw Kubernetes manifests (reference)
├── terraform/               # GCP infrastructure as code
├── .github/workflows/       # CI/CD pipelines
├── docker-compose.yml       # Local development environment
└── Dockerfile               # Multi-stage production build
```

## API Endpoints

### Payment Operations
* `POST /v1/payments` : Create payment (Supports Idempotency-Key)
* `GET /v1/payments/{id}` : Retrieve payment status
* `POST /v1/payments/{id}/capture` : Capture an authorized payment
* `POST /v1/payments/{id}/refund` : Refund a captured payment
* `POST /v1/payments/{id}/cancel` : Cancel an authorized payment

### Ledger Operations
* `GET /v1/ledger/accounts/{code}/balance` : Get current account balance
* `GET /v1/ledger/entries` : View recent atomic ledger entries

### Admin and Reconciliation
* `POST /v1/webhooks/{psp}` : Ingest PSP webhooks
* `POST /v1/admin/reconciliation/{psp}` : Trigger manual reconciliation
* `GET /v1/admin/reconciliation/{id}/discrepancies` : View sync mismatches
* `GET /v1/admin/dlq` : View Dead Letter Queue
* `POST /v1/admin/dlq/retry` : Retry failed webhooks

### Observability
* `GET /healthz` : Liveness probe
* `GET /readyz` : Readiness probe
* `GET /metrics` : Prometheus metrics (internal port 9091)

## Observability Stack

The project includes a complete observability setup:

### OpenTelemetry + Jaeger (Distributed Tracing)
Every incoming HTTP request is traced end-to-end using OpenTelemetry. Spans cover:
- HTTP middleware (method, path, status code, latency)
- PSP adapter calls (Stripe/Razorpay authorization, capture, refund)
- Database operations (payment creation, ledger entries)
- Pub/Sub publishing

Access the Jaeger UI at **http://localhost:16686** to see waterfall trace visualizations.

### Prometheus + Grafana (Metrics & Dashboards)
The Go app exposes 15+ custom metrics on a separate internal port (`:9091`):
- `payment_requests_total` - Counter of all payment operations by type and status
- `http_request_duration_seconds` - Histogram of API latency (P50, P90, P99)
- `circuit_breaker_trips_total` - Counter of circuit breaker activations per PSP
- `webhook_processing_duration_seconds` - Histogram of webhook processing time
- `go_goroutines` - Active goroutine count

Access Grafana at **http://localhost:3000** (admin/admin) with a pre-provisioned **Payment Orchestrator** dashboard.

## Security and Compliance

Security is baked into the infrastructure and application layers:
* **Keyless Authentication**: GCP Workload Identity Federation replaces long-lived service account JSON keys.
* **Secret Management**: GCP Secret Manager holds database passwords and PSP API keys. Kubernetes External Secrets Operator injects them as ephemeral environment variables.
* **Network Isolation**: Cloud SQL and Redis run on private IPs without public internet access. NetworkPolicy restricts pod-to-pod communication.
* **Vulnerability Scanning**: CI/CD pipelines run Trivy and Govulncheck on every commit to block vulnerabilities from entering production.
* **Zero Trust APIs**: Strict Merchant API key validation and Rate Limiting (100 req/s) via Redis to prevent DDoS.
* **Container Hardening**: Non-root user, read-only filesystem, dropped capabilities, minimal Alpine base image.

## Local Development Setup

To run the full application with the observability stack locally:

```bash
# 1. Clone the repository
git clone https://github.com/Slambot01/resilient-settlement-orchestrator.git
cd resilient-settlement-orchestrator

# 2. Setup Environment Variables
cp .env.example .env

# 3. Spin up the full stack (7 containers)
# App, Postgres 16, Redis 7, Pub/Sub Emulator, Jaeger, Prometheus, Grafana
docker-compose up -d --build

# 4. Verify Health
curl http://localhost:8080/healthz

# 5. Create a test payment
curl -X POST http://localhost:8080/v1/payments \
  -H "Authorization: Bearer dev-admin-key" \
  -H "Content-Type: application/json" \
  -H "Idempotency-Key: test-001" \
  -d '{"amount":10000,"currency":"INR","order_id":"test-order-1","merchant_id":"merchant_abc"}'
```

### Run the Tests

The service and middleware tests use a real Postgres and Redis (the same setup CI uses); without `DB_HOST` and `REDIS_HOST` they are skipped.

```bash
docker run -d --name pg-test -e POSTGRES_USER=payment_user -e POSTGRES_PASSWORD=test_password \
  -e POSTGRES_DB=payment_orchestrator_test -p 55433:5432 postgres:16-alpine
docker run -d --name redis-test -p 56379:6379 redis:7-alpine

DB_HOST=127.0.0.1 DB_PORT=55433 DB_USER=payment_user DB_PASSWORD=test_password \
DB_NAME=payment_orchestrator_test DB_SSL_MODE=disable REDIS_HOST=127.0.0.1 REDIS_PORT=56379 \
go test -race ./...
```

### Access the UIs
| Service | URL | Credentials |
|---------|-----|-------------|
| **Payment API** | http://localhost:8080 | `Authorization: Bearer dev-admin-key` |
| **Jaeger (Tracing)** | http://localhost:16686 | - |
| **Grafana (Dashboards)** | http://localhost:3000 | admin / admin |
| **Prometheus** | http://localhost:9090 | - |

## Helm Chart Deployment

The project includes a production-ready Helm chart for Kubernetes deployment:

```bash
# Lint the chart
helm lint helm/payment-orchestrator

# Preview rendered templates (dev)
helm template my-release helm/payment-orchestrator \
  -f helm/payment-orchestrator/values-dev.yaml

# Preview rendered templates (production)
helm template my-release helm/payment-orchestrator \
  -f helm/payment-orchestrator/values-prod.yaml \
  -n payment-system

# Deploy to a cluster
helm install payment-prod helm/payment-orchestrator \
  -f helm/payment-orchestrator/values-prod.yaml \
  -n payment-system --create-namespace
```

### What the Helm Chart Includes
| Resource | Purpose |
|----------|---------|
| **Deployment** | App container + Cloud SQL Auth Proxy sidecar |
| **Service** | ClusterIP with HTTP (80) and metrics (9091) ports |
| **Ingress** | GCP HTTPS Load Balancer with optional TLS |
| **HPA** | Auto-scales 2→15 pods based on CPU/memory |
| **PDB** | Ensures minimum availability during node drains |
| **NetworkPolicy** | Firewall: ingress from LB, egress to DB/Redis/PSPs/Jaeger |
| **ExternalSecret** | Syncs GCP Secret Manager → K8s Secrets |
| **ServiceAccount** | GKE Workload Identity for keyless GCP auth |

## Performance Benchmarks

Load tested with [hey](https://github.com/rakyll/hey) using 10,000 requests at 50 concurrent connections against a local setup.

| Metric | Value |
|---|---|
| **Throughput** | 302 req/sec |
| **Avg Latency** | 153ms |
| **P90 Latency** | 203ms |
| **P99 Latency** | 517ms |
| **Success Rate** | 99.98% |

Note: The 0.02% error rate is intentional. The built-in Mock PSP simulates a 95% authorization success rate to validate the application's circuit breaker and retry logic under realistic failure conditions.

## License

MIT License
