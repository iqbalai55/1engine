# 1engine

1engine is a unified platform for AI inference and GPU computing. It brings together GPU infrastructure management, AI workload deployment, model-serving endpoints, and scalable compute jobs behind one customer-facing service. The backend provides a common integration layer for supported infrastructure and runtime platforms, so customers can manage workloads across providers through consistent account, usage, and billing services.

The service manages customer accounts, provider integrations, GPU usage records, configurable pricing, prepaid credits, and payments. It uses Go 1.26, Gin, and PostgreSQL.

The current release includes dstack integration. Beta9 is a planned provider integration. GPU usage intervals are recorded, but customer charges stay disabled until the deployed dstack version's instance price is verified on a live instance.

## Run the service

1. Copy `.env.example` into the deployment secret store and replace every sample value. Register a Google OAuth web client and set `GOOGLE_CLIENT_ID`, `GOOGLE_CLIENT_SECRET`, and `GOOGLE_REDIRECT_URL` to its credentials and redirect URI. Portal sign-in uses only that Google client.
2. Configure PostgreSQL with TLS and a database role that can create the extension and schema objects in the migration.
3. Confirm that the installed dstack release supports `POST /api/users/refresh_token` and returns `creds.token` to an admin. Token refresh uses the dstack admin credential only on the dstack admin API. Customer requests use the returned tenant token.
4. Set `DSTACK_CUSTOMER_TOKEN_MODE=admin_refresh`. Provisioning fails closed if the installed dstack does not support this operation.
5. Run `go run ./cmd/server` from the repository root.

Set `PROVIDER_BACKENDS_FILE` to a read-only YAML file with one or more dstack backend
definitions for `aws`, `gcp`, `nebius`, `runpod`, or `vastai`. The backend applies them to tenant
projects and restricts customer fleet and run plans to those configured providers. Restart
the service after editing the file. Each instance is charged the USD-per-hour price that dstack
reports for that instance, as dstack does, so provider and instance-type prices are not shared.

To run the backend with a self-hosted dstack server and PostgreSQL in Docker, use [`deploy/README.md`](deploy/README.md).

### Optional Creem checkout

Credit purchases use Midtrans by default. To also accept card payments through Creem, set
`CREEM_API_KEY`, `CREEM_WEBHOOK_SECRET`, and `CREEM_TOPUP_PRODUCT_ID`. `CREEM_API_URL`
defaults to `https://api.creem.io`, and `CREEM_SUCCESS_URL` defaults to
`<PUBLIC_BASE_URL>/dashboard/user/billing?payment=success`. Use `https://test-api.creem.io`
with a `creem_test_` API key for testing. Leave all five `CREEM_*` variables empty to keep
Creem disabled. Register the Creem webhook endpoint at
`https://<backend-domain>/v1/payments/creem/notification`.

The service applies pending migrations at startup. A custom IDR top-up uses `amount_idr` from Rp 18.000 to Rp 18.000.000 and converts at IDR 18.000 per credit rounded to 6 credit micros. Creem charges the USD cent equivalent rounded to the nearest cent. The backend is organized as a modular monolith around identity, tenancy, API keys, ledger, payments, compute, pricing, and dstack contexts. Each context owns its rules and persistence. HTTP handlers and server workers call context operations without issuing SQL. Cross-context operations pass the same transaction where one business action must update multiple contexts atomically. PostgreSQL adapters remain in the context packages, and `internal/store` owns connections, transaction query types, and migrations. The configured listener still needs a TLS-terminating reverse proxy.

## Bootstrap the provider account

Create a portal account through Google sign-in first. Then run the one-time command with the service configuration loaded, including `DATABASE_URL`.

```sh
go run ./cmd/provider-bootstrap provider-admin --email provider@example.com
```

The database permits one provider account. The command fails after the first successful bootstrap.

## Test

```sh
go test ./...
go vet ./...
```

PostgreSQL integration tests run when `TEST_DATABASE_URL` points at an isolated test database. They migrate the database and create test records. Run all database-backed packages serially.

```sh
TEST_DATABASE_URL='postgres://billing_test:secret@localhost:5432/billing_test?sslmode=verify-full' go test -p 1 ./internal/apikey ./internal/compute ./internal/store
```

Install `go-mutesting` and `jq`, then run mutation tests for Google sign-in, rate limiting, and API-key behavior. Arithmetic mutations are disabled because this mutator emits invalid Go for those expressions in the module. The command fails when a mutant survives or cannot be executed. It writes `report.json` and `go-mutesting-report.html` in the repository root.

```sh
go install github.com/avito-tech/go-mutesting/cmd/go-mutesting@latest
TEST_DATABASE_URL='postgres://billing_test:secret@localhost:5432/billing_test?sslmode=verify-full' ./scripts/mutation-test.sh
```

## Static analysis

SonarQube analyzes every push to `main` through `.github/workflows/sonar.yml` and fails the run when the quality gate fails. Pull requests run the same vet and test steps but are not analyzed, because SonarQube Community analyzes a single branch. The server is `https://code.bdforms.id`; the workflow reads its token from the `SONAR_TOKEN` repository secret. Project settings live in `sonar-project.properties`.

Run the same analysis locally. The coverage report is written to `coverage.out`, which the scanner reads per `sonar.go.coverage.reportPaths`.

```sh
go test -covermode=atomic -coverprofile=coverage.out ./...
docker run --rm -e SONAR_TOKEN -e SONAR_HOST_URL=https://code.bdforms.id \
  -v "$PWD:/usr/src" sonarsource/sonar-scanner-cli
```

## Billing limitation

The dstack observation worker records instance runtime intervals and charges each interval at the instance's reported price. The dstack metrics documentation defines `dstack_instance_price_dollars_per_hour` as the instance price in USD per hour, which is one price for the whole instance regardless of GPU count. The published instance schema does not state this. Keep customer charges blocked until one live instance confirms that its reported price matches the provider's console price for the same instance type. Then the provider marks the price verified with `PUT /v1/provider/price`, and charges start. Reservations at admission still use the verified rate from that endpoint.

## Main routes

- `GET /v1/auth/google/start` and `POST /v1/auth/google/callback` sign a portal account in with Google.
- `GET /v1/me`, `/v1/me/credits`, `/v1/me/usage`, and `/v1/me/purchases` read the signed-in tenant's data.
- `POST /v1/offers` lists rentable GPUs with their hourly price. It asks dstack for offers only, so it reserves nothing and needs no fleet.
- `POST /v1/api-keys`, `POST /v1/api-keys/{id}/rotate`, and `DELETE /v1/api-keys/{id}` manage customer keys.
- `GET /v1/ssh-keys`, `POST /v1/ssh-keys`, and `DELETE /v1/ssh-keys/{id}` register and revoke the public keys used for run SSH.
- `GET /v1/runs/{name}/ssh` returns the proxied SSH command for a running run. Customers reach their own container, never the GPU host.
- `POST /v1/credit-purchases` creates a fixed-package checkout through Midtrans Snap by default, or Creem when `payment_method` is `creem`. Send `package_credits` for a fixed package, or `amount_idr` for a custom top-up from Rp 18.000 to Rp 18.000.000. Credits are granted only after a verified settlement.
- `POST /v1/payments/midtrans/notification` and `POST /v1/payments/creem/notification` receive payment webhooks.
- `/v1/api/*` proxies allowlisted customer compute operations. Global and admin operations remain blocked.
- `/v1/provider/*` requires the provider account bootstrapped by the CLI.
