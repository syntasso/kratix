# Promise v1: Design proposal

**Status:** Draft, open for feedback

This is a design proposal for a new version of the Promise API: `platform.kratix.io/v1`. It is the next version of today's `v1alpha1` Promise. It explains what we plan to change, why, and what it means for your existing Promises.

**Nothing here is final, and we would love your feedback.** Tell us what makes sense, what is confusing, what would break for you, and what is missing.

- **About a specific part?** Leave a comment on that line in this pull request.
- **General thoughts?** Comment on issue [#1055](https://github.com/syntasso/kratix/issues/1055), or find us in the [Kratix community Slack](https://kratixworkspace.slack.com/).

## TL;DR

- **Steps instead of lists of pipelines.** A step can run a pipeline, send manifests to Destinations, request another Promise, share one child between several requests, or depend on an object it doesn't own.
- **Steps form a graph.** Kratix works out the order from what each step reads or `needs`. It creates in that order, runs steps that don't depend on each other at the same time, and deletes in reverse order.
- **Compose Promises from other Promises, natively.** A step can request another Promise. Kratix handles the order, the waiting, the passing of values, the status and the clean-up. No more glue code in pipelines.
- **More control over deleting.** Today, a Promise has a single `delete` pipeline. In `v1`, any step can have its own `delete` pipeline, and you can add steps that only run on delete.
- **A simpler shape.** `api` and `destinationSelectors` don't change. `workflows` and `dependencies` are replaced by two sections with the same fields: `promise` (what runs for the Promise itself, when it is installed or updated) and `resource` (what runs for each request).
- **Version rules.** `requiredPromises` takes a semver range or a regex, instead of one exact version.
- **Declared outputs.** A Promise says which values its requests give back, so other Promises, portals and people can rely on them.
- **New status conditions.** Every request and every Promise has three conditions: `Ready`, `Reconciling` and `Stalled`. They follow the Kubernetes kstatus convention, so tools like `kubectl wait`, Flux and Helm understand them. They replace today's conditions.
- **Automatic conversion, on a best-effort basis.** Kratix converts `v1alpha1` Promises to `v1` for you, and serves both versions, so you can move over at your own pace. Some things can't be converted and need action from you: anything that reads today's status conditions, pipelines that write the status fields Kratix now owns, and Promises that use `rbac.permissions`. See [Breaking changes](#11-breaking-changes).

> [!TIP]
> **Short on time?** Read [2. A compound Promise at a glance](#2-a-compound-promise-at-a-glance) for the big picture, and [11. Breaking changes](#11-breaking-changes) to see if your Promises are affected.

## Contents

- [1. Why are we changing the Promise?](#1-why-are-we-changing-the-promise)
- [2. A compound Promise at a glance](#2-a-compound-promise-at-a-glance)
- [3. The new Promise shape](#3-the-new-promise-shape)
- [4. Steps](#4-steps)
  - [4.1 Fields every step has](#41-fields-every-step-has)
  - [4.2 `pipeline` steps](#42-pipeline-steps)
  - [4.3 `manifests` steps](#43-manifests-steps)
  - [4.4 `request` steps](#44-request-steps)
  - [4.5 `claim` steps](#45-claim-steps)
  - [4.6 `require` steps](#46-require-steps)
- [5. How steps run: the step graph](#5-how-steps-run-the-step-graph)
  - [5.1 Where the links come from](#51-where-the-links-come-from)
  - [5.2 Creating and updating](#52-creating-and-updating)
  - [5.3 Deleting](#53-deleting)
  - [5.4 Converting today's pipelines](#54-converting-todays-pipelines)
  - [5.5 Repeating a step with `forEach`](#55-repeating-a-step-with-foreach)
- [6. Results and outputs](#6-results-and-outputs)
- [7. Required Promises and versions](#7-required-promises-and-versions)
  - [7.1 Upgrading children](#71-upgrading-children)
- [8. Status and readiness](#8-status-and-readiness)
- [9. Permissions](#9-permissions)
- [10. Step defaults and dry runs](#10-step-defaults-and-dry-runs)
- [11. Breaking changes](#11-breaking-changes)
  - [11.1 Status conditions](#111-status-conditions)
  - [11.2 Reserved status fields](#112-reserved-status-fields)
  - [11.3 `rbac.permissions` on pipelines](#113-rbacpermissions-on-pipelines)
- [12. Moving over from v1alpha1](#12-moving-over-from-v1alpha1)
- [13. Open questions](#13-open-questions)
- [14. Full example](#14-full-example)

## 1. Why are we changing the Promise?

The main reason is **compound Promises**: Promises built out of other Promises.

Today, a compound Promise is a pipeline that writes other Promises' requests into `/kratix/output`. Kratix does not know those requests belong together. This causes a few problems:

- **The author writes the glue.** They write their own code to wait for each child request, and to pass values (like a database host) from one child to the next.
- **Deleting is hard.** There is no simple way to delete the children in the right order.
- **Status hides the detail.** When something breaks, the developer who made the request sees one status. It says nothing about the parts underneath it.

Fixing this means changing other parts of the Promise too. A compound needs to know which values a child gives back, and when a child counts as "working". While we are making these changes, we also want to tidy up the spec. For example, `dependencies` and `workflows.promise` overlap today.

So this proposal does three things at once:

1. **Simplify the Promise spec.** Split what the Promise sets up from what runs for each request, and remove fields that overlap.
2. **Make it more expressive.** Outputs, a clear meaning of "ready", steps that run in order, and work that runs only on delete.
3. **Make compounds first class.** Kratix handles the order, waiting, values, status and clean-up for you.

## 2. A compound Promise at a glance

Here is an app environment built from a Postgres database and a web service:

```yaml
apiVersion: platform.kratix.io/v1
kind: Promise
metadata:
  name: app-environment
spec:
  api: ...                                         # the AppEnvironment CRD, with spec.size
  requiredPromises:                                # every Promise the steps use, and which versions fit
    - name: postgres
      version:
        ranges:
          - ^1.4
    - name: web-service
      version:
        ranges:
          - ^5.0
  resource:
    steps:
      - id: db
        request:
          promiseName: postgres
          spec:
            size: ${self.spec.size}
      - id: app
        request:
          promiseName: web-service
          spec:
            databaseHost: ${db.status.outputs.host}  # the postgres Promise declares a host output
    outputs:
      url:
        type: string
        value: ${app.status.outputs.url}
```

When a developer requests an `AppEnvironment`:

1. Kratix creates the Postgres request and waits for it to be Ready.
2. `app` reads the host from `db`, so it only starts once `db` is Ready.
3. Once `app` is Ready, its URL becomes the `AppEnvironment`'s `url` output.

Deleting the request deletes `app` first, then `db`.

There is no pipeline, no code that waits, and no trick to send requests back to the platform cluster.

The developer can see every part of what they asked for, with a new CLI command:

> [!NOTE]
> The `kubectl kratix tree`, `kubectl kratix orphan` and `kubectl kratix build rbac` commands in this document **do not exist yet**. They are part of this proposal.

```
$ kubectl kratix tree appenvironment/shop -n team-shop
STEP   OBJECT                 VERSION  READY  DETAIL
       AppEnvironment/shop    v2.1.0   False  app: configure pipeline running (2 of 3)
db     Postgres/shop-db       v1.4.3   True   health checks passed
app    WebService/shop-app    v5.2.0   False  configure pipeline running (2 of 3)
```

## 3. The new Promise shape

```yaml
apiVersion: platform.kratix.io/v1
kind: Promise
metadata:
  name: postgres
  labels:
    kratix.io/promise-version: v1.4.0
spec:
  api: ...
  destinationSelectors: ...
  requiredPromises: ...
  promise:              # runs for the Promise itself, when it is installed or updated
    readiness: ...
    stepDefaults: ...
    dryRun: ...
    steps: ...
    outputs: ...
  resource:             # runs for each request
    readiness: ...
    stepDefaults: ...
    dryRun: ...
    steps: ...
    outputs: ...
```

`promise` and `resource` have exactly the same fields, and support the same kinds of step.

| Field | What it is | Change from `v1alpha1` |
| --- | --- | --- |
| `api` | The CRD: what a request looks like. | Unchanged |
| `destinationSelectors` | Which Destinations the workloads go to. | Unchanged. An entry can now also take a `directory` |
| `requiredPromises` | Other Promises this one uses, and which versions of them fit. | `version` now takes a range or pattern, not one exact version |
| `promise` | What runs for the Promise itself, when it is installed or updated. | Replaces `workflows.promise` and `dependencies` |
| `resource` | What runs for each request. | Replaces `workflows.resource` |
| ↳ `steps` | The work: pipelines, manifests, and requests to other Promises. | Replaces the lists of pipelines, and `dependencies` |
| ↳ `outputs` | The values shown in `status.outputs`, as a contract others can rely on. | New |
| ↳ `readiness` | How long Kratix waits before it says something is stuck. | New |
| ↳ `stepDefaults` | Settings every step starts from, such as the pipeline namespace. | Replaces `workflows.config` |
| ↳ `dryRun` | Whether dry runs are supported, and where they run. | Was `workflows.config.dryRun` |
| `status` | What Kratix reports back. | **Breaking:** most of today's conditions and fields are removed |

Here is how today's fields map across:

```yaml
promise:
  steps:
    - id: crds                       # was spec.dependencies
      manifests:
        - apiVersion: apiextensions.k8s.io/v1
          kind: CustomResourceDefinition
          ...
    - id: operator                   # was workflows.promise.configure
      pipeline:
        configure:
          containers:
            - name: install
              image: ghcr.io/acme/pg-operator:1.0
resource:
  steps:
    - id: provision                  # was workflows.resource.configure and .delete
      pipeline:
        configure:
          containers:
            - name: provision
              image: ghcr.io/acme/pg-provision:1.4
        delete:
          containers:
            - name: backup
              image: ghcr.io/acme/pg-backup:1.4
```

## 4. Steps

A step is one piece of work. Each step is exactly one kind:

| Kind | What it does |
| --- | --- |
| `pipeline` | Runs containers, like today's pipelines. It can read values from other steps (`inputs`) and write values for them (`results`). |
| `manifests` | Sends objects to Destinations without running a container. Values can use CEL. Replaces `dependencies`, and can now be used for each request too. |
| `request` | Requests another Promise (or another kind of Kubernetes object) as a child that this Promise owns. This is how compounds work. |
| `claim` | Shares one child between several requests, such as one encryption key for many databases. The first request creates it, and it is deleted when the last one goes. |
| `require` | Uses an object this Promise never creates or deletes, such as a certificate authority run by another team. |

### 4.1 Fields every step has

| Field | Meaning |
| --- | --- |
| `id` | The step's name. Other steps use it to read from this one. |
| `needs` | Steps this one depends on without reading anything from them. |
| `includeWhen` | Only include the step when this is true, for example `${self.spec.cache == "redis"}`. |
| `forEach`, `key`, `maxParallel` | Repeat the step once per item in a list, such as one bucket per name. `maxParallel` limits how many copies run at once. |
| `readyWhen` | Extra conditions for the step to count as Ready. For objects where Kratix can't tell. |
| `deletionPolicy` | `Delete` (default) or `Orphan`. `Orphan` keeps what the step made, such as a bucket of customer data. |
| `renamedFrom` | Earlier ids of the step, so renaming a step does not recreate what it made. |

### 4.2 `pipeline` steps

```yaml
resource:
  steps:
    - id: db
      pipeline:
        configure:
          containers:
            - name: provision
              image: ghcr.io/acme/pg-provision:1.4
        results:                             # written to /kratix/metadata/results.yaml
          host:
            type: string
    - id: register
      pipeline:
        inputs:
          host: ${db.results.host}           # reads from db, so runs after it
        configure:
          containers:
            - name: add-to-catalog
              image: ghcr.io/acme/catalog:1.1
```

- `configure` and `delete` take the same fields as today's Pipeline `spec`.
- The step's `id` replaces the Pipeline's `metadata.name`.
- `inputs` are mounted at `/kratix/input/inputs.yaml`.
- The pipeline writes its `results` to `/kratix/metadata/results.yaml`. The step fails if a declared result is missing or has the wrong type.

A step can have **only** a `delete` pipeline, for work that only happens on delete, such as a final backup:

```yaml
- id: snapshot
  needs:
    - db                                     # db still exists when the backup runs
  pipeline:
    delete:
      containers:
        - name: final-backup
          image: ghcr.io/acme/pg-backup:1.4
```

### 4.3 `manifests` steps

```yaml
- id: config
  manifests:
    - apiVersion: v1
      kind: ConfigMap
      metadata:
        name: ${self.metadata.name}-config
      data:
        dbHost: ${db.results.host}
```

Sends objects to Destinations without running a container. CEL is allowed only in values.

### 4.4 `request` steps

A `request` step asks another Promise for a request that this Promise owns. We call it a **child**. Kratix creates it, waits for it, passes on its outputs, and deletes it in order, like any other step. See [the example above](#2-a-compound-promise-at-a-glance).

- `promiseName` must be listed in `requiredPromises`.
- The child's name defaults to the parent's name plus the step id, such as `shop-db`.
- Developers never change a child directly. They change their own request, and the compound passes the change on.
- Kratix refuses a direct delete of a child that a compound owns. If a child gets stuck while deleting, a person can let the delete finish without it, with a new CLI command: `kubectl kratix orphan appenvironment/shop db`.
- A child's workloads go to the Destinations its own Promise selects.

**A spec worked out by a pipeline.** When a child's spec needs more logic than CEL allows, a pipeline works it out and a `request` step creates the child. Kratix checks the spec against the child Promise's API first.

```yaml
- id: plan
  pipeline:
    configure:
      containers:
        - name: plan-db
          image: ghcr.io/acme/plan-db:1.0
    results:
      dbSpec:
        type: object
- id: db
  request:
    promiseName: postgres
    spec: ${plan.results.dbSpec}             # the whole spec comes from the pipeline
```

**Objects from other tools.** A `request` step can also create an object that no Promise provides, such as a kro instance or a Crossplane claim. `readyWhen` is optional. Without it, Kratix uses the object's standard `Ready` condition, if it has one. If the object shows it is ready in a different way, say how with `readyWhen`:

```yaml
- id: app
  request:
    apiVersion: kro.run/v1alpha1
    kind: WebApplication
    spec:
      image: ${self.spec.image}
  readyWhen:
    - ${app.status.state == "ACTIVE"}
```

**Picking a Promise per request.** Write one `request` step per Promise, each with `includeWhen`:

```yaml
- id: postgres
  includeWhen: ${self.spec.engine == "postgres"}
  request:
    promiseName: postgres
    spec:
      size: ${self.spec.size}
- id: mysql
  includeWhen: ${self.spec.engine == "mysql"}
  request:
    promiseName: mysql
    spec:
      size: ${self.spec.size}
```

### 4.5 `claim` steps

Sometimes several requests should share one child. For example, every database in a namespace could use the same encryption key. A `claim` step does this. It works a bit like a PersistentVolumeClaim: it asks for an object by name, uses it if it already exists, and creates it if not.

```yaml
- id: kms
  claim:
    promiseName: kms-key
    name: ${self.spec.kmsKey}                # requests that use the same name share one KmsKey
    createWith:                              # only used by the claim that creates it
      spec:
        rotation: 90d
```

Here, every `AppEnvironment` request in the namespace that names the same key uses the same `KmsKey`.

A claim takes:

- `promiseName`, or `apiVersion` and `kind` for an object that no Promise provides.
- `name`. This is required. Requests that use the same name share the same object.
- `createWith`. The object's top-level fields, such as `metadata`, `spec` or `data`. Because it takes top-level fields, a claim also works for objects with no `spec`, such as a ConfigMap.

What Kratix does depends on what already exists with that name:

| What exists | What Kratix does |
| --- | --- |
| Nothing | Creates the object from `createWith`, and marks it as shared. |
| A shared object | Adds this request to the object's list of users. It does not change the object. If this request's `createWith` is different, the request's status says so. |
| An object that is not shared | Leaves it alone. The step fails with a name clash. |

Some more rules:

- **A claimed child has no single owner.** Kratix stops it being deleted while any request still uses it. It is deleted when the last request that uses it goes, unless the step has `deletionPolicy: Orphan`.
- **People can change the shared object directly.** Once the object exists, `createWith` is ignored. If someone changes the object and its outputs change, Kratix runs the steps that read them again, in every request that uses it.
- **Its version must fit every user.** The child's version must fit the `version` rule that each user's Promise gives it in `requiredPromises`. If it does not fit for a request, that request stops being Ready.
- **It is upgraded on its own.** A claimed child is upgraded like any other request of its Promise, not by the requests that share it. See [Upgrading children](#71-upgrading-children).
- **Sharing only works within a namespace.** Should this change? See [Q1](#13-open-questions).

### 4.6 `require` steps

Some things a Promise needs are run by someone else, like the security team's certificate authority. A `require` step uses them without ever creating or deleting them.

```yaml
resource:
  steps:
    - id: ca
      require:
        promiseName: certificate-authority
        name: platform-ca
        namespace: security                  # optional; the request's own namespace by default
```

- If the object does not exist, the step waits. Kratix never creates it.
- Steps that read `ca` wait until it is Ready.
- Kratix stops a required request from being deleted while something uses it.
- It can also point at a plain Kubernetes object, such as a ConfigMap, with `apiVersion` and `kind`.

## 5. How steps run: the step graph

Kratix does not run steps from top to bottom. It builds a **graph** of the steps, then uses the graph to decide what runs when. The order you write the steps in does not matter.

The graph is a DAG (directed acyclic graph). In plain words:

- **Directed:** each link goes one way. "`app` depends on `db`" is not the same as "`db` depends on `app`".
- **Acyclic:** there are no loops. If `a` depends on `b` and `b` depends on `a`, Kratix rejects the Promise.

### 5.1 Where the links come from

A step depends on another step in two ways:

1. **It reads from it.** If a step uses `${db...}` anywhere, it depends on `db`. Kratix finds these for you.
2. **It lists it in `needs`.** Use this when a step must come after another one but doesn't read anything from it.

Here is an example. The comments show each link:

```yaml
resource:
  steps:
    - id: network
      pipeline:
        configure:
          containers:
            - name: find-subnet
              image: ghcr.io/acme/find-subnet:1.4
        results:
          subnetId:
            type: string
    - id: cache
      request:
        promiseName: redis
        spec:
          memory: 1Gi
    - id: db
      request:
        promiseName: postgres
        spec:
          subnet: ${network.results.subnetId}         # reads network: db depends on network
    - id: app
      request:
        promiseName: web-service
        spec:
          databaseHost: ${db.status.outputs.host}     # reads db: app depends on db
          cacheHost: ${cache.status.outputs.host}     # reads cache: app depends on cache
    - id: dns
      request:
        promiseName: dns-record
        spec:
          target: ${app.status.outputs.loadBalancer}  # reads app: dns depends on app
    - id: snapshot
      needs:
        - db                                          # snapshot depends on db, without reading it
      pipeline:
        delete:
          containers:
            - name: final-backup
              image: ghcr.io/acme/pg-backup:1.4
```

This gives the graph below. An arrow from `network` to `db` means "`db` depends on `network`".

```mermaid
flowchart LR
  network --> db
  db --> app
  cache --> app
  app --> dns
  db --> snapshot
```

### 5.2 Creating and updating

A step starts once **every** step it depends on is Ready. Steps that don't depend on each other run at the same time.

For the example above:

| Stage | Steps | Why |
| --- | --- | --- |
| 1 | `network`, `cache` | They depend on nothing, so they start straight away, at the same time |
| 2 | `db` | Waits for `network` to be Ready |
| 3 | `app` | Waits for both `db` and `cache` to be Ready |
| 4 | `dns` | Waits for `app` to be Ready |

`snapshot` only has a `delete` pipeline, so it does nothing on create.

**Changes.** When the request changes, Kratix works out every step again and changes only what is different. A step runs again when anything it reads changes. The steps that depend on it then run again in graph order.

**Failures.** When a step fails, the request's status names it. Steps that depend on it wait. Steps that don't depend on it carry on. If the request is still not Ready after `progressDeadline`, it goes `Stalled`.

### 5.3 Deleting

> [!NOTE]
> **This is new.** In `v1alpha1`, a Promise has a single `delete` pipeline. It runs first, and then Kratix removes everything the configure pipelines made, all at once. You can't run anything in between, or choose what goes first.
>
> In `v1`, every step can have its own `delete` pipeline, and Kratix deletes the steps one at a time, in an order you control.

Deleting works in two parts:

1. **Kratix walks the graph in reverse.** This is the default order.
2. **You can add steps that only run on delete.** They do nothing on create. You use `needs` to say when they run during the delete.

So the delete order is not simply the create order backwards. It is the create order backwards, plus any delete-only steps you add.

**1. Walking the graph in reverse**

A step is deleted only after every step that depends on it has gone. So when a step's `delete` pipeline runs, everything it depends on still exists.

For the example above:

| Stage | Steps | Why |
| --- | --- | --- |
| 1 | `dns` is deleted, and `snapshot` runs its delete pipeline | Nothing depends on them |
| 2 | `app` | `dns` has gone |
| 3 | `db`, `cache` | `app` and `snapshot` have gone |
| 4 | `network` | `db` has gone |

**2. Delete-only steps**

Sometimes you need to do something on delete that has no place in the create order. For example, taking a final backup, or removing the app from an external catalogue.

For this, add a step that only has a `delete` pipeline. It does nothing on create. Its `needs` say what must still exist when it runs:

- **With `needs`**, it runs before the steps it lists are deleted. In the example above, `snapshot` lists `db`, so the final backup runs while `db` still exists. `db` waits for it.
- **Without `needs`**, it runs last, after every other step has gone. Use this for final clean-up:

```yaml
- id: deregister
  pipeline:
    delete:
      containers:
        - name: remove-from-catalogue
          image: ghcr.io/acme/catalogue-remove:1.0
```

Some more rules:

- **Nothing is deleted while something still depends on it.** This applies to children too. Kratix deletes child requests in this same reverse order.
- **Shared children wait for their last user.** When a request is deleted, Kratix removes it from the users of each child it claims. The child itself is only deleted when no request uses it any more.
- **Progress is saved on the request.** If the Kratix controller restarts part-way through a delete, it carries on from where it stopped.
- **A step can be removed without deleting the request.** For example, when `includeWhen` becomes false. Kratix first updates the steps that read from it, then deletes it.
- **`deletionPolicy: Orphan`** keeps what a step made when it is deleted, such as a bucket of customer data.
- **Stuck deletes are visible.** If something won't delete, the request says which step is stuck. After `deletionDeadline`, the request goes `Stalled`.

### 5.4 Converting today's pipelines

Today's pipelines run one after another, in the order they are listed. When Kratix converts a `v1alpha1` Promise, each pipeline becomes a step that `needs` the one before it. That makes a straight line in the graph, so existing Promises run in the same order as before.

### 5.5 Repeating a step with `forEach`

```yaml
- id: buckets
  forEach: ${self.spec.buckets}
  maxParallel: 5                             # optional: at most five copies at once
  request:
    promiseName: s3-bucket
    spec:
      name: ${each}                          # each is the current item
```

`forEach` makes one copy of the step per item. The copies do not depend on each other, so they run at the same time, unless `maxParallel` sets a limit. They all wait for whatever the step depends on. Removing an item from the list deletes only that item's copy.

## 6. Results and outputs

There are three ways a step can produce values. Each is for a different reader:

| What it is for | Where it goes | Who reads it | Checked? |
| --- | --- | --- | --- |
| A value other steps in this Promise use | `results`, written to `/kratix/metadata/results.yaml` | Other steps, and `outputs` | Yes. The step fails if a result is missing or has the wrong type |
| A declared value others can depend on, like a contract | `outputs`, shown in `status.outputs` | Parent compounds, portals, scripts and developers | Yes. Type checked, and checked when a Promise is upgraded |
| Extra information for people | Any field in `/kratix/metadata/status.yaml`, as today | People reading the status | No |

```yaml
resource:
  outputs:
    host:
      type: string
      value: ${db.results.host}
    credentials:
      type: object
      x-kratix-secret-ref: true              # a reference to a Secret, hidden from UIs
      value: ${db.results.credentials}
```

- `resource.outputs` appear in each request's `status.outputs`. `promise.outputs` appear in the Promise's own `status.outputs`.
- Each output's `value` is a CEL expression. It can mix in the request, such as `"postgres://${db.results.host}/${self.metadata.name}"`.
- Outputs should hold **references** to secrets (such as a Secret name and key), never the secret itself.
- Steps under `resource` can read the Promise's outputs through `${promise.status.outputs...}`.

## 7. Required Promises and versions

```yaml
requiredPromises:
  - name: cert-manager
    version:
      ranges:                                # semver ranges
        - ^1.2
  - name: vault
    version:
      matches:                               # patterns, for teams that don't use semver
        - '2026\.1[0-2]-.*'
  - name: redis
    optional: true                           # only some requests use it
```

- `requiredPromises` must list **every** Promise this Promise's steps use. If a step names a Promise that is not in the list, the Promise is rejected.
- `version` now takes a rule, not one exact version. There are two kinds of rule, and both are supported, so you can use whichever fits how you number your releases:
  - **`ranges`**: a list of semver ranges, such as `^1.2` or `>=1.2 <2`. A range that is not valid semver is rejected when the Promise is applied. The newest version is the highest semver version.
  - **`matches`**: a list of regex patterns, for teams that don't use semver. For example, `2026\.11-.*` matches `2026.11-hotfix3`. The newest version is the one installed most recently.
- A Promise's own version still comes from the `kratix.io/promise-version` label.
- An `optional` entry does not stop the Promise being Ready. A step that uses it waits until it is installed.

**Output checks.** Kratix checks that every child output a compound reads is declared. It checks when the compound is applied, and again when a child Promise is upgraded. For example: if postgres `1.6` drops the `host` output that `app-environment` reads, the `app-environment` Promise stops being Ready.

### 7.1 Upgrading children

Today, every request has a [ResourceBinding](https://docs.kratix.io/main/reference/promises/promise-upgrade/resource-bindings). It says which version (PromiseRevision) of its Promise the request uses. That can be `latest`, or a pinned version.

Children of a compound have ResourceBindings too. Kratix creates every child on the newest installed version of its Promise that fits the range in `requiredPromises`. After that, `upgradePolicy` says who moves the child's ResourceBinding:

```yaml
requiredPromises:
  - name: postgres
    version:
      ranges:
        - ^1.4
    upgradePolicy: Independent               # default is WithParent
```

- **`WithParent`** (the default). The child moves with its parent. When the parent request is upgraded, Kratix moves the child to the newest installed version that fits the range. A new version of the child Promise does nothing on its own. It waits until the parent is next upgraded.
- **`Independent`**. Upgrading the parent never moves the child. The child's ResourceBinding is moved separately, like any other request, within the range.

| What happens | `WithParent` | `Independent` |
| --- | --- | --- |
| The parent request is upgraded | The child moves to the newest installed version that fits the range | The child stays. If it no longer fits the range, the parent stops being Ready |
| A new child Promise version that fits the range is installed | Nothing, until the parent is next upgraded | Nothing, until the child's ResourceBinding is moved |
| A new child Promise version outside the range is installed | Nothing | Nothing |

With `WithParent`, a compound upgrades as one unit: the parent and all its children move together. Children upgrade in graph order.

`upgradePolicy` only applies to children from `request` steps. A child from a `claim` step is shared, so no single parent can move it. It is upgraded on its own, like any other request of its Promise. The same goes for objects that `require` steps use.

In an emergency, a person can move a child outside the range by editing its ResourceBinding by hand. The parent request then stops being Ready, so the problem is visible.

## 8. Status and readiness

```yaml
status:
  observedGeneration: 4
  conditions:                                # Ready, Reconciling, Stalled
    - type: Ready
      status: "False"
      reason: ChildNotReady
      message: "step db: Postgres team-shop/shop-db is not Ready"
  outputs:
    host: shop-db.team-shop
  kratix: ...                                # Kratix's own record of each step
  # any other field is written by pipelines through status.yaml
```

Every request and every Promise has three conditions. They follow the Kubernetes [kstatus](https://github.com/kubernetes-sigs/cli-utils/blob/master/pkg/kstatus/README.md) convention, so `kubectl wait`, Flux and Helm can wait on any Kratix request:

- **`Ready`**: everything is working. When it is `False`, the reason and message say why.
- **`Reconciling`**: Kratix is working on it, or it is paused.
- **`Stalled`**: a deadline has passed and a person needs to look.

A request is Ready when:

- its Promise is Ready;
- its steps have finished;
- its health checks pass, if the Promise has any;
- every child is Ready, if it has children;
- every child is on a version that fits the range in `requiredPromises`.

A Promise is Ready when its `promise` steps are Ready, and every Promise it requires (except optional ones) is Ready, with a version that fits.

A Promise with no health checks is Ready once its steps finish and its workloads are written to the state store. That doesn't mean they are running on their Destination yet.

```yaml
resource:
  readiness:
    progressDeadline: 20m                    # not Ready after 20 minutes: Stalled
    deletionDeadline: 30m                    # still deleting after 30 minutes: Stalled
```

Kratix reserves four top-level status fields: `observedGeneration`, `conditions`, `outputs` and `kratix`. Pipelines can still write any other field through `status.yaml`.

<details>
<summary><b>Full list of status fields that change</b></summary>

| Today (`v1alpha1`) | In `v1` |
| --- | --- |
| Request conditions `Reconciled`, `ConfigureWorkflowCompleted`, `DeleteWorkflowCompleted`, `WorksSucceeded`, `PromiseAvailable`, `HealthChecksSucceeded` | `Ready`, `Reconciling` and `Stalled`, with the detail in the reason |
| Promise conditions `Available`, `Reconciled`, `ConfigureWorkflowCompleted`, `WorksSucceeded`, `RequirementsFulfilled` | `Ready`, `Reconciling` and `Stalled`, with the detail in the reason |
| `status.kratix.workflows` | `status.kratix.steps` |
| Request `status.healthStatus`, `status.lastSuccessfulConfigureWorkflowTime` | Moved under `status.kratix` |
| Promise `status.kind`, `apiVersion`, `version`, `requiredPromises`, `requiredBy` | Moved under `status.kratix` |
| Promise `status.status`, `lastAvailableTime` | Removed. `Ready` says the same |
| `status.message` written by Kratix | Kratix stops writing it. Pipelines can still set it |
| Pipelines writing `outputs`, `conditions`, `observedGeneration` or `kratix` through `status.yaml` | Refused |

</details>

## 9. Permissions

Each Promise gets one ClusterRole that lists everything Kratix needs for it. Because steps name every kind they use, Kratix knows what a Promise needs before anything runs.

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: kratix-app-environment
  labels:
    rbac.kratix.io/aggregate-to-kratix: "true"   # adds it to Kratix's permissions
rules:
  - apiGroups:                                   # the Promise's own API
      - platform.acme.io
    resources:
      - appenvironments
      - appenvironments/status
    verbs:
      - "*"
  - apiGroups:                                   # the Promises its steps request or claim
      - platform.acme.io
    resources:
      - postgres
      - webservices
    verbs:
      - "*"
  - apiGroups:                                   # what it requires: read only
      - platform.acme.io
    resources:
      - certificateauthorities
    verbs:
      - get
      - list
      - watch
```

- **By default, nothing changes for you.** Kratix creates each Promise's role itself, as it does today. To do this, Kratix holds the `escalate` and `bind` permissions.
- **You can opt out.** If you don't want Kratix to hold `escalate` and `bind`, remove them and install each Promise's role yourself. A new CLI command, `kubectl kratix build rbac app-environment.yaml`, writes the role for you to review.
- **Missing permissions are clear.** If Kratix is missing a permission, the Promise is not Ready, and its status names the permission and the step that needs it.
- **Pipelines that need extra permissions** use a service account your team manages, through `rbac.serviceAccount`. A Promise that uses `rbac.permissions` is refused.

Who can make requests does not change. For a compound, developers only need access to the compound itself. Kratix creates the children.

## 10. Step defaults and dry runs

```yaml
resource:
  stepDefaults:
    pipeline:                                    # every pipeline step starts from these
      namespace: team-workflows
      reconciliationInterval: 1h
      configure:
        nodeSelector:
          pool: pipelines
        rbac:
          serviceAccount: team-pipelines
      delete:
        nodeSelector:
          pool: pipelines
  dryRun:
    supported: true                              # every pipeline step honours KRATIX_DRY_RUN
    namespace: kratix-dry-runs                   # every dry-run pipeline runs here
  steps:
    - id: provision
      pipeline:
        namespace: cloud-creds                   # overrides the default for this step only
        configure: ...
```

`stepDefaults` replaces `workflows.config`. A step can override any of it. This means:

- Promise pipelines and resource pipelines can run in different namespaces.
- One step that needs a powerful credential can run apart from the rest.
- `reconciliationInterval` applies to a step, not the whole request. If a step runs again and its results are the same, the steps after it don't run.
- Dry runs can run in their own namespace, away from the Secrets that real pipelines use.
- A compound supports dry runs only if every Promise its steps request or claim also supports them. Kratix rejects the Promise otherwise.

## 11. Breaking changes

Most Promises will keep working without changes. Three things break. Each one below says how to check if you are affected, and what to change.

### 11.1 Status conditions

Today's conditions are replaced by `Ready`, `Reconciling` and `Stalled` (see [Status and readiness](#8-status-and-readiness)). Anything that reads the old ones needs updating: CI scripts, GitOps health checks, dashboards, portals, and `kubectl wait`.

**How to check.** Search your CI scripts, GitOps config, Promise Workflows, dashboards and portal code for the old condition names:

```bash
grep -rnE "Reconciled|ConfigureWorkflowCompleted|DeleteWorkflowCompleted|WorksSucceeded|PromiseAvailable|HealthChecksSucceeded|RequirementsFulfilled" .
```

Also look for reads of the Promise's `status.status`, `lastAvailableTime` or `healthStatus`.

**What to change.** Most of today's conditions were one part of "is it working?". In `v1`, `Ready` covers all of those parts, and its reason and message say which part is not working yet.

| If you check this today | Check this in `v1` |
| --- | --- |
| `kubectl wait --for=condition=Reconciled` | `kubectl wait --for=condition=Ready` |
| Promise `Available` is `True` | Promise `Ready` is `True` |
| `ConfigureWorkflowCompleted`, `WorksSucceeded`, `HealthChecksSucceeded`, `PromiseAvailable` or `RequirementsFulfilled` is `True` | `Ready` is `True` |
| One of the above is `False`, to spot a failure | `Ready` is `False`. The reason and message say which step or part failed. If it is still not Ready after `progressDeadline`, `Stalled` becomes `True` |
| `DeleteWorkflowCompleted` | The request is gone. If it is still deleting after `deletionDeadline`, `Stalled` becomes `True` |
| Whether Kratix is still working on it | `Reconciling` is `True` |

GitOps tools that understand kstatus, such as Flux, need no custom health check for Kratix requests. If you wrote your own health check (for example, in Argo CD), change it to look at `Ready`.

### 11.2 Reserved status fields

Pipelines can no longer write `outputs`, `conditions`, `observedGeneration` or `kratix` at the top level of `status` through `status.yaml`. Kratix now owns these fields.

**How to check.** Look at the code in your pipelines that writes `/kratix/metadata/status.yaml`.

**What to change.** Write those values under a different name. If the value is something other Promises or people should rely on, declare it as an [output](#6-results-and-outputs) instead.

### 11.3 `rbac.permissions` on pipelines

In `v1alpha1`, a pipeline can list extra permissions in `rbac.permissions`, and Kratix creates a ServiceAccount and roles for it. In `v1`, a Promise that uses `rbac.permissions` is refused. Instead, your team creates the ServiceAccount and its roles, and the pipeline uses them through `rbac.serviceAccount`. This keeps what a pipeline can do in your hands, not Kratix's.

**How to check.** Look at the Promises installed on your platform:

```bash
kubectl get promises -o yaml | grep -n "permissions:"
```

**What to change.** Take a `v1alpha1` pipeline that reads Secrets in the `cloud-creds` namespace:

```yaml
workflows:
  resource:
    configure:
      - apiVersion: platform.kratix.io/v1alpha1
        kind: Pipeline
        metadata:
          name: provision
        spec:
          rbac:
            permissions:
              - apiGroups:
                  - ""
                resources:
                  - secrets
                verbs:
                  - get
                resourceNamespace: cloud-creds
          containers:
            - name: provision
              image: ghcr.io/acme/pg-provision:1.4
```

1. Create a ServiceAccount in the namespace the pipeline runs in, and give it the same permissions with a Role and a RoleBinding:

   ```yaml
   apiVersion: v1
   kind: ServiceAccount
   metadata:
     name: provision-pipeline
     namespace: team-workflows
   ---
   apiVersion: rbac.authorization.k8s.io/v1
   kind: Role
   metadata:
     name: read-secrets
     namespace: cloud-creds
   rules:
     - apiGroups:
         - ""
       resources:
         - secrets
       verbs:
         - get
   ---
   apiVersion: rbac.authorization.k8s.io/v1
   kind: RoleBinding
   metadata:
     name: provision-pipeline-read-secrets
     namespace: cloud-creds
   roleRef:
     apiGroup: rbac.authorization.k8s.io
     kind: Role
     name: read-secrets
   subjects:
     - kind: ServiceAccount
       name: provision-pipeline
       namespace: team-workflows
   ```

   If a permission used `resourceNamespace: "*"`, use a ClusterRole and a ClusterRoleBinding instead.

2. Point the step at the ServiceAccount:

   ```yaml
   resource:
     steps:
       - id: provision
         pipeline:
           namespace: team-workflows
           configure:
             rbac:
               serviceAccount: provision-pipeline
             containers:
               - name: provision
                 image: ghcr.io/acme/pg-provision:1.4
   ```

To use the same ServiceAccount for every pipeline in a Promise, set it once in [`stepDefaults`](#10-step-defaults-and-dry-runs).

## 12. Moving over from v1alpha1

**We propose a Kubernetes conversion webhook.** The Promise CRD would serve both `v1alpha1` and `v1`, and store `v1`. This means:

- You can keep applying your `v1alpha1` Promises as they are. Kratix converts them to `v1` when they are stored.
- Conversion is designed to go forwards, from `v1alpha1` to `v1`. Reading a Promise back as `v1alpha1` would lose anything that only exists in `v1`, so tools should read Promises as `v1`.
- You can move each Promise over to `v1` when it suits you. You don't have to move them all at once.

Conversion is best effort. Most fields map across, but the [breaking changes](#11-breaking-changes) above still need action.

**Existing compound Promises** also keep working unchanged. Moving one over to `request` steps can happen in two stages, at your own pace:

1. **Link.** Your pipeline adds three new labels to each child request it already writes. They tell Kratix which request is the child's parent:

   ```yaml
   metadata:
     labels:
       kratix.io/parent-promise-name: app-environment
       kratix.io/parent-resource-name: shop
       kratix.io/parent-resource-namespace: team-shop
   ```

   Kratix then knows these children belong to the compound. They show up in `kubectl kratix tree` and in the compound's status. Kratix does not order or delete them yet.
2. **Declare.** Move the children into `request` steps. Existing children that carry the labels are adopted, not recreated.

## 13. Open questions

These are not decided yet, and we would like your input. They are numbered so you can refer to them in comments, such as "Q3".

1. **Claims across namespaces.** Today, a [`claim` step](#45-claim-steps) can only share a child in the request's own namespace. Should a claim be able to share a child that lives in a different namespace? For example, one namespace that holds what several teams share.
2. **Promise version.** Should a Promise's version stay in the `kratix.io/promise-version` label, or move to a field in its spec?
3. **Secret references.** Should `x-kratix-secret-ref` have a fixed format, such as a Secret name and a key? Kratix could then watch the Secret, and run the steps that read it again when it changes.
4. **Reading `forEach` results.** How should a step read the objects a `forEach` step made: as a list, or as a map by key?
5. **Where a Promise can be used.** Should a Promise be available only in some namespaces? Or only usable inside a compound, and not requested directly?
6. **Steps for every Promise.** How should a platform team add the same steps to many Promises (such as a policy check, or cost labels) in a way Promise authors can't remove?
7. **Sharing step definitions.** How should Promises share a step's definition, not only its image? For example, something like Tekton task references, or GitHub reusable workflows.
8. **Claims that ask for something different.** When a claim's `createWith` does not match the shared child that already has its name, Kratix shares the child anyway, and the request's status says they differ. Should Kratix refuse to share it instead, or create a separate child?

## 14. Full example

<details>
<summary><b>An AppEnvironment compound that uses every kind of step</b></summary>

An `AppEnvironment` built from Promises owned by other teams.

```mermaid
flowchart LR
  network["network · pipeline"]
  kms["kms · claim on kms-key"]
  db["db · postgres"]
  config["config · manifests"]
  cache["cache · redis, optional"]
  tenants["tenants · tenant-schema, one per tenant"]
  app["app · web-service"]
  dns["dns · dns-record"]
  register["register · pipeline"]
  drain["drain · delete only"]
  buckets["buckets · s3-bucket, one per name"]
  ca(["ca · require"])
  network --> db
  kms --> db
  db --> config
  db --> tenants
  db --> app
  cache --> app
  ca --> app
  app --> dns
  app --> drain
  dns --> register
  tenants --> register
```

An arrow means the later step reads from or needs the earlier one. So it runs after it, and is deleted before it.

```yaml
apiVersion: platform.kratix.io/v1
kind: Promise
metadata:
  name: app-environment
  labels:
    kratix.io/promise-version: v2.1.0
spec:
  api:
    apiVersion: apiextensions.k8s.io/v1
    kind: CustomResourceDefinition
    metadata:
      name: appenvironments.platform.acme.io
    spec:
      group: platform.acme.io
      scope: Namespaced
      names:
        kind: AppEnvironment
        plural: appenvironments
        singular: appenvironment
      versions:
        - name: v1
          served: true
          storage: true
          schema:
            openAPIV3Schema:
              type: object
              properties:
                spec:
                  type: object
                  required:
                    - size
                    - region
                    - kmsKey
                  properties:
                    size:
                      type: string
                      enum:
                        - small
                        - medium
                        - large
                    region:
                      type: string
                    kmsKey:
                      type: string
                    cache:
                      type: boolean
                      default: false
                    tenants:
                      type: array
                      items:
                        type: string
                    buckets:
                      type: array
                      items:
                        type: string

  destinationSelectors:
    - matchLabels:
        environment: dev

  requiredPromises:                              # every Promise the steps use
    - name: certificate-authority
      version:
        ranges:
          - ^1.0
    - name: dns-record
      version:
        ranges:
          - ^1.0
    - name: kms-key
      version:
        ranges:
          - ^1.2
    - name: postgres
      version:
        ranges:
          - ^1.4
    - name: redis
      optional: true                             # only used with cache: true
      version:
        ranges:
          - ~2.3
    - name: s3-bucket
      version:
        ranges:
          - ^3.0
    - name: tenant-schema
      version:
        matches:                                 # this team numbers versions by date
          - '2026\..*'
    - name: web-service
      version:
        ranges:
          - ^5.0

  promise:                                       # runs for the Promise itself, when it is installed or updated
    steps:
      - id: dashboard
        manifests:
          - apiVersion: v1
            kind: ConfigMap
            metadata:
              name: app-environment-dashboard
              labels:
                grafana_dashboard: "1"
            data:
              dashboard.json: ...

  resource:                                      # runs for each request
    readiness:
      progressDeadline: 30m
      deletionDeadline: 30m
    steps:
      - id: ca                                   # run by the security team: used, never created or deleted
        require:
          promiseName: certificate-authority
          name: platform-ca
          namespace: security

      - id: network                              # db reads its result, so waits for it
        pipeline:
          configure:
            containers:
              - name: find-subnet
                image: ghcr.io/acme/find-subnet:1.4
          results:
            subnetId:
              type: string

      - id: kms                                  # shared by every request in the namespace that names the same key
        claim:
          promiseName: kms-key
          name: ${self.spec.kmsKey}
          createWith:
            spec:
              rotation: 90d

      - id: db
        renamedFrom:                             # was called database in v2.0: same object, not a new one
          - database
        request:
          promiseName: postgres
          metadata:
            labels:
              app: ${self.metadata.name}
          spec:
            size: ${self.spec.size}
            subnet: ${network.results.subnetId}
            encryptionKey: ${kms.status.outputs.keyId}

      - id: config
        manifests:
          - apiVersion: v1
            kind: ConfigMap
            metadata:
              name: ${self.metadata.name}-db
            data:
              host: ${db.status.outputs.host}

      - id: cache
        includeWhen: ${self.spec.cache}          # only when the request sets cache: true
        request:
          promiseName: redis
          spec:
            memory: 1Gi

      - id: buckets                              # one child per entry in spec.buckets
        forEach: ${self.spec.buckets}
        deletionPolicy: Orphan                   # keep the data when the request is deleted
        request:
          promiseName: s3-bucket
          spec:
            name: ${each}

      - id: tenants                              # one TenantSchema per entry in spec.tenants
        forEach: ${self.spec.tenants}
        maxParallel: 5                           # at most five at once
        request:
          promiseName: tenant-schema
          spec:
            tenant: ${each}
            dbHost: ${db.status.outputs.host}

      - id: app
        request:
          promiseName: web-service
          spec:
            databaseHost: ${db.status.outputs.host}
            databaseCredentials: ${db.status.outputs.credentials}   # a reference, not the password
            cacheHost: ${self.spec.cache ? cache.status.outputs.host : ""}
            tlsIssuer: ${ca.status.outputs.issuer}

      - id: dns
        request:
          promiseName: dns-record
          spec:
            target: ${app.status.outputs.loadBalancer}

      - id: register
        needs:                                   # reads nothing from tenants, so says so with needs
          - tenants
        pipeline:
          inputs:
            fqdn: ${dns.status.outputs.fqdn}
          configure:
            containers:
              - name: add-to-catalog
                image: ghcr.io/acme/catalog:1.1
          delete:                                # runs while dns and tenants still exist
            containers:
              - name: remove-from-catalog
                image: ghcr.io/acme/catalog:1.1
                args:
                  - --remove

      - id: drain                                # delete only
        needs:                                   # runs before app is deleted
          - app
        pipeline:
          delete:
            containers:
              - name: drain-traffic
                image: ghcr.io/acme/drain:1.0

    outputs:
      url:
        type: string
        value: ${dns.status.outputs.fqdn}
      dbCredentials:
        type: object
        x-kratix-secret-ref: true
        value: ${db.status.outputs.credentials}
```

A developer asks for one:

```yaml
apiVersion: platform.acme.io/v1
kind: AppEnvironment
metadata:
  name: shop
  namespace: team-shop
spec:
  size: medium
  region: eu-west
  kmsKey: team-shop
  cache: true
  tenants:
    - north
    - south
  buckets:
    - images
    - invoices
```

And can see all of it:

```
$ kubectl kratix tree appenvironment/shop -n team-shop
STEP       OBJECT                              VERSION  READY    DETAIL
           AppEnvironment/shop                 v2.1.0   False    app: configure pipeline running (2 of 3)
network    pipeline                            -        True     finished in 41s
kms        KmsKey/team-shop                    v1.2.0   True     claimed, shared by 3 requests
db         Postgres/shop-db                    v1.4.3   True     health checks passed
config     ConfigMap/shop-db                   -        True     dispatched
cache      Redis/shop-cache                    v2.3.1   True     dispatched
buckets    S3Bucket, 2 children                -        True
  images   S3Bucket/shop-buckets-images        v3.0.2   True     dispatched
  invoices S3Bucket/shop-buckets-invoices      v3.0.2   True     dispatched
ca         CertificateAuthority/platform-ca    v1.0.0   True     required, not owned
tenants    TenantSchema, 2 children            -        True
  north    TenantSchema/shop-tenants-north     v2.0.1   True     dispatched
  south    TenantSchema/shop-tenants-south     v2.0.1   True     dispatched
app        WebService/shop-app                 v5.2.0   False    configure pipeline running (2 of 3)
dns        DnsRecord/shop-dns                  -        Unknown  waiting for app
register   pipeline                            -        Unknown  waiting for dns
drain      pipeline                            -        -        runs on delete only
```

"Dispatched" means the object has no health checks, so it counts as Ready once its manifests are sent out.

Deleting `shop` walks the graph in reverse:

1. `register` and `drain` run their delete pipelines.
2. `dns`, `config` and the tenant schemas are deleted.
3. `app` is deleted.
4. `db` and `cache` are deleted. The buckets are kept (`deletionPolicy: Orphan`).
5. `network` is deleted. `shop` stops using `kms`.

`kms` is only deleted if `shop` was the last request using it. `ca` is never deleted, because a `require` step does not own it.

</details>
