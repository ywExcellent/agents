---
title: SandboxSet Template Tracking and Automatic Warm Pools
authors:
  - "@ywExcellent"
reviewers: []
creation-date: 2026-12-31
last-updated: 2026-12-31
status: provisional
see-also:
  - "/docs/proposals/20260123-sandbox-template.md"
  - "/docs/proposals/20260916-sandbox-template-build-and-e2b-compatibility.md"
  - "/docs/proposals/20260106-sandboxset-autoscaler.md"
---

# SandboxSet Template Tracking and Automatic Warm Pools

## Summary

A warm pool is a SandboxSet that keeps idle Sandboxes ready to use. For
example, a team can keep ten Sandboxes ready for `python:prod`. When the team
moves `prod` to a new Build, the pool follows it automatically. Sandboxes
that users have already claimed keep running their original version.

An operator can create a **manual pool** with a Kubernetes manifest. An E2B
user can request a **managed pool** when submitting a Build. Both use the
existing SandboxSet controller. Removing `prod` through E2B deletes the
managed pool for `prod`. A manual pool waits for a Ready static Build with that tag.

## Motivation

The [Template Build proposal](./20260916-sandbox-template-build-and-e2b-compatibility.md)
and [PR #1434](https://github.com/openkruise/agents/pull/1434) explain how a
pool can use a specific Build. Each Build has a SandboxTemplate resource
called a Version. A pool can point to that resource by setting
`spec.templateRef.name`. With a fixed reference, an operator has to update
the pool whenever a new release changes the workload.

Consider two pools for the same template. One follows the default version
of `python`. The other reserves ten Sandboxes for `python:prod`. The team
tests a new Build, promotes it to production and later rolls back.

| Event | Pool following `python` | Pool following `python:prod` |
| --- | --- | --- |
| Build A becomes Ready with tag `prod` | A | A |
| Newer Build B becomes Ready with tag `dev` | B | A |
| The team assigns `prod` to B | B | B |
| The team moves `prod` back to A | B | A |

The pools keep their sizes and scaling policies. Even when both use B,
a request for `python:dev` cannot take a Sandbox reserved for `python:prod`.

### Scope

- Create at most one managed pool per namespace, template name and tag.
  Operators can also create their own pools.
- Prewarm static Builds, which can start directly from an image. A captured
  Build needs a Checkpoint restore and uses the existing restore path.
- Reuse the existing SandboxSet API, controller, rollout and claim logic.
  Existing pools without the annotation need no changes. Image acceleration
  keeps its current behavior.

## Proposal

### Two ways to create a pool

Choose either example below for `python:prod`. Using both creates two separate
pools, each with its own capacity.

#### Kubernetes

An operator can create this pool before the first Build is Ready.

```yaml
apiVersion: agents.kruise.io/v1alpha1
kind: SandboxSet
metadata:
  name: python-prod-pool
  annotations:
    agents.kruise.io/follow-template: "python:prod"
spec:
  replicas: 10
  updateStrategy:
    maxUnavailable: 20%
```

The annotation names the template and optional tag. The controller writes
the selected Version name to `spec.templateRef.name`, for example
`st-30580833-2078-4042-80f2-438d452c183d`. Leave this field out of the manifest.

| Annotation value | Build the pool follows | Requests that can use this pool through Template Build |
| --- | --- | --- |
| `python` or `python:default` | Newest Ready Build of `python` | `python` and `python:default` |
| `python:prod` | Ready Build most recently assigned `prod` | `python:prod` only |
| Absent | Existing inline template or fixed reference | Existing eligibility rules |

Trim whitespace and lowercase names and tags as in Template Build. A bare
UUID is a valid template name. A UUID after the colon selects a specific
Build. Use a fixed `spec.templateRef` for that case. Neither the annotation
nor the pool tag header accepts a UUID as a tag.

Admission validates the reference syntax and rejects an inline `spec.template`
on a pool with the annotation. The Build can be missing at creation time.
The existing reference checks apply when the controller sets `spec.templateRef`.
Remove the annotation to keep a manual pool on its current Version. If the
pool has no Version, supply a valid source in the same update.

#### E2B SDK

```python
from e2b import Template

Template.build(
    Template().from_image("registry.example.com/python-worker:3.12"),
    "python",
    tags=["prod", "v2"],
    api_headers={
        "x-e2b-kruise-image-pull-secrets": "platform, team-registry",
        "x-e2b-kruise-warmpool-size": "10",
        "x-e2b-kruise-warmpool-tag": "prod",
    },
)
```

The example tags the Build with `prod` and `v2` and requests one pool for
`prod`. The two Secrets already exist in the template namespace. For a public
image, omit the Secret header if the cluster defaults are sufficient.
On older Python SDKs such as E2B 2.24.0, pass the same dictionary as `headers`
instead of `api_headers`.

| Header | Meaning |
| --- | --- |
| `x-e2b-kruise-image-pull-secrets` | Reserve a comma-separated list of [image pull Secret names](./20260916-sandbox-template-build-and-e2b-compatibility.md#private-images) for this Build. Independent of pool creation. |
| `x-e2b-kruise-warmpool-size` | Request a pool with this initial number of idle Sandboxes. Use a non-negative integer that fits `spec.replicas`. Zero creates an empty pool. |
| `x-e2b-kruise-warmpool-tag` | Select one tag. Requires a size. Omit it to follow `default`, even if the Build has other tags. |

The pool tag selects what to follow. It never assigns a tag to the Build.
If no Ready Build has the requested tag, the pool waits. Without a pool size,
a Build creates no pool. Existing pools keep following their references.

#### What happens on submission

The SDK can send the same headers throughout a Build. Reservation
(`POST /v3/templates`) stores the Secret names before the Build Sandbox
starts. Submission (`POST /v2/templates/{T}/builds/{buildID}`) can omit
the names or repeat them in the same order. Changing them returns `409`.

Only submission acts on the pool size and tag. Reservation, upload and
status checks accept the pool headers without creating a SandboxSet.
The reserved `x-e2b-kruise-auto-warm` header remains unsupported.

1. The API returns `400` before submission for invalid headers, a tag
   without a size, or a pool request for a Build that needs a Checkpoint.
2. Manager submits the Build as usual. If the caller requested a pool, Manager
   asks the Kubernetes backend (Infra) to create the pool if it is missing.
   Both resources use the same namespace.
3. Infra reuses a matching pool unless it is being deleted. For example,
   if an [autoscaler](./20260106-sandboxset-autoscaler.md) changed the size from
   10 to 50, submitting another Build with size 10 leaves it at 50.

For a pool request, HTTP `202` means the service accepted the Build and the
pool exists. The Build can still fail. Neither the submission response nor
Build readiness depends on how many Sandboxes are ready.

For example, if A is Ready with `prod` and B is still building, the pool
starts Sandboxes from A using A's pull Secrets. When B becomes the selected
Ready Build, the same pool follows B and new Sandboxes use B's pull Secrets.
There is no pool-level copy of the Secret list to update.

If pool creation fails after submission, report the accepted Build ID and
the pool error. To retry just the failed step, repeat the submission POST
with the same Build ID, recipe and headers. Calling `Template.build` again
reserves a new Build.

### How the pool follows a Build

When a Build's readiness or tags change, or when a Version is deleted, the
SandboxSet controller checks the pools that follow that template in the
same namespace. Creating a pool or editing its annotation also triggers a
check. The controller uses its existing watches and work queue.

The controller and sandbox-manager use the same rules to select a Build.

1. Consider only Ready Builds that can be delivered. For `python` and
   `python:default`, pick the newest by **creation time**, including Builds
   tagged `dev` or `prod`. For `python:prod`, pick the Ready Build with the
   latest **assignment time** for `prod`. The larger Build ID breaks ties.
2. Check whether the selected Build can start from an image. If it needs a
   Checkpoint, new requests restore it. The pool must never substitute an
   older image.

For example, if A finishes after the newer Build B, the default pool stays
on B. If B fails instead, the pool continues to use A once A is Ready.

| Result | What the controller does |
| --- | --- |
| Same static Build and settings | Continue normal scaling without rewriting the pool. |
| Different static Build or settings | Update the pool's reference and workload settings together. The next reconciliation handles the rollout. |
| No eligible Ready Build or a captured Build | Suspend the pool and release idle Sandboxes. |
| Cache read fails | Keep the pool unchanged and retry through the work queue. |

#### What changes during an update

The annotation records the operator's choice, such as `python:prod`.
The controller writes `spec.templateRef` and the settings needed to run
the selected Build. A reference alone supplies only the Pod template.
The pool also needs the Build's startup mode, runtimes, volume claims,
persistent contents, probes, pause settings and lifecycle.

Leave these controller-managed fields out of the manifest.
The controller preserves `spec.replicas`, `spec.scaleStrategy` and
`spec.updateStrategy`. Operators and autoscalers can still change capacity.

A revision is a hash of the workload settings. Two Builds can share the same
revision. Reuse idle Sandboxes when the template name, revision and startup
mode all match. A different Build ID alone requires no replacement. Use an image
digest to pin the exact image contents.

The Pod template already includes `imagePullSecrets` in the revision hash.
Changing the referenced names or their order changes the revision, even when
the image stays the same. Rotating credentials under the same Secret name
leaves the revision unchanged. The optional ImagePullJob uses its existing
configuration and does not inherit these references.

For example, moving `prod` from Python 3.11 to Python 3.12 changes the image.
The existing rollout replaces idle Sandboxes under
`spec.updateStrategy.maxUnavailable`. Sandboxes already in use keep running
Python 3.11.

#### What happens while a pool is suspended

The controller clears `spec.templateRef` and stops creating Sandboxes.
It scales idle inventory down to zero without rewriting `spec.replicas`.
If that field still says 10 when a static Build becomes available, the
controller starts filling all ten slots again. Suspension keeps the pool.
See [Ownership and deletion](#ownership-and-deletion) for what happens
when a user explicitly deletes a tag or template.

### How a user gets a Sandbox

Suppose `prod` just moved to B. The pool has eight idle Sandboxes from A
and two from B. A and B use different images.

1. `Sandbox.create(template="python:prod")` selects B. Internal claim retries
   keep B. A new API request resolves the tag again.
2. The claim path looks up idle Sandboxes by template name, workload revision
   and startup mode. Only the two Sandboxes from B match in this pool.
3. Check the owning pool's annotation against the original request. A
   `python:dev` request cannot use the `prod` pool, even if both tags point
   to B. A bare name and `:default` count as the same reference.
4. The existing claim flow hands one Sandbox to the user. The controller
   replenishes the pool. If no Sandbox matches, the service starts B on
   demand by default. Set `e2b.agents.kruise.io/create-on-no-stock` to
   `"false"` in the request metadata to wait for a match until the deadline.

A request for `python:<buildID>` skips pools that follow a name or tag.
Fixed pools keep their existing eligibility rules for all these requests.

### Implementation notes

- Extend the existing SandboxSet reference index with `follow/<name>` so
  the controller can find pools even before they have a concrete reference.
  Pools with a fixed `spec.templateRef` and no annotation keep the exact
  reference key. Read Versions through the existing template-name index.
- Share Build selection in a neutral package. The controller must stay
  independent of sandbox-manager and the E2B API.
- Resolve the annotation before computing a revision. When suspended, skip
  revision creation and rolling updates. Keep the usual scale-down checks.
  Clear `status.currentRevision` and `status.updateRevision`. Set
  `updatedReplicas` and `updatedAvailableReplicas` to zero. Keep reporting
  total and available replicas as the pool drains.
- Keep the revision hash unchanged. For pools that follow a template, check
  the template name and startup mode too when grouping Sandboxes for rollout.
  On the claim path, check the tag before accepting an exact Version match.
  Reuse the existing inventory index. Manual followers also index idle
  Sandboxes by pool name for direct claims. Managed pools stay out of the
  public SandboxSet list and lookup index. Cleanup uses `follow/<name>`.
- If sandbox-manager filters its cache by label, its selector must include
  every Version of the template in that namespace. Otherwise the controller
  and Manager can select different Builds. For example, with `scope=manager`,
  Infra adds that label to the managed pool. The controller carries the scope
  labels onto idle Sandboxes without copying the Build worker's ID.

### Ownership and deletion

A pool can outlive a single Build. It has no owner reference to a Version.

Infra gives each managed pool a stable name in the Build's namespace. It
hashes the normalized template name and tag to fit Kubernetes naming rules.
It also sets the label `agents.kruise.io/managed-by: template-build`.
Infra checks the generated name, management label and normalized
`follow-template` reference before reusing or deleting a pool.

If another pool owns the name or the matching pool is being deleted, the
submission returns `409`. For a pool being deleted, retry the same submission
after deletion completes.

Kubernetes users can see managed pools. The E2B catalog and direct lookups
by pool name exclude them. This keeps a managed pool from appearing as a
second template or allowing callers to bypass its tag. A manual pool keeps
its existing direct access by name while it has a bound Version. A direct
request to a suspended pool reports no stock, even while old Sandboxes are
draining. It cannot start a new Sandbox without a bound Version.

| Action | Managed pool | Manual pool |
| --- | --- | --- |
| Move `prod` to another Build | Follow the new target. | Follow the new target. |
| Remove `prod` through E2B | Delete the `prod` pool. | Keep the pool and suspend it. |
| Assign `prod` again | Create a pool only on a new explicit pool request. | Resume when a static Build is Ready. |
| Delete the whole template through E2B | Delete all its managed pools. | Keep the pool and suspend it. |

Deleting a managed SandboxSet directly also leaves it absent until someone
requests a pool again. None of these operations delete claimed Sandboxes.

#### Tag deletion

`Template.remove_tags("python", ["prod", "dev"])` removes both tags from all
Builds of `python` and deletes just those two managed pools. The default pool
and other tags are unaffected. Requests that include `default` fail before
any changes. Use the tag API for this operation. `DELETE /templates/python:prod`
keeps its existing Checkpoint lookup behavior.

For `DELETE /templates/tags`, Manager asks Infra to record the matching pools
and their UIDs, then removes the tags from every Build. After tag removal
succeeds, Manager asks Infra to delete those pools in the same request.
The API returns `204` when Kubernetes accepts the deletions or the pools are
already gone. Report cleanup failures so the caller can retry the request
even after the tags are gone.

#### Template deletion

After checking for name conflicts, Manager records the template's Versions
and managed pools. It asks Infra to delete the pools first. If that fails,
Manager keeps the Versions so the caller can retry.

Both deletion paths use the recorded UIDs as delete preconditions. If a
pool has been replaced, the original request cannot delete its replacement.

## Risks and mitigations

Prewarming consumes resources before anyone claims a Sandbox. Delivery quotas
alone cannot limit idle Sandboxes. Allow only trusted publishers to request
pools. Use namespace quotas and admission policy to bound the number
of idle Sandboxes and their resource use. The repository's sandbox-manager
role already allows SandboxSet creation and deletion. Custom roles need
those permissions too.

A rollout can cause more cold starts. Check `spec.templateRef.name` for
the selected Version and `status.updateRevision` for the workload revision.
`status.updatedAvailableReplicas` reports how many idle Sandboxes have
reached that revision and are ready. The total available count can still include older
Sandboxes.

## Alternatives

- **One pool per Build** leaves old pools behind on every release and requires
  a separate decision about transferring capacity on promotion and rollback.
- **Rewrite fixed references on submission** misses later tag assignments,
  failed Builds and out-of-order completion. Resolving in the existing
  controller covers Kubernetes and E2B callers with one implementation.
- **Add a new SandboxSet spec field** makes the reference discoverable in the
  schema but requires a CRD rollout. An opt-in annotation fits the current
  single-reference model.

## Upgrade strategy

Upgrade admission, the SandboxSet controller and sandbox-manager before
enabling followers. Existing unannotated sets need no migration. Before a
downgrade, stop sending pool headers, remove managed pools and convert manual
followers to valid fixed references or delete them.

## Implementation and test plan

This extends the fixed-pool support in [#1434](https://github.com/openkruise/agents/pull/1434).
The following checks cover both manual and managed pools.

| Area | Scenarios |
| --- | --- |
| Admission and SDK | Create before Ready, reject invalid references and header combinations, verify one tagged pool for a multi-tag Build. |
| Private images | Reserve two pull Secrets, submit with and without the same list, reject changes and skip idle Sandboxes from a different list. |
| Selection | Publish out of order, fail a newer Build, promote and roll back a tag without a new Build. Compare delivery and pool targets. |
| Reconciliation | Reuse an equivalent revision, roll a changed workload, verify status while suspended and resume at the configured size. |
| Tag deletion | Remove multiple tags, retry partial cleanup and verify only their managed pools disappear. Reassign a tag and verify only the manual follower resumes. |
| Claims | Separate default, named and pinned requests even on one Build. Preserve fixed pools, cold starts, waits and already claimed Sandboxes. |
| Visibility | With `scope=manager`, verify that claims and tag removal can find the pool and its Sandboxes. Block managed pool names and suspended manual pools on direct delivery. |
| Lifecycle | Retry the same submission after failure. Preserve autoscaled capacity, reject conflicting or terminating pools and protect manual and recreated pools on deletion. |

The [E2B test](../../test/e2b/test_template.py) `test_template_managed_warm_pool`
requests a one-replica `prod` pool. It checks the Sandbox and Pod UIDs to
confirm a warm claim. It then moves `prod` to a Build with a different memory
request and checks that the same SandboxSet supplies the new revision.
Finally, it removes `prod` and runs a command in the claimed Sandbox after
the pool disappears.
