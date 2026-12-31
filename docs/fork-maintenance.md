# Fork Maintenance

This fork is maintained as a customized product based on official upstream. Dedicated local features and substantial UI changes are allowed and may remain long term. The goal is to preserve upstream compatibility where practical and keep integrating official updates while retaining our required customization.

## Customization Principles

- Prefer focused changes and existing extension points when they satisfy the product need; upstream acceptance is not a prerequisite for local features.
- UI layout, navigation, and workflows may change substantially. Continue following the shared-component reuse, i18n, accessibility, and protected-attribution rules in `AGENTS.md` and `web/AGENTS.md`.
- Preserve existing upstream API contracts, setting meanings, and persisted-data formats where practical. Prefer explicit extension fields, settings, or endpoints for dedicated behavior.
- Record any necessary incompatibility, affected consumers, migration and rollback approach, validation, and upstream-sync impact in the change summary or PR description.
- Keep local customization distinct from urgent temporary patches. Only temporary patches require entries in `docs/patches.md`; permanent local features do not need an expected official replacement.
- Upstream synchronization must preserve intentional local behavior. Resolve conflicts by comparing both implementations, integrating relevant upstream fixes, and retaining the required local differences.

## DesireCore text gateway

Use an isolated preview workload and an empty database for the first check. This change adds no migration. An older deployment may still run migrations from the intervening base releases. In particular, do not point an rc.52 preview binary at a shared rc.45 database. Disable periodic upstream tests, outbound notifications and payment callbacks in the fixture. Keep the workload off production ingress.

Set `DESIRECORE_GATEWAY_V1=true` and restart. A POST to `/v1/messages`, `/v1/chat/completions` or `/v1/responses` opts in with exactly one `X-DesireCore-Error-Version: 1` header. Other callers retain the existing error and retry policy. The gateway reserves this header and `X-New-Api-Request-Id` against upstream overrides. Negotiated HTTP and SSE responses return version 1, the gateway request ID in both `X-New-Api-Request-Id` and `X-Oneapi-Request-Id`, and the native protocol payload. Header names are case insensitive. Treat the extension as trusted only on the official configured endpoint with matching headers and ID.

On failure, the native `error` object and `desirecore` are siblings. For example, two confirmed provider refusals on Messages return HTTP 429 with a fresh ID in place of `example-1`.

```json
{"type":"error","error":{"type":"rate_limit_error","code":"upstream_rate_limited","message":"Too many requests. Please try again later."},"desirecore":{"version":1,"request_id":"example-1","reason":"upstream_rate_limited","acceptance":"not_accepted","outcome":"failed","fallback":"exhausted","replay":"forbidden"}}
```

Messages and Responses use `event: error` after streaming starts. Chat Completions sends an error data frame followed by `[DONE]`. An error overrides a trailing terminator. A missing terminal after text is `stream_interrupted` with `accepted/incomplete`. A tool delta indicates `accepted/unknown`. A heartbeat alone leaves acceptance unknown. Cancellation can leave no final response. The gateway updates affinity only on successful delivery with a complete protocol outcome. A repair marked `conditional` requires the caller to check its own state, cancellation and budget. It does not authorize an automatic replay or establish whether a charge was posted.

### Selecting a backup

Enable `RetryTimes=1` in the isolated instance's system options and configure `DESIRECORE_TEXT_FALLBACK_ROUTES` using the example in [the environment template](../.env.example). The list maps one exact authorized `group`, `model` and `path` to `channels`. Replace the example IDs with the local channel IDs. The administrator must verify that all listed channels serve the same model revision, pricing, context window and text features on that protocol. Give every shared quota pool, credential or common failure source the same opaque `domain`. Never put a credential or provider address in this list. A tool request can initially select a listed channel only when `tools` is explicitly true. It is never replayed. A malformed or duplicate route disables backup selection. With no matching rule, negotiated text requests have one attempt.

