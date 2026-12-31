# Kubernetes Rollout Operator

This operator coordinates the rollout of pods between different StatefulSets within a specific namespace and can be used to manage multi-AZ deployments where pods running in each AZ are managed by a dedicated StatefulSet.

## FIPS support

The `grafana/rollout-operator` image is built with `GOFIPS140=v1.26.0` and `CGO_ENABLED=0`, using the frozen Go Cryptographic Module v1.26.0 and the static distroless base without glibc.

FIPS mode is disabled by default. Set `GODEBUG=fips140=on` in the rollout-operator container environment to enable FIPS mode, including FIPS-approved TLS settings. The same image supports both modes.

See [Go's FIPS documentation](https://go.dev/doc/security/fips140) for module validation status, operating environment and compliance requirements.

## How updates work

The operator coordinates the rollout of pods belonging to `StatefulSets` with the `rollout-group` label and updates strategy set to `OnDelete`. The label value should identify the group of StatefulSets to which the StatefulSet belongs to. Make sure the StatefulSet has a label `name` in its `spec.template`, as the operator uses it to find pods belonging to it.

For example, given the following StatefulSets in a namespace:

- `ingester-zone-a` with `rollout-group: ingester`
- `ingester-zone-b` with `rollout-group: ingester`
- `compactor-zone-a` with `rollout-group: compactor`
- `compactor-zone-b` with `rollout-group: compactor`

The operator independently coordinates the rollout of pods of each group:

- Rollout group: `ingester`
  - `ingester-zone-a`
  - `ingester-zone-b`
- Rollout group: `compactor`
  - `compactor-zone-a`
  - `compactor-zone-b`

For each **rollout group**, the operator **guarantees**:

1. Pods in 2 different StatefulSets are not rolled out at the same time
1. Pods in a StatefulSet are rolled out if and only if all pods in all other StatefulSets of the same group are `Ready` (otherwise it will start or continue the rollout once this check is satisfied)
1. Pods are rolled out if and only if all StatefulSets in the same group have `OnDelete` update strategy (otherwise the operator will skip the group and log an error)
1. The maximum number of not-Ready pods in a StatefulSet doesn't exceed the value configured in the `rollout-max-unavailable` annotation (if not set, it defaults to `1`). Pods that the StatefulSet should have but that don't exist yet (for example because they couldn't be created) count as not-Ready. One exception applies: outdated pods stuck in an unrecoverable state (for example `CrashLoopBackOff` or `ImagePullBackOff` left behind by a previous failed update) are deleted even when this limit is reached, because deleting an already-unavailable pod doesn't reduce availability any further. This allows a subsequent StatefulSet update to replace them without a manual pod delete. Values:
   - `<= 0`: invalid (will default to `1` and log a warning)
   - `1`: pods are rolled out sequentially
   - `> 1`: pods are rolled out in parallel (honoring the configured number of max unavailable pods)

## How scaling up and down works

The operator can also optionally coordinate scaling up and down of `StatefulSets` that are part of the same `rollout-group` based on the `grafana.com/rollout-downscale-leader` annotation. When using this feature, the `grafana.com/min-time-between-zones-downscale` annotation must also be set on each `StatefulSet`. For migration, the same key is still accepted as a label (with a warning) and will be removed in a future release.

This can be useful for automating the tedious scaling of stateful services like Mimir ingesters. Making use of this feature requires adding a few annotations and labels to configure how it works.

If the `grafana.com/rollout-upscale-only-when-leader-ready` annotation is set to `true` on a follower `StatefulSet`, the operator will only scale up the follower once all replicas in the leader `StatefulSet` are `ready`. This ensures that the follower zone does not scale up until the leader zone is completely stable.

Example usage for a multi-AZ ingester group:

- For `ingester-zone-a`, add the following:
  - Labels:
    - `grafana.com/prepare-downscale=true` (to allow the service to be notified when it will be scaled down)
  - Annotations:
    - `grafana.com/min-time-between-zones-downscale=12h` (change the value here to an appropriate duration)
    - `grafana.com/prepare-downscale-http-path=ingester/prepare-shutdown` (to call a specific endpoint on the service)
    - `grafana.com/prepare-downscale-http-port=80` (to call a specific endpoint on the service)
- For `ingester-zone-b`, add the following:
  - Labels:
    - `grafana.com/prepare-downscale=true` (to allow the service to be notified when it will be scaled down)
  - Annotations:
    - `grafana.com/min-time-between-zones-downscale=12h` (change the value here to an appropriate duration)
    - `grafana.com/rollout-downscale-leader=ingester-zone-a` (zone `b` will follow zone `a`, after a delay)
    - `grafana.com/rollout-upscale-only-when-leader-ready=true` (zone `b` will only scale up once all replicas in zone `a` are ready)
    - `grafana.com/prepare-downscale-http-path=ingester/prepare-shutdown` (to call a specific endpoint on the service)
    - `grafana.com/prepare-downscale-http-port=80` (to call a specific endpoint on the service)
- For `ingester-zone-c`, add the following:
  - Labels:
    - `grafana.com/prepare-downscale=true` (to allow the service to be notified when it will be scaled down)
  - Annotations:
    - `grafana.com/min-time-between-zones-downscale=12h` (change the value here to an appropriate duration)
    - `grafana.com/rollout-downscale-leader=ingester-zone-b` (zone `c` will follow zone `b`, after a delay)
    - `grafana.com/rollout-upscale-only-when-leader-ready=true` (zone `c` will only scale up once all replicas in zone `b` are ready)
    - `grafana.com/prepare-downscale-http-path=ingester/prepare-shutdown` (to call a specific endpoint on the service)
    - `grafana.com/prepare-downscale-http-port=80` (to call a specific endpoint on the service)

## Scaling based on reference resource

Rollout-operator can use custom resource with `scale` and `status` subresources as a "source of truth" for number of replicas for target statefulset. "Source of truth" resource (or "reference resource") is configured using following annotations:

- `grafana.com/rollout-mirror-replicas-from-resource-name`
- `grafana.com/rollout-mirror-replicas-from-resource-kind`
- `grafana.com/rollout-mirror-replicas-from-resource-api-version`
- `grafana.com/rollout-mirror-replicas-from-resource-write-back`

These annotations must be set on StatefulSet that rollout-operator will scale (ie. target statefulset).
Number of replicas in target statefulset will follow replicas in reference resource (from `scale` subresource).
Reference resource's `status` subresource will be updated with current number of replicas in target statefulset,
unless explicitly disabled by setting `grafana.com/rollout-mirror-replicas-from-resource-write-back` annotation to `false`.

This is similar to using `grafana.com/rollout-downscale-leader`, but reference resource can be any kind of resource, not just statefulset. Furthermore `grafana.com/min-time-between-zones-downscale` is not respected when using scaling based on reference resource.

This can be used in combination with HorizontalPodAutoscaler, when it is undesireable to set number of replicas directly on target statefulset, because we want to add custom logic to the scaledown (see next point). In that case, HPA can update different "reference resource", and rollout-operator can "mirror" number of replicas from reference resource to target statefulset.

To support scaling based on reference resource, rollout-operator needs to be allowed to execute `get` and `patch` verbs on `status` and `scale` subresources of the custom resource. For example when using custom resource `replicatemplates` from API group `rollout-operator.grafana.com`, you can add following to the RBAC:

```yaml
- apiGroups:
    - rollout-operator.grafana.com
  resources:
    - replicatemplates/scale
    - replicatemplates/status
  verbs:
    - get
    - patch
```

Startup waits for ZPDB cache synchronization and any enabled ReplicaTemplate watch by default. To bootstrap before these CRDs or their RBAC permissions are installed, explicitly set `-kubernetes.allow-missing-crds=true`. Missing or forbidden custom resources are logged at info level while informers retry in the background. ZPDB enforcement is inactive until its observer is ready; verify observer readiness before relying on protection.

For ReplicaTemplates, enable `-replica-templates.watch-enabled=true` to reconcile desired replica changes without waiting for the five-minute informer resync. This requires the ReplicaTemplate CRD and `get`, `list`, and `watch` permissions on `replicatemplates` in the operator's namespace. Status-only updates do not trigger reconciliation. The Jsonnet option `rollout_operator_replica_template_access_enabled` enables the watch and grants these permissions.

## Delayed scaledown

When using "Scaling based on reference resource", rollout-operator can be configured to delay the actual scaledown, and ask individual pods to prepare for delayed-scaledown.

This is configured using `grafana.com/rollout-delayed-downscale` and `grafana.com/rollout-prepare-delayed-downscale-url` annotations on target statefulset. First annotation specificies minimum delay duration between call to "prepare-delayed-downscale-url" and actual scaledown, while the second annotation specifies the URL that is called on each pod. (URL is used as-is, but host is replaced with pod's fully qualified domain name.)

Rollout operator has special requirements on the configured endpoint:

- Endpoint must support `POST` and `DELETE` methods.
- On `POST` method, pod is supposed to prepare for delayed downscale. Endpoint must also return 200 if preparation succeeded, and JSON body in format: `{"timestamp": 123456789}`, where timestamp is Unix timestamp in seconds when the preparation has been done.
- Repeated calls with `POST` method should return the same timestamp, unless preparation was done again, and new waiting must start.
- On `DELETE` method, pod should cancel the preparation for delayed downscale. If there's nothing to do, pod should ignore such `DELETE` request.

Rollout-operator does NOT remember any state of "delayed scaledown" preparation. It relies on timestamps returned from the pod endpoints on `POST` method. When no delayed scaledown is taking place, rollout-operator still keeps calling `DELETE` method regularly, to make sure that there is all pods have cancelled any previous "preparation of delayed scaledown".

### Exclude replicas pending delayed downscale from `status.replicas`

During a delayed downscale, the target statefulset has more replicas than the reference resource.
These extra replicas are pending delayed downscale.
The reference resource does not include them anymore, but the target statefulset keeps them until the delay ends.

By default, rollout-operator includes these replicas in the `status.replicas` of the reference resource.
A HorizontalPodAutoscaler uses `status.replicas` as the current number of replicas for `AverageValue` metrics.
It divides the metric by this number to check its tolerance.
If the number is too high, the HorizontalPodAutoscaler can ignore a necessary scale up.

To exclude the replicas pending delayed downscale from `status.replicas`, set the `grafana.com/rollout-delayed-downscale-exclude-from-status-replicas` annotation to `true` on the target statefulset.
The annotation is off by default.
If `POST` requests fail on some pods, rollout-operator does not know if the delayed downscale started on these pods.
In this case, `status.replicas` includes each pod with a `POST` request that did not succeed.

How is this different from `grafana.com/prepare-downscale` label used by `/admission/prepare-downscale` webhook? That webhook calls the "prepare-downscale" endpoint called _just_ before the downscale is done, and pods are shutdown right after. On the other hand delayed downscale can take many hours. Delayed downscale and "prepare downscale" features can be used together.

## Manual replica override

The `grafana.com/rollout-force-replicas` annotation allows you to manually set the replica count for a specific StatefulSet, bypassing the operator's normal leader/follower and mirror-resource logic for that StatefulSet only. Other StatefulSets in the same rollout group continue to operate normally.

When set to a non-negative integer, the operator scales the StatefulSet to that exact number. The scaling behavior depends on the StatefulSet configuration:

- **With `grafana.com/rollout-downscale-leader` annotation (leader/follower mode)**: Scales immediately without delay.
- **With `grafana.com/rollout-mirror-replicas-from-resource-*` annotations (mirror-replicas mode)**: Respects the delayed downscale mechanism if configured.

Example:

```yaml
apiVersion: apps/v1
kind: StatefulSet
metadata:
  name: ingester-zone-a
  annotations:
    grafana.com/rollout-force-replicas: "0"
spec:
  # ...
```

To resume normal behavior, remove the annotation.

## Pausing rollouts

The `grafana.com/rollout-paused` annotation allows you to temporarily prevent the operator from deleting pods in a StatefulSet to roll out changes. While paused, the operator skips pod updates for that StatefulSet. If all its pods are Ready, other StatefulSets in the rollout group can continue rolling out. If it has any not-Ready or missing pods, it blocks pod updates in the other StatefulSets until it becomes Ready, even if all its existing pods are already on the target revision.

To pause rollouts for a StatefulSet, add the annotation with the value `true`:

```yaml
apiVersion: apps/v1
kind: StatefulSet
metadata:
  name: ingester-zone-a
  labels:
    rollout-group: ingester
  annotations:
    grafana.com/rollout-paused: "true"
spec:
  # ...
```

To resume normal rollout behavior, remove the annotation or set it to any value other than `true`.

## Operations

### HTTP endpoints

The operator runs an HTTP server listening on port `-server.port=8001` exposing the following endpoints.

#### `/ready`

Readiness probe endpoint.

#### `/metrics`

Prometheus metrics endpoint.

#### `/ui/status`

Read-only HTML status page for StatefulSet rollout groups managed by this operator.
It shows per-group and per-zone phase, replica readiness, revisions, updated pod counts,
pause state, and operator configuration for each StatefulSet. The page is served from
the same HTTP server as `/metrics` and `/ready` (port `-server.port`, default `8001`).

Access is expected via port-forward or a private network path. The endpoint is read-only:
mutation methods are rejected. Treat rollout names, images, and related status as
operationally sensitive. `/ui` redirects to `/ui/status`.

To preview the UI locally with demo data (no Kubernetes required):

```bash
make status-ui-preview
# open http://127.0.0.1:8080/ui
```

The preview seeds a fake client-go store with mock StatefulSets and Pods and
renders status through the same snapshot path as the live operator.

### HTTPS endpoints

#### `/admission/no-downscale`

Offers a `ValidatingAdmissionWebhook` that rejects the requests that decrease the number of replicas in objects labeled as `grafana.com/no-downscale: true`. See [Webhooks](#webhooks) section below.

#### `/pods/eviction`

Offers a `ValidatingAdmissionWebhook` which can apply a `ZoneAwarePodDisruptionBudget` to administer voluntary pod evictions. See [ZoneAwarePodDisruptionBudget](#zoneawarepoddisruptionbudget-zpdb) section below.

#### `/admission/zpdb-validation`

Offers a `ValidatingAdmissionWebhook` to validate `ZoneAwarePodDisruptionBudget` configuration files and will reject any misconfigured files.

### RBAC

When running the `rollout-operator` as a pod, it uses a Kubernetes Lease to ensure only one instance is active. It needs a Role with at least the following privileges:

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
rules:
  - apiGroups:
      - ""
    resources:
      - pods
    verbs:
      - list
      - get
      - watch
      - delete
      - patch
  - apiGroups:
      - apps
    resources:
      - statefulsets
    verbs:
      - list
      - get
      - watch
  - apiGroups:
      - apps
    resources:
      - statefulsets/status
    verbs:
      - update
  - apiGroups:
      - coordination.k8s.io
    resources:
      - leases
    verbs:
      - get
      - create
      - update
  - apiGroups:
      - rollout-operator.grafana.com
    resources:
      - zoneawarepoddisruptionbudgets
    verbs:
      - get
      - list
      - watch
```

(Please see [Webhooks](#webhooks) section below for extra roles required when using the HTTPS server for webhooks.)

## Webhooks

[Dynamic Admission Control](https://kubernetes.io/docs/reference/access-authn-authz/extensible-admission-controllers/) webhooks are offered on the HTTPS server of the rollout-operator.
You can enable HTTPS by setting the flag `-server-tls.enabled=true`.
The HTTPS server will listen on port `-server-tls.port=8443` and expose the following endpoints.

### `/admission/no-downscale`

This webhook offers a `ValidatingAdmissionWebhook` that rejects the requests that decrease the number of replicas in objects labeled as `grafana.com/no-downscale: true`.
An example webhook configuration would look like this:

```yaml
apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingWebhookConfiguration
metadata:
  labels:
    grafana.com/inject-rollout-operator-ca: "true"
    grafana.com/namespace: default
  name: no-downscale-default
webhooks:
  - name: no-downscale-default.grafana.com
    admissionReviewVersions: [v1]
    clientConfig:
      service:
        name: rollout-operator
        namespace: default
        path: /admission/no-downscale
        port: 443
    failurePolicy: Fail
    matchPolicy: Equivalent
    rules:
      - apiGroups: [apps]
        apiVersions: [v1]
        operations: [UPDATE]
        resources:
          - statefulsets
          - deployments
          - replicasets
          - statefulsets/scale
          - deployments/scale
          - replicasets/scale
        scope: Namespaced
    sideEffects: None
    timeoutSeconds: 10
```

This webhook configuration should point to a `Service` that points to the `rollout-operator`'s HTTPS server exposed on port `-server-tls.port=8443`.
For example:

```yaml
apiVersion: v1
kind: Service
metadata:
  name: rollout-operator
spec:
  selector:
    name: rollout-operator
  type: ClusterIP
  ports:
    - name: https
      port: 443
      protocol: TCP
      targetPort: 8443
```

#### No-downscale webhook details

##### Matching objects

Please note that the webhook will NOT receive the requests for `/scale` operations [if an `objectSelector` is provided](https://github.com/kubernetes/kubernetes/issues/113594).
For this reason the webhook will perform the check of the `grafana.com/no-downscale` label on the object itself on every received request.
When an object like `StatefulSet`, `DeploymentSet` or `ReplicaSet` is changed itself, the validation request will include the changed object and the webhook will be able to check the label on it.
When a `/scale` subresouce is changed (for example by running `kubectl scale ...`) the request will not contain the changed object, and `rollout-operator` will use the Kubernetes API to retrieve the parent object and check the label on it.

You will see in [TLS Certificates](#tls-certificates) section below that this label is also used to inject the CA bundle into the webhook configuration.

> _Note_: if you plan running validations on `DeploymentSet` or `ReplicaSet` objects, you need to make sure that the `rollout-operator` has the privileges to list and get those objects.

##### Matching namespaces

Since the `ValidatingAdmissionWebhook` is cluster-wide, it's a good idea to at least include a `namespaceSelector` in the webhook configuration to limit the scope of the webhook to a specific namespace.
If you want to restrict the webhook to a specific namespace, you can use the `namespaceSelector` in the webhook configuration and match on the `kubernetes.io/metadata.name` label, [which contains the namespace name](https://kubernetes.io/docs/reference/labels-annotations-taints/#kubernetes-io-metadata-name).

##### Handling errors

The webhook is conservative and allows changes whenever an error occurs:

- When parent object can't be retrieved from the API.
- When the validation request can't be decoded or includes an unsupported type.

##### Special cases

Changing the replicas number to `null` (or from `null`) is allowed.

### `/admission/prepare-downscale`

This webhook offers a `MutatingAdmissionWebhook` that calls a downscale preparation endpoint on the pods for requests that decrease the number of replicas in objects labeled as `grafana.com/prepare-downscale: true`.
An example webhook configuration would look like this:

```yaml
apiVersion: admissionregistration.k8s.io/v1
kind: MutatingWebhookConfiguration
metadata:
  labels:
    grafana.com/inject-rollout-operator-ca: "true"
    grafana.com/namespace: default
  name: prepare-downscale-default
webhooks:
  - admissionReviewVersions:
      - v1
    clientConfig:
      service:
        name: rollout-operator
        namespace: default
        path: /admission/prepare-downscale
        port: 443
    failurePolicy: Fail
    matchPolicy: Equivalent
    name: prepare-downscale-default.grafana.com
    rules:
      - apiGroups:
          - apps
        apiVersions:
          - v1
        operations:
          - UPDATE
        resources:
          - statefulsets
          - statefulsets/scale
        scope: Namespaced
    sideEffects: NoneOnDryRun
    timeoutSeconds: 10
```

This webhook configuration should point to a `Service` that points to the `rollout-operator`'s HTTPS server exposed on port `-server-tls.port=8443`.
For example:

```yaml
apiVersion: v1
kind: Service
metadata:
  name: rollout-operator
spec:
  selector:
    name: rollout-operator
  type: ClusterIP
  ports:
    - name: https
      port: 443
      protocol: TCP
      targetPort: 8443
```

Note that the `Service` created for the `/admission/no-downscale` can be reused if already present.

#### Prepare-downscale webhook details

Upscaling requests or requests that don't change the number of replicas are approved.
For downscaling requests the following labels have to be present on the object:

- `grafana.com/prepare-downscale`

The following annotations also have to be present:

- `grafana.com/prepare-downscale-http-path`
- `grafana.com/prepare-downscale-http-port`

If the `grafana.com/last-downscale` annotation is present on any of the stateful sets in the same rollout group it's value will be checked against the current time. If the difference is less than the `grafana.com/min-time-between-zones-downscale` annotation (if present; the same key is still accepted as a label for migration) then the request is rejected. Otherwise the request is approved. This mechanism can be used to maintain a time between downscales of the stateful sets in a rollout group.

The endpoint created from `grafana.com/prepare-downscale-http-path` and `grafana.com/prepare-downscale-http-port` will be called for each of the pods that have to be downscaled. If any of these requests fail the downscaling request is rejected.

The `grafana.com/last-downscale` annotation is added to the stateful set mentioned in the validation request.

### TLS Certificates

Note that both the `ValidatingAdmissionWebhook` and the `MutatingAdmissionWebhook` require a TLS connection, so the HTTPS server should either use a certificate signed by a well-known CA or a self-signed certificate.
You can either [issue a Certificate Signing Request](https://kubernetes.io/docs/reference/access-authn-authz/certificate-signing-requests/) or use an existing approach for issuing self-signed certificates, like [cert-manager](https://cert-manager.io/docs/configuration/selfsigned/).
You can set the options `-server-tls.cert-file` and `-server-tls.key-file` to point to the certificate and key files respectively.

For convenience, `rollout-operator` offers a self-signed certificates generator that is enabled by default.
This generator will generate a self-signed certificate and store it in a secret specified by the flag `-server-tls.self-signed-cert.secret-name`.
The certificate is stored in a secret in order to reuse it across restarts of the `rollout-operator`.

`rollout-operator` will list all the `ValidatingWebhookConfiguration` or `MutatingWebhookConfiguration` objects in the cluster that are labeled with `grafana.com/inject-rollout-operator-ca: true` and `grafana.com/namespace: <value of -kubernetes-namespace>` and will inject the CA certificate in the `caBundle` field of the webhook configuration.
This mechanism can be disabled by setting `-webhooks.update-ca-bundle=false`.

This signing and injecting is performed at service startup once, so you would need to restart `rollout-operator` if you want to inject the CA certificate in a new `ValidatingWebhookConfiguration` object.

In order to perform the self-signed certificate generation, `rollout-operator` needs a `Role` that would allow it to list and update the secrets, as well as a `ClusterRole` that would allow listing and patching the `ValidationWebhookConfigurations` or `MutatingWebhookConfigurations`. An example of those could be:

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: rollout-operator-webhook-role
  namespace: default
rules:
  - apiGroups: [""]
    resources: [secrets]
    verbs: [create]
  - apiGroups: [""]
    resources: [secrets]
    resourceNames: [rollout-operator-self-signed-certificate]
    verbs: [update, get]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: rollout-operator-webhook-rolebinding
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: Role
  name: rollout-operator-webhook-role
subjects:
  - kind: ServiceAccount
    name: rollout-operator
    namespace: default
```

And:

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: rollout-operator-webhook-default-clusterrole
rules:
  - apiGroups: [admissionregistration.k8s.io]
    resources: [validatingwebhookconfigurations]
    verbs: [list, patch, watch]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: rollout-operator-webhook-default-clusterrolebinding
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: rollout-operator-webhook-default-clusterrole
subjects:
  - kind: ServiceAccount
    name: rollout-operator
    namespace: default
```

#### Certificate expiration

Whenever the certificate expires, the `rollout-operator` will detect it and will restart, which will trigger the self-signed certificate generation again if it's configured.
The default expiration for the self-signed certificate is 1 year and it can be changed by setting the flag `-server-tls.self-signed-cert.expiration`.

# ZoneAwarePodDisruptionBudget (ZPDB)

A custom `PodDisruptionBudget` is available for use with the `rollout-operator`.

This is for use with `StatefulSets` which span multiple logical zones and allows for the budget to be evaluated against the pods in other zones.

Unlike a regular `PodDisruptionBudget` which evaluates across all pods, the `ZoneAwarePodDisruptionBudget` evaluates against unavailable pod counts within a zone, and only allows an eviction if no other zone is disrupted.

This allows an operator to perform maintenance on a single zone whilst ensuring sufficient pod availability in other zones.

Consider the following topology where the `ZPDB` has `maxUnavailable` set to 1:

- StatefulSet `ingester-zone-a` manages pods `ingester-zone-a-0` and `ingester-zone-a-1`
- StatefulSet `ingester-zone-b` manages pods `ingester-zone-b-0` and `ingester-zone-b-1`
- StatefulSet `ingester-zone-c` manages pods `ingester-zone-c-0` and `ingester-zone-c-1`

When a pod eviction request is received, the availability of the pods in the other zones are considered, as well as the availability in the zone of the pod being evicted.

If `ingester-zone-a-0` is to be evicted, it will be allowed if there are no disruptions in either zone `b` or zone `c`.

If `ingester-zone-a-1` has failed and `ingester-zone-a-0` is to be evicted, this will not be allowed since `maxUnavailable` of 1 is only allowed within this zone.

If `maxUnavailable` is 2, `ingester-zone-a-0` eviction would be granted since zone `a` can have 2 unavailable nodes, and there are no disruptions in zone `b` or zone `c`.

If `ingester-zone-a-0` is to be evicted, and `ingester-zone-b-0` has failed, the eviction request will be denied regardless of the value of `maxUnavailable` because another zone is already disrupted.

_A pod eviction is only allowed if the number of unavailable pods is within the maximum unavailability threshold for the zone and no other zone has a disruption._

## Partition awareness

The `ZPDB` can be configured for partition awareness. This is intended for workloads like Mimir's ingesters running with ingest storage, where we can tolerate some unavailability in different zones, provided each partition has sufficient availability.

In this configuration, the `ZPDB` determines the partition for a pod being evicted, and considers this eviction against the unavailable counts for ALL pods which serve this partition.

_A pod eviction is only allowed if the number of unavailable pods serving a specific partition is less than the `maxUnavailable` value._

Using the same topology as the previous section where the `ZPDB` has `maxUnavailable=1`;

If `ingester-zone-b-0` has failed and `ingester-zone-a-1` is to be evicted, it will be allowed as there are no disruptions in either zone `b` or zone `c` for partition `1`.

If `ingester-zone-b-0` has failed and `ingester-zone-a-0` is to be evicted, it will be denied as the partition `0` in zone `b` is disrupted.

_Note that there is a key assumption that there is only one pod per partition per zone assigned to each partition. We do not expect there to be multiple pods within a zone serving the same partition._

## Operations

### Setup

The `ZoneAwarePodDisruptionBudget` is provided as a custom resource.

A pod eviction webhook is registered for approving voluntary pod eviction requests, and a validating webhook is registered for validating `ZPDB` objects.

After a budget denies a voluntary eviction, retries for the same Pod can be denied from the operator's Pod and StatefulSet cache, without Kubernetes API requests. A retry is allowed only after live reads confirm the budget, which happens as soon as the cache no longer shows the budget exceeded, and at least once every 30 seconds per Pod in case the cache lags behind the API. Dry runs and operator-initiated rollouts always use live reads. Pods outside any `ZPDB` are allowed based on the cache, since the budget doesn't apply to them. Set `-zpdb.cached-denial-live-check-interval` to change the 30 seconds, or to `0` to use live reads for every request.

The following is required to enable the `ZoneAwarePodDisruptionBudget`;

- a custom resource definition for the `ZoneAwarePodDisruptionBudget` kind - a sample is provided in [development](./development/zone-aware-pod-disruption-budget-custom-resource-definition.yaml)
- a `ValidatingWebhookConfiguration` for registering the `rollout-operator` for pod evictions - a sample is provided in [development](./development/eviction-webhook.yaml)
- a `ZoneAwarePodDisruptionBudget` kind for each set of `StatefulSets` - see below

Example `ZoneAwarePodDisruptionBudget`;

```yaml
apiVersion: rollout-operator.grafana.com/v1
kind: ZoneAwarePodDisruptionBudget
metadata:
  name: ingester-rollout
  namespace: namespace
  labels:
    name: ingester-rollout
spec:
  maxUnavailable: 1
  selector:
    matchLabels:
      rollout-group: ingester
  # podNamePartitionRegex: "[a-z\\-]+-zone-[a-z]-([0-9]+)"
  # podNameRegexGroup: 1
  # crossZoneEvictionDelay: "20m"
```

### Configuration options

The exact resource attributes should be referenced via the provided custom resource definition file (see above).

Functionality includes the ability to;

- set a fixed max unavailable pod threshold
- set the unavailable pod threshold as a percentage. This can only be used in classic zones and can not be used with partition awareness. The percentage is calculated against the StatefulSet's `spec.Replica` count.
- set the selector to match the applicable Pods and StatefulSets
- set the regular expression to determine a partition name from a pod name (if using partition awareness)
- set a cross-zone eviction delay to enforce a minimum time before a pod in another zone for the same partition can be evicted (requires partition awareness). The value must be a valid Go duration string (e.g. `20m`, `1h`).

Note - `maxUnavailable` can be set to 0. In this case no voluntary evictions in any zone will be allowed.

Note - a validating webhook configuration is provided in [development](./development/zone-aware-pod-disruption-budget-validating-webhook.yaml) which allows the `rollout-operator` to verify a `ZoneAwarePodDisruptionBudget` configuration being created or updated. This will ensure that no invalid configuration can be applied.

Note - the `podNameRegexGroup` allows for the capture group index to be set. This is required if the partition regex has more than one set of groupings `(...)` in the expression. 1-based indexing is used, such that 1 will match the first parenthesized capture group.

## Development

### Running Integration Tests

Integration tests require Docker and kind (Kubernetes in Docker).

To run all integration tests:

```bash
make build-image
make integration
```

To run a specific integration test (in this example `TestNoDownscale_UpdatingScaleSubresource`):

```bash
make build-test-images
go test -v -tags requires_docker -timeout 30m ./integration -run TestNoDownscale_UpdatingScaleSubresource
```

## Leader election

Leader election is disabled by default. Enable it with `-leader-election.enabled=true`, or set `rollout_operator_leader_election_enabled: true` in Jsonnet. With election disabled, run one operator per namespace; no Lease or pod patch permissions are required, and the webhook Service uses only its application labels.

When enabled, operators in the same namespace share the Lease configured by `-leader-election.lease-name` (default `rollout-operator`). Only the leader runs controllers and admission webhooks. Healthy standbys report Ready, so separate single-replica Deployments in different availability zones can both become available.

The webhook Service must select `rollout-operator.grafana.com/leader: "true"` in addition to its application labels. The operator sets this pod label after leader initialization and clears it on startup and graceful shutdown. Grant `get`, `create`, and `update` on `leases` in `coordination.k8s.io`, and `patch` on `pods`, and provide the pod name through the `POD_NAME` downward API environment variable or `-kubernetes.pod-name`. The hostname is used when neither is provided. Jsonnet configures these requirements when election is enabled. The development manifests explicitly enable election.

Both Deployments must use the same namespace, Lease name, and Service application labels. Leadership loss exits the process; a replacement waits for Lease expiration before taking over.

Depending on the failure scenario, the new leader may take time to start serving webhooks. During this window, `failurePolicy: Fail` ensures eviction and scale requests matching the configured webhooks are denied. See the [leader election runbook](docs/runbooks.md#leader-election-and-webhook-failover) for failover troubleshooting and kube-state-metrics Lease monitoring examples.

## Rollout health checks

A `RolloutHealthCheck` is a namespaced policy. It defines PromQL checks that a workload must pass before the next rollout step starts.

The operator contains the API, its validation, and a reusable engine that evaluates the checks. The StatefulSet controller and the phased Deployment controller can use the engine to gate zone progression.

### Install the API

1. Use Kubernetes 1.32 or later. The label-key rule uses the CEL format library, which needs Kubernetes 1.32.
2. Set `_config.rollout_health_check_enabled: true` in the Jsonnet library. The library then installs the CRD.
3. Install the CRD before you enable the operator. Use the CRD from the same operator version.

This option also sets `-health-check.enabled=true` on the operator. It grants namespace-scoped permissions to get, list, and watch policies, and to create and patch events. If the flag is false, StatefulSet rollouts do not change. The default is false.

### Bind a workload

Set the `grafana.com/rollout-health-check` annotation on the workload to the name of the policy. The policy must be in the same namespace as the workload. The `selector` of the policy must match the labels of the workload.

### Policy fields

See [the example policy](development/rollout-health-check-example.yaml).

| Field | Required | Default | Description |
| --- | --- | --- | --- |
| `selector.matchLabels` | Yes | | 1 to 128 labels. A workload must have all of these labels to use the policy. |
| `prometheusURL` | Yes | | The base URL of the Prometheus HTTP API. Use `http` or `https` with a host. Do not put user credentials in the URL. The limit is 8 KiB. |
| `checks` | Yes | | 1 to 64 checks. |
| `checks[].name` | Yes | | A name that is unique in the policy. The limit is 256 characters. The operator removes leading and trailing spaces. |
| `checks[].query` | Yes | | PromQL that returns one scalar. The limit is 16 KiB. |
| `checks[].successQuery` | Yes | | PromQL that returns scalar `1` for pass or `0` for fail. The limit is 16 KiB. |
| `checks[].currentRange` | No | `5m` | The query range for the candidate pods. |
| `checks[].baselineRange` | No | `10m` | The query range for the stable pods at the baseline time. |
| `checks[].interval` | No | `30s` | The minimum time between two evaluations of the check. |
| `checks[].requiredSuccesses` | No | `1` | The number of consecutive pass results that the rollout needs to continue. |
| `checks[].timeout` | No | `10s` | The maximum time for one evaluation. This time includes all three queries. |
| `checks[].onError` | No | `{action: Pause}` | The action for a query that fails or times out. |
| `checks[].onNoData` | No | `{action: Pause}` | The action for a query that returns no data. |
| `checks[].disabled` | No | `false` | If `true`, the gate does not evaluate the check. |

Write `interval` and `timeout` as Go durations that are more than zero, for example `1.5s`. Write `currentRange` and `baselineRange` in whole `ms`, `s`, `m`, or `h` units, for example `90s` or `1h30m`. PromQL accepts these units. The limit for each range is 64 characters. All counts must be 1 or more.

### Query placeholders

Each `query` must contain these placeholders:

- `${targetMatchers}`: the namespace and pod label matchers for the pods under evaluation.
- `${range}`: the value of `currentRange` or `baselineRange`.

Each `successQuery` must contain these placeholders:

- `${current}`: the result of `query` for the candidate pods.
- `${baseline}`: the result of `query` for the stable pods at the baseline time.

The API server rejects all other `${...}` placeholders. Admission does not run PromQL and does not connect to Prometheus.

### Results and actions

Each evaluation of a check gives one of four results: pass, fail, error, or no data.

- A fail result always pauses the rollout. No setting lets a rollout continue after a fail result.
- The rollout continues after `requiredSuccesses` consecutive pass results. Each other result sets this count to zero.
- A canceled evaluation gives no result.
- The gate continues to evaluate a paused rollout. If the workload becomes healthy again, the rollout continues after the necessary pass results.

`onError` and `onNoData` set the action for error results and no-data results. The default action is `Pause`.

- `{action: Proceed, after: 3}` lets the rollout continue at the third consecutive result of that kind. The gate also emits a warning.
- If you omit `after`, its value is `1`. You can set `after` only with `Proceed`.
- Error results and no-data results have separate counts.
- A `Proceed` action does not count as a pass result.
- A missing, invalid, or mismatched policy binding always pauses the rollout. `onError` and `onNoData` do not change this behavior.

The separate counts for pass results and error results follow [Argo Rollouts analysis](https://argoproj.github.io/argo-rollouts/features/analysis/). An Argo AnalysisRun stops at its final result. This gate continues to retry a paused rollout. The `Proceed` action for errors and no data is specific to this operator.

### Validation

The API server validates each CREATE request and each UPDATE request in all namespaces. It uses the CRD schema and its CEL rules.

The CEL rules validate durations, placeholders, label keys, URLs, and unique check names. The size limits in the field table keep the cost of the CEL rules in the Kubernetes budget.

The Go function `healthcheck.Parse` decodes a policy that the API server admitted. It applies the defaults and builds the label selector and the durations. It also rejects values that make the engine unsafe:

- Durations that are zero or less.
- Ranges that are not a whole number of milliseconds.
- Counts that are less than 1.
- Unknown actions, and `after` with `Pause`.

These rules stop a policy that an older CRD admitted. If `Parse` returns an error, it returns no configuration. A rollout that uses this policy then pauses.

### Go API

The `healthcheck` package defines these types:

- `Config` and `Check`: the parsed policy.
- `EvaluateRequest`, `EvaluateResponse`, and `CheckEvaluation`: the input and the raw results of an evaluator.
- `Request` and `Decision`: the input and the result of a gate. These types do not depend on the workload kind.

A controller supplies the candidate pods, the stable pods, and the baseline time in each `Request`. It also supplies the identity of the workload. A bound policy needs all of these identity fields:

| Field | Value |
| --- | --- |
| `Namespace`, `TargetKind`, `TargetName` | The namespace, kind, and name of the workload. |
| `WorkloadUID` | The `metadata.uid` of the workload, not of its pods. A recreated workload gets a new UID, so it does not get the state of the old workload. |
| `RolloutRevision` | The desired version. It changes for each new rollout, including a restart and a rollback. |
| `RolloutStep` | An opaque identifier for one transition in the revision. It changes when the candidate pods, the stable pods, or the baseline time change. It stays the same for retries. |

Do not use the rollout group or pod names in place of these fields.

A controller sets `ComparisonProblem` when it cannot supply valid comparison inputs. A controller sets `ComparisonException` only for a transition that it can prove:

- `FirstZone`: the first zone of a rollout.
- `InitialDeployment`: the first deployment of a workload.
- `UnchangedRecovery`: a recovery that did not change the pods.

These transitions need a valid binding, but they do not need a historical comparison.

The gate ignores `ComparisonProblem` only in two cases: no policy is bound, or the policy disables all of its checks.

### Health-check engine

The `healthcheck` package contains a reusable engine. A workload controller calls `Gate.Evaluate` for each rollout step. The engine has three parts: the observer, the evaluator, and the gate.

#### Observer

`healthcheck.Observer` watches the `RolloutHealthCheck` policies in one namespace.

- `Start(ctx)` waits until the initial event handlers synchronize. You can cancel the context to stop the wait.
- `Stop()` is safe to call more than one time.
- `Ready()` reports the readiness of the observer. A watch error sets the readiness to false.
- `Lookup(name)` returns the parsed policy. It reports a missing policy separately from an observer that is not ready. Do not change the configuration that `Lookup` returns.

If an update makes a policy invalid, the observer keeps the error. It does not keep the old configuration. A bound workload then pauses until you correct or delete the policy.

The observer identifies each policy by its Kubernetes UID. A late delete event for an old policy cannot remove a newer policy with the same name from the cache.

The informer sends each policy again every 5 minutes. The observer does not count this resync as an update, and it logs the resync only at debug level.

#### Evaluator

`healthcheck.Evaluator` runs three queries for each check:

1. It runs `query` for the candidate pods at the evaluation time.
2. It runs `query` for the stable pods at the baseline time.
3. It runs `successQuery` with the two results.

All three queries share the `timeout` of the check. The evaluator also sends the remaining time to Prometheus as the query timeout. Thus Prometheus stops a query after the client stops waiting for it.

`${targetMatchers}` contains only namespace and pod matchers. Thus a query can use application metrics and kube-state-metrics series.

The evaluator maps query results to check results as follows:

| Query result | Check result |
| --- | --- |
| An empty result, or NaN | No data |
| A nonempty vector, an infinite value, or a warning | Error |
| A success result that is not scalar `0` or `1` | Error |

#### Gate

`healthcheck.Gate` applies the result actions across calls. It keeps one record for each request identity. The record contains these items:

- The fingerprint of the policy.
- The progress of each check.
- The reporting status.
- A mutex for evaluations.

The gate operates as follows:

- Each check has its own deadline, which comes from its `interval`. One check cannot make a different check run early.
- `Decision.RequeueAfter` gives the earliest deadline of all checks. The gate does not sleep between retries.
- A change to the policy sets the progress of the record to zero.
- The gate validates an explicit binding before it decides whether it needs metrics.
- Each result updates the same reporting state. Each query validates its policy snapshot again.

The gate serializes concurrent calls for one identity. Calls for different identities can query Prometheus at the same time. The gate never holds its registry mutex during a network call.

The health-check binding is optional. If a workload has no binding, the gate returns a proceed decision and runs no queries. A workload with an explicit binding pauses in these conditions:

- The policy does not exist.
- The policy is not valid.
- The policy has no checks.
- The policy is in a different namespace.
- The policy selector does not match the workload labels.

A paused workload continues automatically after you correct the policy, the binding, or the workload labels. To stop health checks for a workload, remove its binding. A broken binding sets all pass counts to zero, so the workload must pass the policy again.

The gate also pauses in these conditions. The `onError` and `onNoData` actions cannot change these pauses:

- The controller reports a comparison problem.
- The request has no candidate pods, no stable pods, or no baseline time.
- The request does not identify the workload, the revision, and the rollout step.
- The observer is not ready.

These pauses can continue for a long time. The gate retries them after 10 seconds. It logs a pause and sends an event when the reason of the pause changes. It does not log or send the same reason again at each retry.

While the observer is not ready, the gate keeps the consecutive results of each check. After the observer is ready again, the gate queries each check again before it uses a result. Thus a short watch error does not remove the progress of a rollout.

Call `Gate.Forget` when a rollout completes or when you delete a workload. `Forget` releases the state of that identity. It resets the record under the evaluation mutex. The gate removes an empty record after the last holder and the last waiting caller leave. Thus cleanup cannot create two locks for one identity.

The gate keeps its state in memory. After a restart, each check must collect its consecutive results again.

#### Events and metrics

To enable events and metrics, give the engine an event recorder and a Prometheus registerer. The engine exports these metrics:

| Metric | Description |
| --- | --- |
| `rollout_operator_health_check_observer_ready` | 1 when the observer is ready. |
| `rollout_operator_health_check_configurations_observed_total` | The policy events that the observer received, by outcome. A resync is not an event. |
| `rollout_operator_health_check_evaluations_total` | The check evaluations, by result. |
| `rollout_operator_health_check_query_duration_seconds` | The duration of each Prometheus query. |
| `rollout_operator_health_check_blocked` | 1 when a health check blocks a rollout group. |
| `rollout_operator_health_check_misconfigured` | 1 when a rollout group has a misconfigured binding. |
| `rollout_operator_health_check_misconfigured_total` | The misconfigured bindings that the gate found, by rollout group. |

A group gauge stays at 1 while one or more tracked workloads in the group have that condition. After you forget all workloads in a deleted group, call `Metrics.DeleteGroup` to remove its series.

The engine logs the result of each evaluation at info or warning level. It logs each passed check and the start of each evaluation at debug level.

If `-health-check.enabled=true`, the operator starts the observer. It gives the gate to the StatefulSet controller and to the phased Deployment controller. A phased Deployment without a binding uses predecessor readiness only.

### StatefulSet zone progression

Health gating applies to StatefulSets that use the `OnDelete` update strategy in a rollout group. Each zone is one StatefulSet. For zones A, B, and C, the controller operates as follows:

1. Zone A is the first zone. The controller validates its binding. It does not query historical metrics for the first zone.
2. Before zone B starts, the policy of B compares the current measurements of A with the measurements of A before its update.
3. Before zone C starts, the policy of C compares B with the history of B.
4. The last zone has no successor, so no gate follows it.

The comparison never combines earlier zones. Thus a healthy zone A cannot hide a regression in zone B.

To gate a transition, bind the successor. A StatefulSet without a binding keeps its usual rollout behavior.

#### Authorization

The controller stores the authorization of each zone before it deletes pods. After a restart, an approved zone can complete without another gate. An incidental pod replacement does not authorize a blocked zone. The usual readiness, manual-pause, and disruption-budget rules still apply.

#### Baseline records

Each participating StatefulSet has one `grafana.com/rollout-health-check-baseline` annotation. Only the controller writes it. There is no record for the full rollout group.

A waiting record contains the workload UID, the desired version, and the predecessor. A waiting record does not authorize the zone. The predecessor reference has a safety function. If the history of the predecessor is lost, the next comparison cannot silently move to an earlier healthy zone.

The controller writes the started record after the disruption checks, immediately before it tries to delete the first pod. The started record contains these values:

- The timestamp of the zone before the update.
- The starting ordinal and the replica count.
- The excluded ordinals.
- The binding and the selection labels.

The started record also authorizes the zone to complete. The historical population excludes missing pods. It also excludes incidental replacements that already have the desired revision. The controller rejects a copied record after a recreation or after a change of the desired version.

#### Write order and failures

The controller writes in this sequence:

1. It writes the predecessor reference to each waiting successor.
2. It writes the started record of the zone.
3. It deletes pods.

If a write fails, the controller does not delete pods. A retry can only hold the successors until the predecessor has its history. If a pod deletion fails, the controller keeps the same timestamp across retries and restarts.

If the history of the predecessor is missing, progression pauses. The controller does not use a different zone. These writes are not one atomic transaction across Kubernetes objects. When a rollout completes, or when the full group opts out, the controller removes the zone records.

#### Pod populations

Pod names pair the current population with the historical population. A replacement pod has a different UID but the same name. Historical queries use these names at the recorded timestamp of the zone. The current pod UIDs identify the cached evaluation state. The controller does not store historical UIDs.

If Prometheus has no historical samples for these pods, the `onNoData` action of the policy applies. The controller never uses a different zone or a newer timestamp.

A change of the replica count keeps the existing records. It does not create history for the changed population. If the current pod names are different from the recorded pod names, the bound successor pauses. The controller logs a warning and retries. It does not compare populations that do not match. This rule applies to these pods:

- Added pods.
- Removed pods.
- Replacements on the new revision that existed before the capture.

If you restore the recorded population, evaluation starts again. A missing legacy baseline also pauses the successor. A timestamp of the rollout group cannot supply the history of one zone.

#### Versions and cleanup

Workload UIDs and desired pod versions keep the records separate across recreations, updates, and rollbacks. A zone does not become a predecessor only because its pods already have the desired revision.

If the desired versions arrive one at a time, the controller keeps the records of participants with no version change. When a rollout completes, the controller removes its records and its cached gate state. The next rollout captures new baselines.

#### Retries and binding errors

- A failed check pauses zone progression. The controller reconciles again at the next deadline of the policy. This deadline can be shorter than `-reconcile.interval`.
- The observer starts asynchronously. While its cache is not available, bound transitions pause and unbound workloads continue.
- An explicit binding to a missing, invalid, or mismatched policy pauses the transition. The controller emits misconfiguration events and metrics. It retries every 10 seconds until you correct the problem.
- If you remove the annotation, the transition continues without health checks.
- The next evaluation uses a corrected policy or binding.

#### Fresh reads before approval

Before the controller authorizes progress, it reads the relevant workload and pod data from the API again. It skips these reads when the decision is a pause.

The controller discards the result and schedules a retry if one of these items changed:

- A binding.
- A manual pause.
- A desired version.
- The group membership.
- The identity or readiness of a pod.

These reads and the approval patch are not one atomic transaction. A different object can change between its read and a later pod deletion. This feature does not add an observation delay after pods become ready.

## Phased Deployment rollouts

A phased rollout updates zone Deployments in a fixed sequence, for example zone A, then zone B, then zone C. Each zone is a separate Deployment. A zone does not need its own canary Deployment.

### Enable phased rollouts

1. Set `_config.rollout_phased_deployments_enabled: true` in the Jsonnet library. This option needs `rollout_operator_webhooks_enabled: true`, because the webhook uses TLS.
2. Install and verify the operator and the webhook.
3. Opt in the workloads. The controller cannot reverse a rollout that started without admission protection.

The option installs these items:

- Namespace-scoped permissions to get, list, watch, and patch Deployments.
- Namespace-scoped permissions to get and list ReplicaSets.
- Permissions to create and patch events.
- A mutating webhook with `failurePolicy: Fail`.
- The operator flag `-phased-deployments.enabled=true`.

By default, the feature is off. It does not need `RolloutHealthCheck` resources or Prometheus. Without a health binding, the controller uses predecessor readiness only. See [Deployment health checks](#deployment-health-checks).

The webhook lets only the authenticated service account of the operator complete a waiting gate. `-phased-deployments.controller-service-account` sets this account. The default is `rollout-operator` in the watched namespace. If you use custom manifests, set the flag to the name of your account. Restrict access to this account and its credentials.

### Configure the zones

Each participating Deployment must have these items:

- The label `grafana.com/rollout-phased: "true"`.
- The annotation `grafana.com/rollout-revision`. All zones must have the same value for one rollout attempt.

| Deployment | `grafana.com/rollout-depends-on` | Behavior |
| --- | --- | --- |
| `zone-a` | Absent | Starts normally. With a health binding, it first waits for the baseline capture. |
| `zone-b` | `zone-a` | Stays paused until its predecessor qualifies. |
| `zone-c` | `zone-b` | Stays paused until its predecessor qualifies. |

These rules apply to `grafana.com/rollout-depends-on`:

- It names exactly one predecessor Deployment in the same namespace. The first zone does not have this annotation.
- Admission ignores leading and trailing spaces.
- Admission rejects a comma-separated list. It also rejects a dependency of a Deployment on itself.
- The controller follows the linear chain. It rejects missing predecessors, predecessors that do not participate, cycles, and forks.

Admission validates only the local contract and makes no API calls. Thus you can create the objects in any sequence. The controller validates the full chain before it promotes a zone.

### Shared revision

Set a new shared revision for each rollout attempt, including a rollback and a restart. The shared revision is an explicit release identifier. It is not the local ReplicaSet hash of a Deployment, because the pod templates of the zones can be different.

- Admission rejects a pod-template change on an opted-in Deployment if the shared revision does not change.
- A change to the replica count alone does not reset a completed gate.
- A change to the dependencies needs a new gate, also when the revision does not change.

### Predecessor readiness

The readiness helpers consider a predecessor ready only when all of these conditions are true:

- The predecessor has the intended shared revision.
- Its status shows the current generation.
- All desired replicas use the updated pod template, and they are Ready and Available.
- It has no old replicas, no surplus replicas, and no reported terminating replicas.
- It is not paused.

These helpers do not query Prometheus. They do not replace the validation of the chain that the controller does before a promotion.

### Admission and pause ownership

`NewPhasedDeploymentWebhook` creates an admission handler for CREATE requests and UPDATE requests on `apps/v1` Deployments. It does not handle the status and scale subresources.

- The handler sets `spec.paused: true` on dependent zones and on health-bound first zones.
- It sets the pause again while the gate waits. It also does this when a declarative client tries to remove the operator annotations.
- It keeps unrelated annotations.
- A dry-run request gets the same patch, without writes or other side effects.

The operator owns these annotations:

- `grafana.com/rollout-dependency-gate`: a fingerprint of the shared revision, the pod template, and the normalized predecessor.
- `grafana.com/rollout-dependency-phase`: `waiting` or `complete`.
- `grafana.com/rollout-had-paused`: records if the operator must keep a manual pause when it releases its gate.
- `grafana.com/rollout-deployment-health-baseline`: the historical pod names and UIDs of the zone, the baseline timestamp, the workload UID, and the rollout identity.
- `grafana.com/rollout-deployment-health-initial`: a trusted creation marker for the first rollout. A caller cannot add it to an existing object.

#### Completion

The operator supplies the authenticated service-account username of the controller to the handler. Outside an active bypass, only that identity can change a stored `waiting` gate to `complete`. The completion must match the current gate. The controller updates the completion and `spec.paused` together, with a resourceVersion precondition.

An ordinary manifest update cannot forge a completion. A CREATE request and an initial opt-in cannot get a completion from the caller or from an older object.

#### Manual pause

The operator keeps a manual `spec.paused: true` that existed before the gate. It keeps the manual pause across revision changes, promotion, bypass, and removal of the dependency or the opt-in.

While the operator holds `spec.paused: true`, a new write of the same value does not record a new manual pause. The operator keeps the manual-pause state from before the gate.

To leave the ordering, remove the opt-in label or the dependency. The operator then releases only the pause that it set. A health-bound first zone still needs a baseline capture.

A routine write of `spec.paused: false` does not remove a saved manual pause. To resume on purpose, set `grafana.com/rollout-resume-gate` to the exact current value of `grafana.com/rollout-dependency-gate`. Admission then records that the manual pause is no longer necessary. It keeps the gate pause until the readiness and health requirements pass.

Admission keeps the resume request while the gate waits, to support webhook reinvocation. It removes the request on completion. A stale gate value cannot resume a different rollout.

### Bypass

`grafana.com/rollout-bypass-until` is an optional RFC3339 timestamp.

- A valid future time releases the pause that the operator owns. A manual pause stays. The operator records `complete` for the current rollout identity.
- While the bypass is active, it can authorize new rollout identities.
- After the bypass expires, it cannot approve new identities. It does not revoke an existing approval, and it does not pause that rollout again.
- If you remove the bypass annotation, the approved identity stays approved.
- After the bypass expires, a new revision or a changed predecessor gets normal gating.
- Admission rejects an invalid timestamp.

Approval comes from the stored state. A completion from the caller cannot use an expired bypass to skip the gate. This rule applies to CREATE requests, to recreations, and to unapproved updates. The controller uses the same rules for bypass.

### Controller lifecycle and observability

The controller runs only in the active operator, together with the StatefulSet controller. A Deployment watch starts each reconciliation. Periodic retries handle failures and bypass expiry.

Before a promotion, the controller does these steps:

1. It reads a new snapshot of the namespace.
2. It validates the linear chain.
3. It checks the shared revision, the readiness, and the bound health checks of the immediate predecessor.
4. It patches the completion and the pause together. The patch has the UID and the resourceVersion of the target as preconditions.

A concurrent change to the target causes a retry. Reads and writes across different Deployments are not one atomic Kubernetes transaction. The readiness of a predecessor can change after the controller reads it.

After completion, the same rollout identity can finish, also if its predecessor becomes unhealthy later. The controller gates each new identity again. Manual pauses stay.

A missing predecessor or an invalid chain blocks promotion. Promotion continues automatically after you correct the problem. A predecessor that Kubernetes is deleting is never ready.

#### Events and metrics

The controller emits a `RolloutPhase` Kubernetes event for each phase change. It emits a Warning event for an invalid configuration and for an active bypass that it observes.

| Metric | Description |
| --- | --- |
| `rollout_operator_phased_deployment_phase{deployment,phase}` | 1 for the current phase of each Deployment. |
| `rollout_operator_phased_deployment_bypass_active{deployment}` | 1 when new revisions of the Deployment can bypass predecessor readiness. |
| `rollout_operator_phased_deployment_transitions_total{phase}` | The observed phase transitions. |

The phases are `waiting`, `invalid`, `health-blocked`, `released`, `bypassed`, `paused`, `rolling`, and `ready`.

The controller removes duplicate observations in memory. After a restart, the controller can emit an event or increment a counter again. The controller removes the metrics of a Deployment after a deletion or an opt-out. The metrics do not count a bypass that starts and expires between two observations of the controller.

### Deployment health checks

To enable health checks for phased Deployments, do these steps:

1. Set `_config.rollout_phased_deployments_enabled: true` and `_config.rollout_health_check_enabled: true`.
2. Set `grafana.com/rollout-health-check: <policy-name>` on each zone. The policy must be in the namespace of the Deployment. Its selector must match the labels of the Deployment.

The binding describes the health of its own zone. The controller evaluates the binding before it releases the direct successor of the zone. To gate A → B → C on health, bind A and B. A binding on B only evaluates B before C. It does not apply a health policy to A.

This rule is different from StatefulSets. For a StatefulSet, the binding of the successor evaluates the predecessor.

#### Baseline capture

Admission holds each health-bound zone paused before it starts, including zone A. After the predecessor of the zone qualifies, the controller does these steps:

1. It takes a snapshot of the old Ready pods of the zone.
2. It stores the baseline on the Deployment of the zone.
3. It releases the pause.

The controller verifies pod ownership through ReplicaSets and Deployment UIDs, not only through matching labels. Active populations exclude retained Failed and Succeeded pods. Active old pods and terminating pods still block a comparison.

A manual pause delays the capture until you remove the pause. Baselines persist across operator restarts. The controller rejects copied history on a recreated workload.

Admission protects the baseline from ordinary edits. Admission removes the baseline for a new rollout identity or an opt-out. A correction of a policy binding keeps valid history.

#### Comparison

After A finishes, B compares the current pod population of A with the old pod population of A. The old population uses the captured timestamp of A. After B finishes, C compares only B with the history of B. The controller captured that history immediately before B started.

Old and new Deployment pods have different names. The saved record keeps the historical names, also after Kubernetes removes their ReplicaSet.

#### Failures and binding errors

- A failed check keeps the successor paused. The controller schedules retries at the policy deadlines of the shared engine. The retry delay is never longer than the normal reconciliation interval.
- A missing, invalid, or mismatched explicit binding pauses the successor. The successor continues automatically after you correct the problem.
- A bound zone also pauses if the operator runs without its health engine.
- An unbound zone needs no policy CRD and no Prometheus.

#### Policies with all checks disabled

If each check in a valid matching policy has `disabled: true`, the successor can continue without historical data. This rule also applies when the history is missing or invalid, or when the population size changed. Predecessor readiness and ordering still apply.

- A policy with one or more enabled checks needs valid history.
- A missing, invalid, or mismatched policy never qualifies for this exception.
- The shared engine decides if a comparison is necessary.
- The controller validates a decision for a disabled policy again before it releases the successor.

#### Fresh reads

Before the controller accepts query results, it reads the target, the predecessor, and the current pod populations again. If one of them changed, the controller discards the result and clears the cached progress. These reads make the window for stale input smaller. They are not an atomic transaction across Kubernetes objects or policy updates.

These values isolate the evaluation state: the workload UID, the revision, the successor identity, the baseline, and the current pod population. The controller forgets the state after one of these events:

- Completion.
- A bypass.
- Removal of the binding.
- An opt-out.
- A deletion.
- A replacement of the identity.

The durable baseline records stay available for successors. A new identity replaces them, or an opt-out removes them.

#### First deployment

For a real first deployment, admission records a trusted creation marker. The controller allows successors when the new zone is Ready and Available and its explicit binding is valid. It does not query historical metrics and does not need a bypass. Admission removes the marker for a new rollout identity.

These conditions do not qualify as a first deployment:

- An empty pod list.
- A scale to zero.
- Missing annotations.
- The first opt-in of an existing object.

When an object opts in, admission discards a copied marker on it. Only an object that is already opted in, with a matching protected gate, keeps its marker. A recreated workload gets a new workload UID and a new initial rollout. It never inherits the history or the approval of the old object.

#### Limits

Later historical comparisons need a nonempty old population. They also need the same population size after the rollout. A scale change together with an upgrade can block the comparison. Do scaling as a separate step.

The controller never creates missing history. It never uses the samples of a different zone. A rollout that already started cannot get a trustworthy baseline later. Bypass is an explicit escape. It does not create history for later successors.

The last zone has no successor to hold. Thus this feature does not supply a health barrier after the last zone. It also does not monitor health continuously.

### Rollback recovery from Git

The operator never selects an older version and never changes `spec.template`. To roll back, do these steps:

1. Restore the full previous pod template in the desired configuration.
2. Set a new shared `grafana.com/rollout-revision` on all participating zones.
3. Revert the pending templates in the later zones and in the unhealthy first zone.

#### Recovery checkpoint

Each health-bound Deployment has one `grafana.com/rollout-recovery-checkpoint` annotation. The controller owns this annotation.

- Admission records the fingerprint of the previous pod template, the workload UID, and the upgrade identity.
- Immediately before the zone starts, the controller adds the pod identities and the timestamp of the zone before the upgrade.
- A later zone that did not start has a template checkpoint but no historical timestamp.

The checkpoint is separate from the active rollout baseline.

When a new desired identity returns to the exact template of the checkpoint, admission keeps the checkpoint. Admission also sets a protected `grafana.com/rollout-recovery-gate` for the new identity. Other template changes follow the normal rollout rules.

Incoming user annotations cannot forge a recovery. They cannot copy the history of a different Deployment. Recreation and opt-out discard these records.

#### Recovery behavior

A recognized rollback can restore the requested previous version, also while the pods of the current version are NotReady or terminating. It uses the baseline of the saved previous version. It does not need a new baseline from broken pods.

Manual pauses and predecessor ordering stay in force. When the restored zone becomes Ready and Available, its successors evaluate the recovery against its preserved history. A failed recovery health check holds the successors. It does not reverse or block the restoration that you requested in Git.

A later zone that never started can complete without a restart of its pods, if it still has the exact requested previous pods. The controller records this unchanged population. It validates the policy binding and does not create an upgrade comparison. A changed population does not qualify for this exception.

A recognized recovery can have no usable recorded history after its pods changed. In this case, the restoration still occurs. However, enabled checks cannot approve its successors without comparison data.

#### Checkpoint size and retention

- Each Deployment has one record for the previous version. The size of the record is proportional to the pod population.
- A normal later upgrade replaces the record. It does not add to a release history.
- A waiting or incomplete zone keeps its previous checkpoint through a new request that supersedes it.
- A checkpoint records the previous configured version and its observations. It does not certify health permanently.
- When you delete the object, Kubernetes removes its current annotations. The revision retention and backup retention of Kubernetes and etcd still apply.

The checkpoint stores only pod identities and timestamps, not metric values. Prometheus retention is independent. Expired historical samples do not prevent a recognized restoration. The evaluation that follows uses the `onNoData` and `onError` actions of the policy. The operator never creates a pass result.

Checkpoints exist only for transitions that this feature recorded. The operator does not recognize older versions without a protected checkpoint as recovery targets.
