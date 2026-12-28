local manifests = (import 'test-rollout-operator-enabled-default.jsonnet') {
  _config+:: { rollout_health_check_enabled: true },
};
assert manifests.rollout_health_check_custom_resource.spec.scope == 'Namespaced';
assert manifests.rollout_operator_args['health-check.enabled'] == true;
assert std.length(std.filter(function(rule) std.member(rule.resources, 'rollouthealthchecks') && rule.verbs == ['get', 'list', 'watch'], manifests.rollout_operator_role.rules)) == 1;
assert std.length(std.filter(function(rule) std.member(rule.resources, 'events') && rule.verbs == ['create', 'patch'], manifests.rollout_operator_role.rules)) == 1;
manifests
