local manifests = (import 'test-rollout-operator-enabled-default.jsonnet') {
  _config+:: { rollout_health_check_enabled: true },
};
assert manifests.rollout_health_check_custom_resource.spec.scope == 'Namespaced';
assert !std.objectHas(manifests, 'rollout_health_check_validation_webhook');
local standalone = manifests { _config+:: { rollout_operator_webhooks_enabled: false } };
assert standalone.rollout_operator_service == null;
assert standalone.rollout_health_check_custom_resource.spec.scope == 'Namespaced';
manifests
