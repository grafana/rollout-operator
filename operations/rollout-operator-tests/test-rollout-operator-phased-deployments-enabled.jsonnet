local base = import 'test-rollout-operator-enabled-default.jsonnet';
local manifests = base { _config+:: { rollout_phased_deployments_enabled: true } };
local both = manifests { _config+:: { rollout_health_check_enabled: true } };
assert base.rollout_phased_deployment_webhook == null;
assert manifests.rollout_health_check_custom_resource == null;
local webhook = manifests.rollout_phased_deployment_webhook.webhooks[0];
assert webhook.failurePolicy == 'Fail';
assert webhook.sideEffects == 'None';
assert webhook.rules[0].operations == ['CREATE', 'UPDATE'];
assert webhook.rules[0].apiGroups == ['apps'];
assert webhook.rules[0].resources == ['deployments'];
assert webhook.clientConfig.service.path == '/admission/phased-deployment';
assert webhook.namespaceSelector.matchLabels['kubernetes.io/metadata.name'] == 'default';
assert webhook.objectSelector.matchLabels['grafana.com/rollout-phased'] == 'true';
assert manifests.rollout_operator_args['phased-deployments.enabled'] == true;
assert std.length(std.filter(function(rule) std.member(rule.resources, 'deployments') && rule.verbs == ['get', 'list', 'watch', 'patch'], manifests.rollout_operator_role.rules)) == 1;
assert std.length(std.filter(function(rule) std.member(rule.resources, 'events') && rule.verbs == ['create', 'patch'], both.rollout_operator_role.rules)) == 1;
assert std.length(std.filter(function(rule) std.member(rule.resources, 'replicasets') && rule.verbs == ['get', 'list'], manifests.rollout_operator_role.rules)) == 1;
manifests
