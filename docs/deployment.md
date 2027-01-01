# Deployment guide

Installing and operating the agentgateway Educates operator. For what it is and
why, see the [README](../README.md). For the full values table and RBAC detail,
see the [chart reference](../charts/agentgateway-educates-operator/README.md),
this guide links to it rather than repeating it.

## Contents

- [Prerequisites](#prerequisites)
- [Before you install: privilege escalation](#before-you-install-privilege-escalation)
- [Gateway API: choose a path](#gateway-api-choose-a-path)
- [Installing the operator](#installing-the-operator)
- [Declaring the platform](#declaring-the-platform)
- [Providing a credential](#providing-a-credential)
- [Declaring the catalog](#declaring-the-catalog)
- [Verifying](#verifying)
- [Using it from a workshop](#using-it-from-a-workshop)
- [Reaching the gateway from a nested cluster](#reaching-the-gateway-from-a-nested-cluster)
- [Exposing the gateway UI](#exposing-the-gateway-ui)
- [Upgrading](#upgrading)
- [Uninstalling](#uninstalling)
- [Troubleshooting](#troubleshooting)

## Prerequisites

- **Kubernetes 1.32 or later.** agentgateway 1.9.x supports 1.32 to 1.37; Educates
  v4 requires 1.34+. The chart declares `kubeVersion: ">=1.32.0-0"`.
- **Helm 3.8 or later**, for OCI registry support.
- **An Educates cluster**, if you intend to use this from workshops. The
  operator runs without Educates: it reads `EducatesClusterConfig` if present
  and treats its absence as normal, but a session grant only makes sense
  inside a workshop.
- **An LLM provider account** and an API key. Nothing here provisions one.
- **amd64 or arm64.** Released images are manifest lists covering both; no
  node selector or affinity is needed for either.

## Before you install: privilege escalation

The operator's ServiceAccount holds `bind` and `escalate` on ClusterRoles,
which is approximately cluster-admin equivalent. Anyone who can create an
`AgentGatewayPlatform`, or exec into the operator's pod, can use it to grant
themselves arbitrary permissions.

This is not a design choice so much as a consequence: the operator installs
agentgateway's Helm charts, those charts ship their own RBAC, and Kubernetes
forbids creating a role granting permissions the creator does not hold
(ADR-0005).

If that is unacceptable in your cluster, install agentgateway yourself and have
the operator run on it, see
[Running on an existing agentgateway](#running-on-an-existing-agentgateway).
For what it can still do then, see
[the chart reference](../charts/agentgateway-educates-operator/README.md#before-you-install-this-operator-can-escalate-privileges).

## Gateway API: choose a path

agentgateway is a Gateway API implementation, so the
`gateway.networking.k8s.io` CRDs must exist. There are two supported
arrangements and they are equally valid, but the settings must agree, and
getting that wrong is the most common way to end up with a platform that never
becomes ready.

### Path A: the chart installs Gateway API (default)

For a cluster that does not already have Gateway API. Nothing to configure:

```console
helm install agentgateway-educates-operator \
  oci://ghcr.io/educates/charts/agentgateway-educates-operator \
  --namespace educates --create-namespace
```

The chart installs `GatewayClass` and `Gateway` (standard channel), and the
platform's default `gatewayAPI: Managed` proceeds once they are established.

These CRDs are annotated `helm.sh/resource-policy: keep`, so `helm uninstall`
leaves them behind (ADR-0006).

### Path B: the cluster already owns Gateway API

For a cluster where an ingress controller, Contour, Istio, NGINX Gateway
Fabric, already installs and owns the Gateway API CRDs. This operator must not
fight it.

**Two settings, and they must match.** On the chart:

```console
helm install agentgateway-educates-operator \
  oci://ghcr.io/educates/charts/agentgateway-educates-operator \
  --namespace educates --create-namespace \
  --set gatewayAPI.install=false
```

And on the platform declaration:

```yaml
spec:
  gatewayAPI: Existing
```

Setting only the first leaves the platform in `Managed`, waiting for CRDs
nobody will install. If the platform sits in `Installing` with
`GatewayAPIReady=False`, this is almost always why.

Check what you have before choosing:

```console
kubectl get crd gateways.gateway.networking.k8s.io \
  -o jsonpath='{.metadata.annotations.gateway\.networking\.k8s\.io/bundle-version}{"\n"}'
```

Anything in the 1.5 to 1.7 range works with agentgateway 1.9.x.

## Installing the operator

From the OCI registry, pinning a version:

```console
helm install agentgateway-educates-operator \
  oci://ghcr.io/educates/charts/agentgateway-educates-operator \
  --version 0.1.3 \
  --namespace educates --create-namespace
```

Or from a release tarball, if you prefer to inspect it first:

```console
helm install agentgateway-educates-operator \
  ./agentgateway-educates-operator-0.1.3.tgz \
  --namespace educates --create-namespace
```

Or from a checkout, for development:

```console
helm install agentgateway-educates-operator \
  ./charts/agentgateway-educates-operator \
  --namespace educates --create-namespace
```

Values are documented in
[the chart reference](../charts/agentgateway-educates-operator/README.md#values).
The ones that matter most often: `image.repository` and `image.tag` to run a
build from elsewhere, `gatewayAPI.install` as above, and `resources`, the
chart sets none, so the operator runs burstable by default.

## Declaring the platform

A cluster singleton, named `cluster`:

```yaml
apiVersion: agentgateway.operators.educates.dev/v1alpha1
kind: AgentGatewayPlatform
metadata:
  name: cluster
spec:
  provider: BundledAgentgateway
  gatewayAPI: Managed
  bundledAgentgateway:
    namespace: agentgateway-system
```

`provider: BundledAgentgateway` has the operator install agentgateway from
charts embedded in its own image (ADR-0005). Upgrading agentgateway means
upgrading this operator; that coupling is deliberate.

If the cluster already has an agentgateway, the platform reports
`ReleaseConflict`, says which Helm release is in the way, and installs nothing.
Use the other provider there.

Installation is ordered and each step gates the next: Gateway API CRDs →
agentgateway CRDs → control plane → GatewayClass → Gateway → policy →
readiness. Watch it with:

```console
kubectl get agentgatewayplatform cluster -w
```

Once the platform is `Ready`, the operator checks it every minute. It puts back
the API-key policy, the rate-limit service and the counter store when they were
deleted or changed by hand, and the Gateway when it was deleted. Set what you
want to change on the platform or the catalog instead.

A platform that has lost something it needs, such as its rate-limit service, is
no longer `Ready`, and its conditions say what is missing. The catalog follows
it, so new sessions wait until the platform is back, rather than start with a
key that doesn't work. Sessions that are already running keep their key.

**Without the API-key policy the gateway answers anyone who reaches it**, on
your provider credential and with no budget, so a policy deleted by mistake
leaves it open for up to a minute. Keep write access to the gateway namespace to
cluster operators. The operator doesn't repair the objects of agentgateway's own
charts, such as its control plane.

### Running on an existing agentgateway

On a cluster that already runs agentgateway, have the operator use that
installation instead of bringing its own:

```yaml
apiVersion: agentgateway.operators.educates.dev/v1alpha1
kind: AgentGatewayPlatform
metadata:
  name: cluster
spec:
  provider: ExternalAgentgateway
  gatewayAPI: Existing
```

The operator creates a Gateway of its own on it, with the API-key policy, the
rate-limit service and the models, in the namespace `agentgateway-educates`. It
changes nothing about the installation, and your other Gateways and routes are
unaffected (ADR-0010). Both settings are optional:

```yaml
spec:
  externalAgentgateway:
    namespace: agentgateway-educates   # where the operator's Gateway goes
    gatewayClassName: agentgateway     # the class your installation serves
```

It needs agentgateway 1.6 or later. Only the version this operator embeds,
1.9.0, is tested. Before 1.9.0, [cost budgets](#cost-budgets) hardly limit a model
that agentgateway has no price for.

Since the operator installs no charts here, it can do without the permissions
for it:

```console
helm install agentgateway-educates-operator \
  oci://ghcr.io/educates/charts/agentgateway-educates-operator \
  --namespace educates --create-namespace \
  --set gatewayAPI.install=false \
  --set agentgateway.install=false
```

If the platform stays at `GatewayProgrammed=False`, your installation probably
doesn't watch the operator's namespace. Check the `discoveryNamespaceSelectors`
and `rbac.gatewayNamespaces` values it was installed with.

Wherever this guide names the namespace `agentgateway-system`, use
`agentgateway-educates` instead. That includes the Secret with the provider
credential, and the `host` of a
[workshop's Gateway tab](#reaching-it-from-a-workshop).

**Switching between the two** is an edit to `provider`. The operator removes what
it installed for the previous one and starts again, and the gateway's address
changes, so do it with no sessions running. To switch away from
`BundledAgentgateway`, edit the platform first and set `agentgateway.install=false`
after: removing the bundled agentgateway takes the same permissions as
installing it.

## Providing a credential

Create a Secret in the gateway namespace holding your provider API key. This is
the one thing no manifest in this project can do for you:

```console
kubectl create secret generic agentgateway-provider-credentials \
  --namespace agentgateway-system \
  --from-literal=api-key=sk-ant-...
```

The key name (`api-key`) is the default the catalog expects; override it with
`credentialRef.key`.

No credential material ever appears in a custom resource, so platform and
catalog manifests are safe to commit.

## Declaring the catalog

Also a cluster singleton named `cluster`. This is where the models attendees
may use are declared:

```yaml
apiVersion: agentgateway.operators.educates.dev/v1alpha1
kind: AgentGatewayCatalog
metadata:
  name: cluster
spec:
  models:
    - name: fast
      provider: Anthropic
      model: claude-haiku-4-5-20251001
      credentialRef:
        name: agentgateway-provider-credentials
        key: api-key
    - name: smart
      provider: Anthropic
      model: claude-sonnet-5-6
      credentialRef:
        name: agentgateway-provider-credentials
        key: api-key
  rateLimit:
    failureMode: FailClosed
```

`name` is what attendees address. The provider's own model name is never
exposed to them, so re-pointing `fast` at a different provider is a catalog
edit and no workshop changes.

`failureMode: FailClosed` (the default) refuses requests when the rate limit
service is unreachable rather than letting them through unmetered. For a
workshop handing out budgeted keys, that is the safer failure.

`requestTimeout` is optional and usually omitted. Left unset, agentgateway's
own default applies, which suits every hosted provider. Raise it for a slow
local model:

```yaml
spec:
  models: [...]
  requestTimeout: 180s
```

A reasoning model served by Ollama on a laptop can take minutes over a single
reply, and past the default the attendee sees `upstream call failed`, which
reads like a broken gateway rather than a slow model. The value is a Go duration (`90s`, `3m`); anything else is
rejected when you apply the catalog. It applies to every model in the catalog,
since one policy governs the Gateway.

Supported providers: Anthropic, Azure, Baseten, Bedrock, Cerebras, Cohere,
Deepinfra, Deepseek, Fireworks, Gemini, Groq, Huggingface, Mistral, Ollama,
OpenAI, Openrouter, TogetherAI, VertexAI, XAI. Ollama also requires `baseURL`.

`baseURL` is the complete base address, API path included. agentgateway appends
only the operation, so write `http://<your-ollama>:11434/v1`, not
`http://<your-ollama>:11434`. Without the path the request is sent under `/`,
where Ollama does not serve its OpenAI-compatible API.

A ready-to-adapt catalog, with commented OpenAI and Ollama variants, is in
[`sample-workshop/catalog/`](../sample-workshop/catalog/agentgatewaycatalog.yaml).

## Verifying

Both singletons should report `Ready`:

```console
kubectl get agentgatewayplatform cluster
kubectl get agentgatewaycatalog cluster
```

The catalog's `Models` column lists the names workshops may reference. If
either is not ready, its conditions say which step is outstanding:

```console
kubectl get agentgatewayplatform cluster -o jsonpath='{range .status.conditions[*]}{.type}{"\t"}{.status}{"\t"}{.message}{"\n"}{end}'
```

A model missing from the `Models` column is one the gateway does not serve. The
catalog's `ModelsAccepted` condition names it and gives the gateway's reason:

```console
$ kubectl get agentgatewaycatalog cluster \
    -o jsonpath='{.status.conditions[?(@.type=="ModelsAccepted")].message}{"\n"}'
smart: secret agentgateway-system/anthropic-credentials not found
```

The catalog stays `Ready` while at least one model is served, so a mistake in
one entry does not stop workshops that use the others. With none served it is
not `Ready`, and new sessions wait for it. The operator looks again every minute,
and every 15 seconds while a model is refused, so it recovers on its own once
the cause is fixed. A `Ready` catalog says that the gateway accepted the models,
not that the provider accepts the credential: only a request shows that.

For an end-to-end check against a live workshop, follow
[the validation runbook](validation/workshop-validation.md).

## Using it from a workshop

In the workshop definition, one object and two environment variables:

```yaml
session:
  objects:
    - apiVersion: agentgateway.operators.educates.dev/v1alpha1
      kind: AgentGatewaySession
      metadata:
        name: $(session_name)
        namespace: $(workshop_namespace)   # required
      spec:
        catalogRef:
          name: cluster
        tokenBudget: 100000
        ttl: 4h
  env:
    - name: OPENAI_BASE_URL
      valueFrom:
        secretKeyRef:
          name: $(session_name)-agentgateway
          key: base-url
    - name: OPENAI_API_KEY
      valueFrom:
        secretKeyRef:
          name: $(session_name)-agentgateway
          key: api-key
```

**`namespace: $(workshop_namespace)` is required.** Without it the grant lands
in the session namespace, where the Secret it creates cannot be resolved by the
attendee's pod: that pod runs in the workshop namespace and a `secretKeyRef`
only resolves within its own namespace. The operator rejects a misplaced grant
with `PlacementValid=False` and a message naming the fix, rather than failing
silently.

`base-url` is the address an OpenAI client takes as its base URL, so it ends in
`/v1`: content that calls the API itself appends only the operation, as in
`$OPENAI_BASE_URL/chat/completions`. Anthropic's clients append `/v1` themselves,
so they take the address without it. In the session's terminal:

```console
export ANTHROPIC_BASE_URL="${OPENAI_BASE_URL%/v1}"
export ANTHROPIC_API_KEY="$OPENAI_API_KEY"
```

`ttl` is how long the key works, and defaults to `4h`. The gateway refuses it
with a `403` from then on, whether or not the operator is running, and the
operator removes the registration within a minute, after which the key is unknown
and gets a `401`. A session that ends earlier takes its key with it.

`tokenBudget` is an override, not a setting. Leave it out and the session
inherits whatever the cluster operator configured on the catalog, so the
workshop follows the cluster rather than freezing a number into the workshop
definition. See [Budgets](#budgets) below.

A complete working example is in [`sample-workshop/`](../sample-workshop/).

## Reaching the gateway from a nested cluster

`base-url` is an in-cluster Service name. Anything a session runs that has DNS
of its own, such as a virtual cluster or a kind cluster, answers for
`cluster.local` itself and can't resolve it. Give the gateway an address that
resolves everywhere, and tell the platform about it.

Publish the gateway with your ingress controller. For Contour, which Educates
installs by default:

```yaml
apiVersion: networking.k8s.io/v1
kind: Ingress
metadata:
  name: llm-gateway
  namespace: agentgateway-system
  annotations:
    projectcontour.io/response-timeout: infinity
spec:
  ingressClassName: contour
  rules:
    - host: llm.example.com
      http:
        paths:
          - path: /
            pathType: Prefix
            backend:
              service:
                name: agentgateway-educates
                port:
                  number: 4000
```

**The timeout is not optional.** Contour ends a response after 15 seconds by
default, which is less than many models take: a slow reply becomes a `504`, and
a streamed one stops part way through. Another ingress controller has a setting
of its own for this. How long to wait for a model is still `requestTimeout` on
the catalog.

Then declare the address, with no path:

```yaml
apiVersion: agentgateway.operators.educates.dev/v1alpha1
kind: AgentGatewayPlatform
metadata:
  name: cluster
spec:
  externalURL: http://llm.example.com
```

The operator only records it. It doesn't create the Ingress, or check that the
address answers. Every session's Secret gets a second key, `external-base-url`,
which ends in `/v1` as `base-url` does. The participant key is the same for both
addresses:

```yaml
session:
  env:
    - name: NESTED_OPENAI_BASE_URL
      valueFrom:
        secretKeyRef:
          name: $(session_name)-agentgateway
          key: external-base-url
```

The key is there only while the platform declares an address. Without one, the
session above doesn't start, and its pod reports `couldn't find key
external-base-url in Secret`. Add `optional: true` to the `secretKeyRef` for a
workshop that can do without it.

Keep `base-url` for whatever runs in the session itself: it takes no detour
through the ingress. With an `https` address, what connects to it has to trust
the certificate, and a nested cluster doesn't trust your cluster's own CA unless
the workshop gives it to it. Over plain `http` the participant key travels
unencrypted, so keep that to a cluster on your own machine.

The gateway refuses any request without a participant key, on this address as on
the other. The Ingress above doesn't publish the
[gateway UI](#exposing-the-gateway-ui), which has no authentication.

## Budgets

The cluster operator declares the ordinary budget once, on the catalog, and
every grant that does not ask for something specific inherits it:

```yaml
apiVersion: agentgateway.operators.educates.dev/v1alpha1
kind: AgentGatewayCatalog
metadata:
  name: cluster
spec:
  budgets:
    defaultTokenBudget: 50000
    maxTokenBudget: 200000
  models:
    - name: fast
      # ...
```

With no `budgets` block at all, the built-in default of 100000 tokens applies,
so a catalog written before this block existed behaves exactly as it did.

`maxTokenBudget` is the trust boundary: the person who owns the provider
credential and pays for it decides the ceiling, and a workshop author writing
`session.objects` cannot exceed it. A grant asking for more is **clamped, not
rejected**, because rejecting would fail every attendee's session at start,
where clamping means the workshop still runs at a budget you are willing to pay
for. The clamp is visible on the grant:

```console
$ kubectl get agentgatewaysession ws-001 -n educates-labs-w01 \
    -o jsonpath='{range .status.conditions[?(@.type=="BudgetWithinLimits")]}{.message}{"\n"}{end}'
requested a token budget of 500000, clamped to the catalog maximum of 200000
```

The maximum bounds `defaultTokenBudget` too, so you cannot configure a default
that exceeds your own ceiling. Left unset, nothing is clamped.

### The budget window

A token budget is a ceiling per **window**, not per session lifetime: no
lifetime-scoped budget exists anywhere in this stack. `budgetWindow` on the
grant says how long one budget lasts, and defaults to `day`, which outlasts any
workshop:

```yaml
spec:
  tokenBudget: 20000
  budgetWindow: day     # second, minute, hour, day, month, year
```

Before this field existed the window was hourly while the field was documented
as a session-lifetime cap, so an attendee in a two-hour workshop quietly
received two full budgets.

`budgetWindow` and `ttl` are independent. `ttl` remains the backstop expiry on
the key itself, keeps its free-form duration (`4h`, `90m`), and is what protects
you when a force-deleted namespace orphans a registration. Changing one does not
change the other.

**Windows are aligned to the Unix epoch, not to a session's first request.** A
daily window resets at midnight UTC, so a workshop running across midnight
yields two budgets. The guarantee is "at most one reset", not "no reset", and
`ttl` bounds the exposure because a session past its expiry cannot spend the
second budget. If a workshop is scheduled across midnight UTC and that matters,
set a smaller `tokenBudget` or a longer window.

### Cost budgets

A token budget counts every model's tokens the same, so an attendee on an
expensive model costs far more than one on a cheap model for the same ceiling. A
**cost budget** is expressed in the unit the provider actually invoices in, so
the ceiling means the same thing whichever model an attendee picks:

```yaml
spec:
  tokenBudget: 20000
  costBudget: "0.50"     # US dollars, as a string
```

Cluster operators set a default and a maximum the same way as for tokens:

```yaml
spec:
  budgets:
    defaultCostBudget: "0.25"
    maxCostBudget: "1.00"
```

Values are decimal **strings**, not numbers. A floating-point field in a custom
resource would admit representation errors into a value compared for equality.
They are parsed exactly and enforced in micro-dollars, which is the grain
agentgateway prices requests at; whole cents would round most individual
requests to zero.

A cost budget is enforced **alongside** the token budget, never instead of it.
Whichever runs out first stops the attendee. The token budget stays because it
is the backstop: agentgateway skips a rate-limit descriptor whose cost
expression fails to evaluate, logging at debug level only, with no feedback path
back to this operator, and the token descriptor uses no expression at all so it
cannot be skipped.

Pricing comes from agentgateway's own built-in model cost catalog, which covers
the common models of OpenAI, Anthropic, Gemini, VertexAI, Bedrock and Azure
among others. This project maintains no pricing data.

**A model without a price refuses every session that has a cost budget**, since
nothing says what a request to it costs. The attendee gets a 403 with the code
`model_authorization_denied`. Sessions with only a token budget use the model as
usual. The catalog names the models it applies to:

```console
$ kubectl get agentgatewaycatalog cluster \
    -o jsonpath='{.status.conditions[?(@.type=="ModelsPriced")].message}{"\n"}'
agentgateway has no price for local, smart: keys with a cost budget are refused on a model without a price
```

At agentgateway 1.9.0 the models without a price are every one reached through
Ollama or Openrouter, and some older hosted ones, such as OpenAI's `gpt-5` and
`o3` and Anthropic's `claude-sonnet-4-5`. With `defaultCostBudget` set and only
such models in the catalog, every session that inherits the default is refused
everywhere. Either [give the models a price](#giving-a-model-a-price), or use a
token budget instead. The cost catalog changes with each agentgateway version,
so check the condition after an upgrade.

A model you add, or point at another upstream model, also refuses sessions with a
cost budget until the operator has read its price from the gateway, which takes a
few seconds. If it can't read the prices, the condition says why, and the models
already in use stay as they are.

An [existing agentgateway](#running-on-an-existing-agentgateway) older than 1.9.0
doesn't say which models have a price, and neither does one whose version the
operator can't read. There no model is refused. A request that can't be priced is
charged $0.001, so a cost budget limits the number of requests rather than what
they cost, which for an expensive model is far more than the budget says. The
condition reports that as `PricesNotListed`: use a token budget there.

#### Giving a model a price

You can price any model yourself, and a cost budget then charges it like any
other: a model behind Ollama or Openrouter, a hosted one agentgateway no longer
has a price for, or one you have a contracted rate for. Put the prices in a
ConfigMap in the gateway's namespace, in US dollars per million tokens:

```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: model-prices
  namespace: agentgateway-system
data:
  catalog.json: |
    {
      "providers": {
        "openrouter": {
          "models": {
            "anthropic/claude-sonnet-5-6": {
              "rates": { "input": "3", "output": "15" }
            }
          }
        },
        "ollama": {
          "models": {
            "llama3.2:latest": {
              "rates": { "input": "0.10", "output": "0.40" }
            }
          }
        }
      }
    }
```

The rates above are examples, so take yours from the provider's price list. Each
model goes under agentgateway's own name for its provider, such as `ollama`,
`openrouter`, `openai`, `anthropic`, `gcp.gemini`, `gcp.vertex_ai` or
`aws.bedrock`. Spell the model exactly as in the `model` field of your catalog,
the tag of an Ollama model included. Leave out the `metadata` field that a full
agentgateway cost catalog has: without it your prices are added to the built-in
ones, and with it one catalog replaces the other.

Once the ConfigMap exists, name it on the `AgentgatewayParameters` that the
operator created. The operator keeps the fields you add there:

```console
kubectl patch agentgatewayparameters agentgateway-educates \
  --namespace agentgateway-system --type merge \
  --patch '{"spec":{"modelCatalog":{"sources":[{"configMap":{"name":"model-prices"}}]}}}'
```

This replaces the gateway's pod. Later changes to the ConfigMap need no restart,
and take effect within a minute or two. On an `ExternalAgentgateway` platform both
objects go in the namespace of the operator's Gateway, `agentgateway-educates` by
default.

Once the operator has seen the price, the catalog's `ModelsPriced` condition no
longer names the model, and sessions with a cost budget can use it. To see the
prices themselves, ask the gateway from a workshop session, where both variables
are set. Attendees can do the same:

```console
curl -s "$OPENAI_BASE_URL/models" -H "Authorization: Bearer $OPENAI_API_KEY" \
  | jq '.data[] | {id, pricing}'
```

Ollama bills nothing, so its price is yours to invent. Pick one that makes the
budget run out when you want it to, or use a token budget. A price of zero
doesn't make a model free: a request that costs nothing is still charged $0.001.

Left unset everywhere, no cost ceiling applies and only the token budget
enforces. The resolved value appears on the grant:

```console
$ kubectl get agentgatewaysession ws-001 -n educates-labs-w01 \
    -o jsonpath='{.status.effectiveCostBudget}{"\n"}'
$0.50
```

Changing `defaultTokenBudget` takes effect for sessions that are already
running and did not set a budget of their own. Enforcement does not wait for
each grant: one that inherits its budget carries none on its key registration,
so the gateway falls through to the shared rate-limit configuration, and only
that one object is rewritten.

The consequence worth knowing: an inheriting grant's registration does not show
what it is enforced at. Read the grant's status instead, which reports the
resolved value and follows an edited catalog:

```console
$ kubectl get agentgatewaysession ws-001 -n educates-labs-w01 \
    -o jsonpath='{.status.effectiveTokenBudget}{"\n"}'
50000
```

### Seeing what a session spent

The gateway logs every request it serves, and each entry carries a `session`
field naming the session whose key made it, beside the model and the token
counts:

```console
kubectl logs -n agentgateway-system deploy/agentgateway-educates | grep 'session="ws-001"'
```

`agw.ai.original_model` is the catalog name the attendee asked for and
`gen_ai.request.model` the provider's own. `gen_ai.usage.input_tokens` and
`gen_ai.usage.output_tokens` are what the request cost in tokens. A request refused for a missing or unknown key has
no session to name, so it carries no `session` field.

The field comes from the operator's own policy, and agentgateway does not merge
access log settings across policies: when two set them on one Gateway, the older
policy wins outright. An `AgentgatewayPolicy` of yours that sets
`frontend.accessLog` on this Gateway, to export logs over OTLP for instance, is
therefore ignored if it was created after the operator's.

## Exposing the gateway UI

agentgateway serves a debugging UI at `/ui` on port 15000 of the data plane,
showing the gateway's live routes and traffic. It is off by default and turning
it on is a deliberate decision, for the reasons below.

```yaml
apiVersion: agentgateway.operators.educates.dev/v1alpha1
kind: AgentGatewayPlatform
metadata:
  name: cluster
spec:
  adminInterface:
    exposed: true
```

**This interface has no authentication and never will**, which is upstream's own
position, not a gap in this operator. agentgateway therefore binds it to
loopback, and the operator's default leaves it there. Setting `exposed: true`
rebinds it to all interfaces, which makes it reachable by anything that can
route to the pod. Weigh that before enabling it on a shared cluster:

- The view is **cluster-wide and shared**. Every attendee who reaches it sees
  the same gateway, not their own session. It is a teaching aid, not isolation.
- `POST /quitquitquit` **shuts the data plane down for every attendee at once**.
  Anything that can reach port 15000 can call it.
- Participant keys are not exposed. They are held as hashes in the gateway
  namespace ([ADR-0002](adr/0002-split-namespace-key-model.md)), and in
  Kubernetes mode the data plane takes its configuration over xDS, so the
  local-config endpoints are empty.

Setting the field does two things, and neither works without the other: it binds
the admin listener to all interfaces, and it publishes port 15000 on the
data-plane Service. agentgateway derives that Service's ports from the Gateway's
listeners, and the admin interface is not a listener, so a gateway serving LLM
traffic on 4000 has exactly one Service port until the operator adds the second
one. Until then the port is not merely idle, it is absent.

If you only need the UI yourself, prefer a port-forward and leave the field off:

```console
kubectl port-forward -n agentgateway-system svc/agentgateway-educates 15000:15000
```

### Reaching it from a workshop

A dashboard tab alone is not enough. Educates loads a dashboard `url` in the
attendee's browser, which cannot resolve a ClusterIP, so the UI has to be
proxied through the workshop dashboard with `session.ingresses`:

```yaml
session:
  ingresses:
    - name: agentgateway
      protocol: http
      host: agentgateway-educates.agentgateway-system.svc.$(cluster_domain)
      port: 15000
  dashboards:
    - name: Gateway
      url: $(ingress_protocol)://agentgateway-$(session_name).$(ingress_domain)/ui/
```

The ingress keeps Educates' own session authentication in front of the UI, so an
attendee who is logged into their session reaches it and nobody else does. That
is the only access control here; it does not make the view per-attendee.

Do not give this ingress a `path`. The UI is a single-page app whose base is
pinned to `/ui/` with its API calls rooted at `/api/`, and it has no runtime base
path, so it only works proxied at the root of its own hostname. Scoping it to a
subpath serves the HTML and then 404s every asset.

The `host` above assumes the default `bundledAgentgateway.namespace`. A platform
installed elsewhere needs it changed to match.

## Upgrading

Apply the new version's CRDs first, then upgrade the chart:

```console
helm show crds oci://ghcr.io/educates/charts/agentgateway-educates-operator \
  --version <new> | kubectl apply --server-side --force-conflicts -f -

helm upgrade agentgateway-educates-operator \
  oci://ghcr.io/educates/charts/agentgateway-educates-operator \
  --version <new> --namespace educates
```

Helm installs the CRDs in a chart's `crds/` directory and never upgrades them,
so the first command is yours to run. It is harmless when they haven't changed.
In this order, because the upgrade restarts the operator, which then reads every
object with the new fields. The Gateway API CRDs are templated rather than in
`crds/`, so `helm upgrade` takes care of those (ADR-0006).

**Upgrading the operator upgrades agentgateway.** The chart versions are
compile-time constants in the operator image (ADR-0005), so a new operator
release may converge agentgateway to a new version on its next reconcile.
Release notes call this out when it happens.

Existing sessions keep working across an operator upgrade: their keys are
already minted and registered, and reconcile is idempotent. A running session
keeps the environment variables it started with.

## Uninstalling

Order matters:

```console
kubectl delete agentgatewayplatform cluster   # wait for it to finish
helm uninstall agentgateway-educates-operator --namespace educates
```

Delete the platform first and let it complete. It uninstalls in strict reverse
install order and drains what it installed; removing the operator first leaves
those releases behind with nothing left to drain them.

Left behind on purpose:

- **The gateway namespace**, if it existed before the platform did, and an
  agentgateway this operator did not install. It removes only the Helm releases,
  objects and namespace it created.
- **The operator's own CRDs**, in `crds/`, Helm never removes those.
- **The Gateway API CRDs**, by an explicit `resource-policy: keep`. Removing
  Gateway API from under an ingress controller that adopted it would be worse
  than leaving them (ADR-0006).

Delete either by hand once you are sure nothing else needs them.

## Troubleshooting

### The platform sits in `Installing`

Check `GatewayAPIReady`:

```console
kubectl get agentgatewayplatform cluster -o jsonpath='{range .status.conditions[*]}{.type}{"\t"}{.status}{"\t"}{.message}{"\n"}{end}'
```

If it is `False` with a message about CRDs not being present, the Gateway API
settings disagree, see [Gateway API: choose a path](#gateway-api-choose-a-path).
Either the chart was installed with `gatewayAPI.install=false` while the
platform says `Managed`, or the CRDs were removed after installation.

If you install Gateway API by hand while the operator is already running, it
picks them up without a restart.

### A session is `Rejected`

`PlacementValid=False` means the grant is in the session namespace instead of
the workshop namespace. Add `namespace: $(workshop_namespace)` to the object in
`session.objects`. This is deliberately not retried: it needs an author fix,
not a requeue.

### An attendee gets 401

The key is not being matched by the gateway's policy. Confirm both halves
exist:

```console
kubectl get secret "$SESSION-agentgateway" -n "$WORKSHOP_NAMESPACE"
kubectl get configmap "$SESSION-agentgateway" -n agentgateway-system
```

If the Secret exists but the registration does not, the session did not reach
`Ready`, check its conditions.

### An attendee gets 403

With the code `model_authorization_denied`, the session has a cost budget and
the model has no price. See [Cost budgets](#cost-budgets) for how to find those
models, and [Giving a model a price](#giving-a-model-a-price) for the way out.

Otherwise their key is past its `ttl`. The grant says when it expired:

```console
kubectl get agentgatewaysession "$SESSION" -n "$WORKSHOP_NAMESPACE" \
  -o jsonpath='{.status.expiresAt}{"\n"}'
```

Give the workshop a `ttl` longer than its sessions last. If that time is still
ahead, compare the clock of the node the gateway runs on.

### An attendee gets 404 on the model

They asked for a name that is not in the catalog, or that the gateway does not
serve. `kubectl get agentgatewaycatalog cluster` lists the available names in its
`Models` column; for one that is declared and missing there, see
[Verifying](#verifying).

### An attendee gets 429 immediately

Their budget is exhausted. Budgets are per session; a new session gets a new
one. Note that rate limiting runs *before* prompt guards, so requests rejected
by a guardrail still consume budget.

### An attendee gets `upstream call failed`

The gateway reached for the model and got no usable answer. It tells the client
nothing more than that, and logs the cause:

```console
kubectl logs -n agentgateway-system deploy/agentgateway-educates --tail=50
```

`connection closed before message completed` there means the model took longer
to answer than the gateway was willing to wait. Common with a reasoning model
served locally: it is working, just slowly, and nothing in the platform or
catalog status reports a problem.

Confirm by calling the provider directly, bypassing the gateway, and timing it:

```console
curl -s -o /dev/null -w '%{http_code} %{time_total}s\n' \
  -X POST http://<your-ollama>:11434/v1/chat/completions \
  -H 'content-type: application/json' \
  -d '{"model":"<model>","messages":[{"role":"user","content":"hi"}],"stream":false}'
```

A `200` after a long wait means the model is fine and the timeout is the
limit, raise `requestTimeout` on the catalog. A failure there is a problem
with the model or its address, not with this operator.

### The gateway UI tab shows a connection error

The admin interface is off, which is the default. Set
`adminInterface.exposed: true` on the platform, see
[Exposing the gateway UI](#exposing-the-gateway-ui).

Check the Service first, since a missing port is the quicker of the two halves
to confirm:

```console
kubectl get svc -n agentgateway-system agentgateway-educates \
  -o jsonpath='{.spec.ports[*].port}'
```

A single `4000` means the field is off or has not reconciled. Both `4000` and
`15000` mean the Service is right and the listener is the remaining question.

Confirm which state the listener is in from the data plane's own log:

```console
kubectl logs -n agentgateway-system -l gateway.networking.k8s.io/gateway-name=agentgateway-educates \
  | grep 'component="admin"'
```

`address=127.0.0.1:15000` means loopback, so the field is off or has not
reconciled yet. `address=[::]:15000` means it is exposed and the problem is
elsewhere, most likely the ingress `host` naming the wrong namespace.

If the data-plane pod is crash-looping instead, check for a hand-edited
`AgentgatewayParameters`: agentgateway rejects `adminAddr` at the top level of
`rawConfig` and exits, where the operator writes it under `rawConfig.config`.

### The gateway UI tab renders unstyled, or its panels stay empty

The ingress has a `path`. The UI is pinned to `/ui/` with its API at `/api/`, so
proxying it under a subpath serves the HTML and 404s every asset. Remove `path`
and `pathRewrite` and give it its own hostname.

### Leaked registrations

If a cleanup gave up, the operator logs loudly when it does, the runbook has
a [recovery procedure](validation/workshop-validation.md#recovering-leaked-registrations)
using label selectors.
