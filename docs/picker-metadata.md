# Self-updating model metadata

Subrouter publishes model descriptions and comparable USD API reference
rates. Pi displays the same benchmark on API and subscription routes without
its own registry. Neither descriptions nor rates affect discovery, routing,
or billing.

## What to show on each route

- **API list price:** the published tariff for the eligible metered route.
- **Subscription overage:** the published tariff for eligible use beyond the
  included allowance. Show it in its published units and name the condition.
- **Subscription quota rate:** a published consumption formula for the included
  allowance, such as Z.ai's quota credits. This is not a monetary charge.
- **API reference:** the standard API list price for the same model. This is
  the comparison price on every route, including subscription-only routes.
  It is not the selected account's bill. Compare the same token band.

Show included usage as quota, separately. Do not convert credits or percentage
points into dollars. If a provider does not publish a matching rate, show
“Not published,” not zero. A plan fee is not a per-model token rate.

For example, a Codex subscriber can see an OpenAI API reference of $2 input
and $10 output per million short-context GPT-6.2 Sol tokens, alongside their
included quota. The Codex credit rate is separate. Do not emit it until a
structured source supplies it. A subscription feed's zero USD rate is not
evidence that overage or plan use is free.

## Catalog fields

Keep optional `profile: {summary, source, verified_at}`. `summary` is a short
sourced description, not an inferred capability or strength score. If the
source is a secondary feed, attribute it to that feed, not to the publisher.

Each optional `pricing` entry has `kind` (`api`, `api_reference`,
`subscription_overage`, or `subscription_allowance`), `unit` (`USD` or `credit`),
`input_per_million`, `output_per_million`, `pool`, `source`, and `verified_at`.
`pool` is the public route ID the picker is describing. For `api_reference`, the
source names the tariff; `pool` does not assert that it applies to that route.
Use `applicability` for a short display condition and `terms_source` for a
separate provider page specifying who pays the rate.

Put context bands in `input_tokens: {min_inclusive?, max_inclusive?}`. Bounds
are integer counts of request input tokens; an absent bound is open. Publish
both documented bands rather than making the lowest rate look universal. For
[Claude Haiku 5.5][anthropic-shard], the first USD band is $0.10/$0.50 with
`{"max_inclusive":100000}`; the second is $0.50/$2.50 with
`{"min_inclusive":100001}`. Conditions such as off-peak hours or plan eligibility
are display text, not bill calculation rules.

```json
{
  "kind": "api_reference",
  "unit": "USD",
  "input_per_million": 2,
  "output_per_million": 10,
  "input_tokens": {"max_inclusive": 272000},
  "pool": "codex",
  "source": "https://models.dev/experimental/v2.0/providers/openai.json",
  "verified_at": "2026-12-20"
}
```

The rates are per million uncached text input and output tokens. They do not
cover cache charges, unspecified speed modes, or negotiated terms. Both rates
must be known, finite, and nonnegative. Publish zero only if the source says
zero. Use HTTPS sources and UTC dates (`YYYY-MM-DD`).

Add optional `effort: {default_level?, levels?: [{id, description}], source,
verified_at}`. Keep `thinking_levels` as the selectable set. Both the default and
any annotated level must be in that set and supported by the transport and
runtime. On a mixed route omit defaults or descriptions when the eligible
sources disagree. This is the upstream effort default, not Pi's chosen model
or effort preference.

## Automatic refresh

Use structured APIs and feeds only. Do not scrape HTML, Markdown, or pricing
tables. Prefer the admitted route's live catalog and use a structured secondary
feed for attributed API references and missing descriptions. Fetch only the
provider data relevant to configured routes. Keep source adapters, not
per-model data, in git.

Fetch fixed public URLs without credentials, time out requests, cap response
sizes, and use conditional requests where supported. Check sources at startup
and every six hours. On fetch or parse failure, keep the last valid claims for
up to 48 hours after the last successful source check, then omit them. Pi keeps
showing the original verification date in Details; there is no wire `stale`
flag. A successful refresh that withdraws a claim removes it immediately. A
format change may require a parser fix; never guess rates to preserve coverage.

Join only after discovery, using the publisher and exact released model ID.
Accept aliases only when the publisher identifies them as the same release.
For a route tariff, also match the admitted route and billing channel. Do not
infer the billing channel from credential type alone: a subscription can use a
token. If plan eligibility is unknown, use only a labeled API reference, if
available. Metadata refreshes never make a model eligible or issue credentials.

