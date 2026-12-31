local rollout_operator = import 'rollout-operator/rollout-operator.libsonnet';

local manifests = rollout_operator {
  _config+:: {
    namespace: 'default',
  },
};

assert manifests.rollout_health_check_custom_resource == null;
assert !std.objectHas(manifests, 'rollout_health_check_validation_webhook');
assert !std.objectHas(manifests.rollout_operator_args, 'leader-election.enabled');
assert !std.objectHas(manifests.rollout_operator_container, 'env');
manifests
