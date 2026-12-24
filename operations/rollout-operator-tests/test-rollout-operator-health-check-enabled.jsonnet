local manifests = (import 'test-rollout-operator-enabled-default.jsonnet') {
  _config+:: { rollout_health_check_enabled: true },
};
assert manifests.rollout_health_check_custom_resource.spec.scope == 'Namespaced';
local webhook = manifests.rollout_health_check_validation_webhook.webhooks[0];
assert webhook.failurePolicy == 'Fail';
assert webhook.rules[0].operations == ['CREATE', 'UPDATE'];
assert webhook.rules[0].resources == ['rollouthealthchecks'];
assert webhook.clientConfig.service.path == '/admission/rollout-health-check-validation';
assert webhook.namespaceSelector.matchLabels['kubernetes.io/metadata.name'] == 'default';
manifests