Publish one immutable snapshot per successful update. Catalog requests read it
locally; they do not wait for public sources. Sort entries deterministically,
and let the existing catalog ETag hash the enriched rows. Track source-check
freshness separately from `verified_at` so unchanged claims do not churn the
catalog tag on every check.

## Verified feeds and first providers

`sr status --json` on the selected configuration reported Claude, Codex, Kimi,
Qwen OAuth, and Qwen Token Plan. Start with those. The probe fetched
[Models.dev's experimental provider JSON shards][model-index] and got `304`
when it rechecked each shard with its ETag. The six shards checked ranged from
about 11 to 150 KB each, compared with 7.1 MB for the full v1 feed.

| Configured route | Verified structured data and limits |
| --- | --- |
| Claude | The [Anthropic shard][anthropic-shard] returned descriptions and USD API references, including both Haiku bands with `context.gt: 100000`. The first-party Models API schema gives identity and capabilities, not descriptions or rates. No structured subscription tariff was verified. |
| Codex | The [official Codex model JSON][codex-models] supplies descriptions and effort guidance by exact release; expose only efforts supported by live discovery and Pi. The [OpenAI shard][openai-shard] supplies USD API reference bands. No structured Codex credit-rate feed was verified. |
| Kimi | The [Kimi Code shard][kimi-shard] and [Moonshot API shard][moonshot-shard] join `k3` to `kimi-k3` through a shared `canonical_id` and release date. Use the API price, not the plan's 0/0 placeholder. |
| Qwen Token Plan | The [Token Plan shard][qwen-shard] and [Model Studio shard][alibaba-shard] expose a shared `canonical_id` and release date for `qwen4-max`; use the API price as reference, not the plan's 0/0 placeholder. |
| Qwen OAuth | Use the existing live route catalog. The probe did not establish a matching product-specific feed or tariff for the OAuth endpoint; do not inherit Token Plan terms. |

Later providers have useful leads. The [OpenRouter catalog][openrouter] and
[Zen catalog][zen] returned live JSON descriptions and prices. [Grok's API][grok]
documents token prices, context thresholds, and effort fields. [Fireworks'
management API][fireworks] documents per-tier SKU prices. Both require keys;
the probe verified the API schema, not an authenticated price response.
Models.dev is a community feed, not the source of eligibility or actual charges.

## Release-day discovery

New releases on supported protocols must be selectable as soon as the live
eligible upstream catalog advertises them, even while every enrichment source
is unavailable. Show the live ID and technical facts first; add enrichment on
refresh when the source catches up. A feed cannot make an undiscovered model
eligible.

Codex discovery currently sends a fixed client version (`0.177.3`). Test
whether that pin hides releases requiring newer clients. Fix that in discovery
without advertising unsupported capabilities; metadata cannot remove the gate.

## Verification

Share one producer fixture with Pi: subscription-only Codex Sol showing a
labeled USD reference, and Haiku showing both input bands. Include real effort
guidance if present in gateway discovery. Test an older response without
metadata too. Keep credit overage out of the producer fixture until a
structured source provides it.
Add a mixed API/subscription case, a newly introduced model, a retired binding,
and loss of route eligibility. Drive source fixtures through changed prices,
unchanged conditional refreshes, missing claims, malformed input, and expiry.
Check that a metadata-only change invalidates the catalog ETag.

[model-index]: https://models.dev/experimental/v2.0/index.json?include=openai-codex
[anthropic-shard]: https://models.dev/experimental/v2.0/providers/anthropic.json
[codex-models]: https://raw.githubusercontent.com/openai/codex/main/codex-rs/models-manager/models.json
[moonshot-shard]: https://models.dev/experimental/v2.0/providers/moonshotai.json
[openai-shard]: https://models.dev/experimental/v2.0/providers/openai.json
[kimi-shard]: https://models.dev/experimental/v2.0/providers/kimi-code-plan-cn.json
[qwen-shard]: https://models.dev/experimental/v2.0/providers/alibaba-token-plan.json
[alibaba-shard]: https://models.dev/experimental/v2.0/providers/alibaba.json
[openrouter]: https://openrouter.ai/api/v1/models
[zen]: https://opencode.ai/zen/v1/models
[grok]: https://docs.grok.com/developers/rest-api-reference/inference/models
[fireworks]: https://docs.fireworks.ai/api-reference/list-models
