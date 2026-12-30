local base = import 'rollout-operator/rollout-operator.libsonnet';
base {
  _config+:: {
    namespace: 'default',
    rollout_phased_deployments_enabled: true,
    rollout_health_check_enabled: true,
  },
}
