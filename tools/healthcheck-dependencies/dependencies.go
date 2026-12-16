//go:build healthcheck_dependencies

// Package dependencies retains the packages needed by the upcoming health-check
// engine so its vendoring can be reviewed separately. go mod vendor includes
// imports behind this build tag; normal builds do not compile this package.
// Remove this file once the engine imports these packages directly.
package dependencies

import (
	_ "github.com/prometheus/client_golang/api/prometheus/v1"
	_ "k8s.io/client-go/tools/record"
)