- The first selection still uses existing pins, affinity, group, model, path, priority and weight. An empty selection checks configured and enabled abilities within the allowed groups. A missing model yields 404, disabled supply or incompatible routes yield 503, and failed lookups yield `routing_error`.
- A backup is possible for a plain text request up to 1 MiB. A Responses request must explicitly set `store:false`. Messages text blocks in `system` and `messages` may carry only the optional `cache_control` hint with `type:"ephemeral"` and optional `ttl:"5m"` or `ttl:"1h"`. Unknown or duplicate fields disqualify the block. Only a confirmed pre-connection dial refusal, or an original HTTP 429 with a recognized structured limit or quota code and operator-verified `reject_429:true`, can qualify. Enable that flag only when the upstream guarantees that the corresponding 429 means no execution. Transport ambiguity, conflicting status mappings, strict binding, plugins, pass-through, a committed response and cancellation stop automatic switching.
- The gateway excludes the failed channel and domain, identical keys or base URLs, different adapters or model mappings, multi-key channels and request overrides. Existing priority and weight choose among the remaining authorized candidates. At most one backup may start within eight seconds of request entry. The original request deadline and cancellation govern generation and streaming.
- One confirmed eligible refusal cools the affected domain for 15 seconds in this process, scoped to group, model and path. Normal selection resumes on the first request after expiry. Multiple replicas maintain independent cooldowns. The mechanism does not reactivate administratively disabled channels.

