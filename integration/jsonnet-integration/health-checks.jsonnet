local rollout_operator = import 'rollout-operator/rollout-operator.libsonnet';

rollout_operator {
  _config+:: {
    namespace: 'default',
    rollout_operator_webhooks_enabled: true,
    rollout_health_check_enabled: true,
  },
}
