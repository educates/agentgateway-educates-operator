# 9. Cost budgets are reachable without a database, and the window was never a session

Date: 2026-09-06

## Status

Accepted

Amends [ADR-0003](0003-token-budgets-via-external-ratelimit.md).

## Context

ADR-0003 chose the external rate-limit service and rejected agentgateway's
per-key budgets, partly because "they require a database, which reintroduces
exactly what ADR-0001 removed", and noted that budgets "do not exist in the
Kubernetes-mode CRD".

Both statements remain true of the mechanism that ADR was assessing.
agentgateway's per-key budgets are a standalone-mode feature backed by SQLite,
absent from the Kubernetes CRDs entirely. Nothing about that has changed, and
this ADR does not revisit it.

What was not appreciated at the time is that a **cost** ceiling does not need
that mechanism. A rate-limit descriptor's cost is a CEL expression, and the
expression has access to the realized dollar cost of the request, priced by
agentgateway against its own built-in model cost catalog: per-provider input,
output, cache and reasoning rates with context-length tiers. A budget in
dollars is therefore expressible over the same global rate-limit path this
project already uses, keyed on the same session metadata.

That matters because token budgets have a real weakness. Every model draws from
one bucket at one token per unit, so an attendee on an expensive model consumes
far more of the shared provider budget than one on a cheap model for the same
nominal ceiling. Blast-radius control was the stated goal of ADR-0003, and a
ceiling that means different things for different models controls it unevenly.

A second thing surfaced while implementing this. The grant's `tokenBudget`
documented itself as a ceiling "for this session's lifetime", but the rendered
policy used an hourly window. An attendee in a two-hour workshop received two
full budgets. The documentation described something the enforcement had never
implemented, and no lifetime-scoped budget exists anywhere in this stack: the
rate-limit service offers fixed windows aligned to the Unix epoch and nothing
else.

## Decision

Cost budgets in US dollars, enforced as a **second descriptor** beside the token
one on the same policy, sharing its window and session key, with the ceiling
carried per attendee on the key registration.

No database, no SQLite, no persistence, no configuration of either.
**ADR-0001's no-persistence constraint is untouched**, and so is ADR-0003's
rejection of per-key budgets, which remain database-backed and standalone-only.

The token descriptor stays, and stays enforced. It is not replaced. A cost
descriptor can be skipped silently: agentgateway drops a descriptor whose cost
expression fails to evaluate or does not yield a non-negative integer, logging
at debug level only. That is not covered by `failureMode`, which addresses the
rate-limit service being unreachable rather than a descriptor being dropped, and
there is no feedback path back to this operator. The token descriptor's cost
defaults to the total token count with no CEL involved, so it cannot be skipped,
which makes it the backstop when a cost expression fails.

For the same reason the cost expression tests for the presence of a priced cost
before using it, and charges a flat $0.001 when a request could not be priced.
Charging nothing would leave the request unmetered, which is the failure the
whole feature exists to prevent.

**A model agentgateway has no price for refuses every key that carries a cost
budget.** The flat charge limits how many requests a budget allows, not what
they cost: on a model billed at $0.018 a request, a budget of $0.03 allows about
30 requests, which is $0.54. Charging those requests by token at a pessimistic rate
would follow their size, but it is a price list of our own by another name, and
it drains the budget of a local model that costs nothing. A refusal is plain,
and a cluster operator lifts it by giving the model a price.

The refusal is an authorization rule on the concrete model, which a request for
its alias meets as well. It can't be left to the gateway's policy, because
agentgateway knows what a request costs only once the provider has answered. So
the operator reads which models have a price from the gateway's `/v1/models`,
with a key of its own that lives in its memory only, and renders the rule on the
others:

- **Until a price is known**, a new model refuses, and so does one that now
  stands for another upstream model. A model already being served keeps what it
  has while the prices can't be read, and starts to refuse only once a second
  reading agrees, so a gateway pod that is starting or being replaced doesn't
  stop a running workshop on a model that has a price.
- **A gateway older than 1.9.0** lists no prices, and its answer is the same as
  that of a gateway with no price for any model. The operator tells them apart
  by the version agentgateway puts on the data plane's Deployment. On an older
  one, or one whose version can't be read, no model refuses and the flat charge
  applies.

The catalog's `ModelsPriced` condition says all of this: it names the models
without a price, or says why the operator can't tell.

Dollars are scaled to **micro-dollars**, because the protocol field carrying a
descriptor's cost is an unsigned integer and the value must be whole. That is
also the grain agentgateway prices at internally. Whole cents would round most
individual requests to zero and enforce nothing. Authors write a decimal string,
parsed exactly: no floating-point field appears in any custom resource, since it
would admit representation errors into a value compared for equality.

Separately, the enforcement window becomes an explicit `budgetWindow` field on
the grant, defaulting to a day, and the `tokenBudget` documentation is corrected
to describe the window it actually gets rather than a session lifetime.

## Consequences

A ceiling that means the same thing regardless of which model an attendee picks,
in the unit the provider invoices in, without the database ADR-0001 rejected.

Two ceilings are now enforced per attendee, and whichever runs out first stops
them. An operator debugging a 429 has to know which one was hit; both are
reported on the grant's status for that reason.

This project still maintains no pricing data. It depends on agentgateway's
built-in cost catalog, or the prices a cluster operator adds to it, for the
models a catalog names. That makes an agentgateway upgrade that drops a price
stop the sessions with a cost budget on that model, and a default cost budget
refuse every session that inherits it on a catalog of nothing but Ollama models.
Both show in the condition, and neither affects keys with a token budget only.

A model agentgateway prices only by the page or by the minute of audio is
refused too. It has a price, but `/v1/models` doesn't show it.

Windows remain aligned to the Unix epoch rather than to a session's first
request. A daily window resets at midnight UTC, so a workshop spanning midnight
still yields two budgets. The guarantee is "at most one reset", not "no reset",
and the expiry sweep bounds the exposure because a session past its TTL cannot
spend the second budget. Removing that residual would need per-session windows,
which the rate-limit service does not offer.

Reversing this means dropping the cost descriptor and returning to token-only
budgets. Nothing else depends on it: the token descriptor is unchanged and
carries the enforcement on its own.