Native [MiMo ASR seconds](#mimo-asr-seconds) shares the Chat URL. Its existing policy owns the channel allowlist, billing group, retry budget and single reservation. With version 1, only an authenticated seconds reservation for a single user message with one inline audio block can use this policy for failover. The gateway also checks the original transport status and requires a confirmed connection refusal or a structured 429 limit or quota refusal. Verify that these refusals imply no execution before authorizing the speech channels. Mixed input, tools, ambiguous responses, committed output, cancellation and strict bindings prevent switching. Clients cannot select this policy with a header. For native seconds billing, the single-audio request can carry a language hint in `asr_options` consisting of just `language` set to `auto`, `zh` or `en`. The gateway preserves this hint before applying channel filters and overrides. An absent hint stays absent. The negotiated error envelope and the limit of one backup for ordinary text remain unchanged.

### Checking a preview and rolling back

Set `ERROR_LOG_ENABLED=true` and enable consumption logs. Use a synthetic high-priority A that returns a structured 429 and an independent lower-priority B. Group by the gateway request ID. In administrator logs, `other.admin_info.use_channel` shows the selected IDs and `other.admin_info.request_policy` records the attempt, decision, acceptance and outcome. Confirm one consumption row on B and one corresponding net debit to the wallet and token. The next turn should skip A until cooldown expiry. With both sources refusing, verify at most two sends, a single public failure and no net debit. With a 5xx or a cut stream, verify one send only and reconcile any charge against the actual usage log. A negotiated native Messages stream that closes or is cancelled before any non-ping event follows the existing failure refund path. The adapter skips local prompt estimation in this case. Confirm the wallet and token balances after the asynchronous operation. Delivered content and tool deltas retain the existing usage settlement behavior. The client cannot infer a refund from an error code.

Run `GOWORK=off go test ./controller ./service -run '^TestGatewayV1' -count=1` with disposable MySQL and PostgreSQL databases in `TEST_MYSQL_DSN` and `TEST_POSTGRES_DSN`. SQLite is built in. Run `go vet ./...`, `go build ./...` and `make test` after upstream merges. Recheck relay middleware order, body replay, request policy, stream terminators, affinity and billing.

To stop switching while retaining safe errors, clear `DESIRECORE_TEXT_FALLBACK_ROUTES` and restart. To restore the previous public behavior, unset both gateway variables, restore the prior retry option and restart. For an isolated preview, withdraw its test route and retire the workload with its disposable database. Never roll an older binary onto a database upgraded by a newer base release without a verified restore procedure.

## DesireCore trial video access

Video generation may use only eligible, non-trial credits, including paid and promotional credits. A mixed wallet must cover the full video price without its trial balance. The Cloud API owns eligibility, batch accounting and reservations. The gateway keeps the existing token and model checks.

1. Deploy the Cloud API policy endpoint, ledger migrations and usage-log reader before the gateway. Provision a dedicated shared secret of at least 32 characters. Keep the endpoint internal. Use HTTPS, or loopback or a protected `*.svc.cluster.local` service network with transport encryption.
2. Set `DESIRECORE_VIDEO_POLICY_URL` to the full internal URL ending in `/api/internal/video-access` and inject `DESIRECORE_VIDEO_POLICY_TOKEN` from the secret store on every gateway replica. Leave both unset only for deployments without this feature. Enable consumption logs on every replica and check that the Cloud API reads both charges and refunds. Review custom models and aliases before routing traffic. For models without an `openai_video` declaration and ambiguous channel mappings, list every public video name in `DESIRECORE_VIDEO_MODELS` (comma-separated, case-insensitive exact names).
3. Verify each replica can reach the policy endpoint. Using an existing user token, verify a trial-only request returns HTTP 403 with `error.code=trial_video_disabled` before a job or charge is created. Verify the same rejection when only the combined trial and regular balance would cover the price. Verify a wallet with sufficient promotional or paid funds can generate a video, that only eligible funds are charged and that the reservation closes on log ingestion. Check a failed submission releases its hold and a later refund is credited once. Check image generation and fetching existing jobs remain available. Set `DESIRECORE_TRIAL_ISSUANCE_ENABLED=true` on the Cloud API only after all replicas pass. Leave it disabled during rollout. It controls new trial bindings only.
4. Before rollback, suspend new trial issuance. Keep the gateway policy and ledger reader active until all trial balances and in-flight video reservations have been reconciled. Remove gateway configuration before retiring the endpoint.

The gateway posts the authenticated numeric `newapiUserId` with a separate bearer credential and never forwards the client's body or credentials. It checks each video submission, including remix, Midjourney video, registered plugin models and Responses WebSocket creates. It never follows redirects. Incomplete configuration, timeouts (2 seconds), non-200 responses, oversized responses (over 1 KiB), and invalid decisions return HTTP 503 with `video_policy_unavailable` for video submissions only. An HTTP 200 decision must be `{"allowed":true}`, `{"allowed":false,"reason":"trial_video_disabled"}` or `{"allowed":false,"reason":"insufficient_quota"}`. The last response preserves the standard `insufficient_user_quota` error for an ordinary shortfall.

Each policy operation uses the same endpoint.

- Check access with only `newapiUserId` before selecting a channel.
- Before a wallet charge, add `operation: "reserve"`, a fresh gateway-generated UUID in `reservationId` and two amounts in gateway quota units. `targetQuota` is the positive amount required for the charge. `walletQuota` is the current server-side wallet balance, including any debit from an earlier attempt, before applying the new charge. A wallet read failure blocks the reservation. A more expensive retry raises the same reservation to the larger target. A reservation does not authorize spending trial credits.
- If the request fails before charging, the result costs zero or the initial reservation response is inconclusive, send `operation: "release"` with the same user and ID, omitting the amount. A release must be idempotent. Reconcile failed releases from the gateway's operational logs.
- Successful wallet charges carry `other.video_charge=true` and `other.video_reservation_id` in the consumption log. The Cloud API closes the full reservation and posts the actual charge as one ledger transaction. A later positive task adjustment reserves only the difference under a fresh UUID. Refunds carry the video flag and task ID. If an increase cannot be authorized after upstream acceptance, the gateway retains the secured amount and reports the unpaid difference for reconciliation. Check unresolved holds against actual tasks and logs before releasing them. For an initial plugin submission the original reservation UUID remains in the stored task billing context. A token adjustment failure after wallet settlement requires token reconciliation and leaves the wallet event intact. If log insertion fails, use the gateway alert with the user, task, reservation and settled amount to reconcile the ledger.

After upstream sync, run `go test ./middleware ./controller ./service ./relay ./relay/common ./router ./i18n ./model -count=1` and verify new video entry points authorize before routing and before payment. Run `TestVideoWalletTaskSettlement` and `TestVideoTaskWalletSettlement` on SQLite, MySQL and PostgreSQL using the existing task database test settings.

## DC Jev decision routing

The domestic gateway can expose `dc-jev` on `POST /v1/systemone` with the optional [dcjev plugin](../plugins/optional/dcjev/plugin.js). It uses the existing task API, billing engine and channel retry policy. No host migration or change to the original TypeSafe and domestic model routes is required.

1. Install the plugin on the domestic gateway only. Apply the tiered billing expression for `dc-jev` from [deployment.json](../plugins/optional/dcjev/deployment.json). The file contains channel settings without credentials. It is also the fixture for `go test ./controller -run '^TestDCJevNativeFailover$' -count=1`.
2. Create four dedicated channels with the same groups as the existing Jev route. Use each original channel's own credential. Set the only model to `dc-jev`, leave model mapping empty and bind only `dcjev`. The three direct vendor channels use type 61. The type 60 channel uses the task extension for the existing G gateway. Keep automatic channel disabling off for these copies so the priority list stays stable during retries.
3. In descending priority the plugin calls SiliconFlow Kev-4b, Doubao Seed Lite, Ant LingDT 27B and TypeSafe Jev via G. Check that three retries are already available. The host handles retryable failures such as 429 and 503. A valid refusal or low confidence completes the request. The domestic retry policy stops on 400, 408, 504 and 524. Only the successful provider's input counts toward settlement. Wallet admission still needs positive credit for the free tier and enough for a reservation on a paid tier.
4. Verify the four success paths, final answer model `dc-jev`, usage, refunds and the original routes before publishing the account model. Publish **DC Jev** as a decision-only model with protocol `system-one` and path `/systemone` relative to the account API base ending in `/v1`. Use the same audience as the existing Jev model. Do not advertise a guaranteed zero price.

To roll back, withdraw the catalog entry first and then disable only the four dedicated channels and the optional plugin after requests drain. Leave the original channels, credentials, group settings and global retry policy unchanged.

## Branch Roles

- `upstream/main`: clean official upstream mirror. Sync official upstream only. Do not set it as the product default.
- `desirecore/main`: repository default and long-lived customization and production integration branch. It contains dedicated local features, UI changes, and any temporary patches that are not yet upstream.
- `feature/<topic>` or `fix/<topic>`: local feature or redesign branch, based on the customization branch and integrated back into it.
- `vendor/pr-<number>`: raw imported external PR branch. Do not add local edits here.
- `compat/pr-<number>`: local compatibility layer for a specific imported PR.
- `hotfix/<topic>`: urgent local fix unrelated to a specific external PR.

If a different deployment branch name is used, update `docs/patches.md` in the affected patch entries.

These roles describe the intended workflow; changing this policy does not create, switch, or rewrite Git branches.

## One-Time Remote Setup

Configure the official repository as `upstream` in local clones that need to sync official changes:

```bash
git remote add upstream https://github.com/QuantumNous/new-api.git
git fetch upstream
```

Do not commit local git remote configuration; it lives in `.git/config`.

## Sync Official Upstream

Keep `upstream/main` clean and fast-forwardable when possible:

```bash
git fetch upstream
git switch upstream/main
git merge --ff-only refs/remotes/upstream/main
git push origin upstream/main
```

If fast-forward is not possible, stop and inspect why `upstream/main` diverged before resolving.

## Integrate Upstream into the Customized Product

After updating the upstream mirror, integrate it into the customization branch:

```bash
git switch desirecore/main
git merge --no-ff upstream/main
```

Review changes to shared APIs, settings, migrations, billing, authentication, and frontend components against the local customization. Preserve required local features and UI workflows while incorporating upstream fixes. Run the affected checks required by `AGENTS.md`, including the real database matrix when database behavior is affected.

For shared customization branches, prefer merge commits over rebasing to avoid rewriting history. Avoid unrelated formatting or structural changes that increase future merge conflicts without serving a product requirement.

## Import an Existing Upstream PR

When a PR already exists against official upstream:

```bash
git fetch upstream pull/<number>/head:vendor/pr-<number>
git push origin vendor/pr-<number>
```

Open a PR inside this fork from `vendor/pr-<number>` into `desirecore/main`.

## Import a Contributor Fork Branch

When the source is another fork and branch:

```bash
git remote add contributor-<name> <contributor-repo-url>
git fetch contributor-<name>
git switch -c vendor/pr-<number> upstream/main
git merge --no-ff contributor-<name>/<branch>
git push origin vendor/pr-<number>
```

Use a stable branch name under `vendor/` even if the external branch name is temporary.

## Merge Temporary Patches for Deployment

Before merging into a deployment branch:

- Add or update the patch entry in `docs/patches.md`.
- Confirm whether the patch changes database schema, persisted config, billing/quota behavior, logs, channel config, model mapping, or API response format.
- Confirm rollback behavior with existing data.
- Run the relevant backend/frontend checks for the affected area.

Merge with provenance preserved:

```bash
git switch desirecore/main
git merge --no-ff vendor/pr-<number>
```

If local fixes are needed, put them on a separate branch such as `compat/pr-<number>` and merge that branch after the vendor branch.

## Data Compatibility Rules

Local customization and temporary patches should preserve compatibility with upstream data and future migrations where practical. Temporary patches must also keep a viable rollback path.

- Prefer additive migrations: new tables, new nullable columns, new indexes, and new settings keys.
- Avoid column/table drops, renames, type changes, enum meaning changes, and irreversible data rewrites.
- If two implementations may store different data shapes, support reading both shapes before writing only the new one.
- Use dual writes when a rollback or official replacement needs old and new data to coexist.
- Keep feature toggles or config gates for behavior that may need emergency disablement.
- Never assume the official replacement PR will use the same schema or setting keys.

## Replacing Temporary Patches with Official Behavior

When upstream merges an equivalent feature:

```bash
git fetch upstream
git switch upstream/main
git merge --ff-only refs/remotes/upstream/main
git push origin upstream/main
git switch desirecore/main
git merge --no-ff upstream/main
```

Then compare the local deployment delta:

```bash
git log --cherry --oneline upstream/main...desirecore/main
git diff upstream/main...desirecore/main
```

For shared deployment branches, prefer merging `upstream/main` into `desirecore/main` over rebasing to avoid rewriting history. For a cleaner cutover, create a new deployment branch from `upstream/main` and merge or cherry-pick only the local patches that still matter.

After validation:

- Remove or revert redundant temporary local deltas that upstream now covers; retain dedicated local behavior that is still required.
- Keep harmless historical database columns unless a separate, tested cleanup migration is required.
- Mark the patch as `Superseded` or `Removed` in `docs/patches.md`.
- Record the official PR or commit that replaced it.

## Patch Review Checklist

Use this checklist before merging a temporary external PR:

- Source PR/repository and exact commit range are recorded.
- Imported code is isolated from local compatibility changes.
- Database changes are additive or have an explicit compatibility plan.
- Billing/quota changes preserve non-negative, bounded charges.
- API behavior changes are documented for callers.
- Rollback plan works without dropping production data.
- Official replacement path is identified when known.
- Tests or manual verification are recorded in the PR.


## Product Release Policy

The current product baseline is [v1.0.0-rc.52-desirecore.1](releases/v1.0.0-rc.52-desirecore.1.md). See the [DesireCore gateway plan](plans/2026-12-18-desirecore-gateway-simplification.md) for the next phase. Existing `main`, `deploy/main`, and `codex/*` branches remain historical references; do not merge them wholesale into the product baseline. New branches use `feature/`, `fix/`, or `release/`, never `codex/`. Record release candidates as `release/<version>` and freeze each published version with an immutable annotated Git tag.

Versions retain the official baseline and a product revision, for example `v1.0.0-rc.45-desirecore.1`, then `.2`; a new official baseline starts its product revision at `.1`. Keep the New API name, license, and QuantumNous attribution intact. Product releases do not imply deployment to production.

CI runs on PRs, product/release branch pushes, manual requests, and calls from the release publisher. The publisher resolves a source commit, requires the matching release tag and upgrade guide, then verifies that exact commit before building. It pushes native `linux/amd64` and `linux/arm64` images directly to `ghcr.io/desirecore/new-api` and `registry.solar-corona.cn/desirecore/new-api`. The images record the exact release version in VERSION and OCI labels. GHCR uses the workflow's `GITHUB_TOKEN`. The self-hosted registry uses the GitHub Actions secrets `RIMIAN_REGISTRY_USERNAME` and `RIMIAN_REGISTRY_PASSWORD`, scoped so the publisher can read and write images and Cosign signatures for `desirecore/new-api`.

Rerun an interrupted publication with the same source and release version. If a versioned architecture image exists in only one registry, the workflow checks its platform and source labels and copies it by digest to the other. It refuses conflicting images or indexes. The workflow checks each native image's reported version and verifies the Cosign signatures for both architecture digests and the multi-architecture index in both registries before publishing the GitHub Release.

The GitHub Release publishes `UPGRADE.md`, `release-metadata.json`, and `SHA256SUMS` together. The metadata records digest-pinned references under `images.ghcr` and `images.rimian`, each with `index`, `amd64`, and `arm64` entries. Use the index reference for deployment. A partial GitHub Release stays in draft and can be resumed. Keep published tags and assets intact, and use the metadata attached to the original Release to reference an older build.

Use the workflow from the release branch or product branch explicitly; the workflow's source-ref input is distinct from the dispatch ref. Protect the product branch with required backend, frontend, and database checks, and use PRs for later changes. Keep upstream workflows for provenance and compatibility; their tag filters exclude desirecore release tags to prevent duplicate publication.

For the rc.45 release, see its [historical upgrade instructions](releases/v1.0.0-rc.45-desirecore.1.md).

### MiMo ASR seconds

The `MiMoASRBilling` option is absent by default. Only native, non-playground Chat requests for `mimo-v2.5-asr` with unchanged billing identity participate. Keep existing token pricing available for shadow and rollback. Use the actual channel ID and local price per hour, in the currency corresponding to one quota unit. These illustrative IDs must be replaced.

| Scope | Option JSON |
| --- | --- |
| Legacy | `{"mode":"off"}` |
| Legacy charge with admin-only comparison | `{"mode":"shadow","channel_id":1,"price_per_hour":0.5}` |
| One pilot, shadow for others | `{"mode":"seconds","channel_id":1,"price_per_hour":0.5,"pilot_user_id":2}` |
| All eligible users | `{"mode":"seconds","channel_id":1,"price_per_hour":0.5,"all_users":true}` |
| All eligible users, multiple channels | `{"mode":"seconds","channel_ids":[1,2],"price_per_hour":0.5,"all_users":true}` |

Use exactly one channel field. The nonempty list admits distinct positive IDs, with normal channel priority and weights. On retry the gateway retains the billing group and tries an eligible channel it has not attempted. Explicitly test `mimo-v2.5-asr` on native Chat channels to verify the upstream seconds before automatic recovery. See [multi-channel rollout and rollback](releases/v1.0.0-rc.52-desirecore.8.md) before enabling this option.

After each reload, verify [the rollout checks](releases/v1.0.0-rc.52-desirecore.5.md) on fresh requests. The reservation freezes the policy and uses the duration of one inline MP3/WAV rounded up plus one second. The provider can report an additional second near audio frame boundaries. Only a completed response with consistent positive integer `usage.seconds` within that bound settles. Repeated cumulative SSE snapshots count once. Missing or invalid evidence releases the reservation and emits an error. No token fallback applies to a seconds reservation. The final quota is rounded once per request after multiplying seconds, hourly price, group ratio and quota per unit and dividing by 3600.

Preserve the pre-reservation hook, channel retry reset, raw JSON and SSE observation before DTO conversion and exclusive settlement on upstream merges. Shadow results live only under `admin_info.mimo_asr`. Seconds logs retain the original token counts for diagnostics and publish `asr_duration_seconds`, `asr_input_ms`, `asr_price_per_hour` and `asr_billing_unit`. No extra consumption record is generated.
