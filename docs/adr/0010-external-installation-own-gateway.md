# 10. Run on an agentgateway somebody else installed, with a Gateway of our own

Date: 2026-12-15

## Status

Accepted. Replaces what ADR-0005 says about `provider: ExternalAgentgateway`.

## Context

Some clusters already run agentgateway, for an ingress of their own or because
the training platform brings it. Installing a second one doesn't work: its CRDs
belong to the first Helm release, and both controllers serve the same
GatewayClass.

`provider: ExternalAgentgateway` was meant for those clusters and pointed the
operator at a Gateway somebody else had created. It never worked. Two ways to
make it work were considered.

**Attach to their Gateway.** The models, the API-key policy and the rate-limit
configuration go onto a Gateway the operator doesn't own. The API-key policy is
strict, because a model served without it answers anyone. On a shared Gateway
that refuses everything else the Gateway serves as well: measured, a website on
the same Gateway went from 200 to 401. Limiting the policy to one listener
avoids it, and then their Gateway has to carry a listener set up exactly as this
operator needs it, and a mistake on either side exposes the provider credential
or takes down their routes.

**Use their installation, with a Gateway of our own.** agentgateway runs a data
plane for each Gateway, so one more is separate pods, a separate Service and a
separate policy. Measured, it was serving two seconds after it was created, in
a namespace of its own.

## Decision

`provider: ExternalAgentgateway` means that somebody else installed
agentgateway. The operator creates its own Gateway on that installation, in its
own namespace, `agentgateway-educates` unless the platform says otherwise, and
everything that goes with it: the policy, the rate-limit service, the models and
the key registrations.

It is the bundled install without its two charts. From the GatewayClass on, both
providers run the same steps, so what protects the models can't be missing from
one of them.

`externalAgentgateway` has two optional fields, the namespace and the
GatewayClass. The fields that described somebody else's Gateway, `gatewayName`
and `gatewayURL`, are gone.

The permissions that only installing agentgateway needs, `bind` and `escalate`
on ClusterRoles among them, are a role of their own, which
`agentgateway.install: false` leaves out of the chart.

## Consequences

Nothing this operator does can reach the traffic of a Gateway it didn't create,
and nothing it removes belongs to somebody else. Teardown goes by the labels and
owner references this operator writes, never by name alone.

It costs a data plane: one more proxy Deployment than attaching to a Gateway
that already runs.

The version is no longer this operator's choice. It needs agentgateway 1.6 or
later, where the model API is always on, and is tested only with the version it
embeds. An older one isn't detected as such: with the model API off, its models
are never reported on, so the catalog never
becomes `Ready`, and says that the Gateway has not reported on them.

The existing installation has to accept Gateways in the operator's namespace. It
does by default, and doesn't if it was installed with
`discoveryNamespaceSelectors` or `rbac.gatewayNamespaces` that leave that
namespace out. The platform then waits, reporting that its Gateway is not
programmed.

Without the installer role the operator is still highly privileged. It reads and
writes Secrets in every namespace, because each workshop has a namespace of its
own and the participant key goes there, and it creates Deployments. What it
loses is the ability to grant permissions.

Reversing this means attaching to Gateways the operator doesn't own, and solving
the shared policy.
