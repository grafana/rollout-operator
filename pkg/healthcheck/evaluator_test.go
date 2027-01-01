package healthcheck

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/go-kit/log"
	v1 "github.com/prometheus/client_golang/api/prometheus/v1"
	"github.com/prometheus/common/model"
	"github.com/stretchr/testify/require"
)

type fakeQuerier struct {
	mu       sync.Mutex
	calls    []string
	sequence []func() (model.Value, error)
	seqIdx   int
}

func (f *fakeQuerier) Query(_ context.Context, query string, _ time.Time) (model.Value, v1.Warnings, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, query)
	if f.seqIdx >= len(f.sequence) {
		return &model.Scalar{Value: 0}, nil, nil
	}
	fn := f.sequence[f.seqIdx]
	f.seqIdx++
	val, err := fn()
	return val, nil, err
}

func scalar(v float64) model.Value {
	return &model.Scalar{Value: model.SampleValue(v), Timestamp: model.Now()}
}

func testCheck() Check {
	return Check{
		Name:              "errors",
		CurrentRange:      time.Minute,
		BaselineRange:     2 * time.Minute,
		Timeout:           time.Second,
		Interval:          time.Millisecond,
		RequiredSuccesses: 1,
		OnError:           ResultPolicy{Action: ActionPause},
		OnNoData:          ResultPolicy{Action: ActionPause},
		Query:             `scalar(sum(rate(errors{${targetMatchers}}[${range}])))`,
		SuccessQuery:      `(${current} < bool 1) or (${current} < bool (2 * ${baseline}))`,
	}
}

func TestEvaluatorNonPassingResults(t *testing.T) {
	for _, tc := range []struct {
		name      string
		responses []func() (model.Value, error)
		disabled  bool
		want      EvaluationResult
	}{
		{"failed measurement", sequence(5, 0.1, 0), false, ResultFail},
		{"no data", []func() (model.Value, error){func() (model.Value, error) { return model.Vector{}, nil }}, false, ResultNoData},
		{"query error", []func() (model.Value, error){func() (model.Value, error) { return nil, errors.New("boom") }}, false, ResultError},
		{"disabled", nil, true, ResultSkipped},
	} {
		t.Run(tc.name, func(t *testing.T) {
			check := testCheck()
			check.Disabled = tc.disabled
			g, q, cfg, req := engineFixture(t, check)
			q.sequence = tc.responses
			var logs bytes.Buffer
			g.evaluator.logger = log.NewLogfmtLogger(&logs)
			resp := g.evaluator.Evaluate(context.Background(), EvaluateRequest{
				Config: cfg, Namespace: req.Namespace, RolloutGroup: req.RolloutGroup,
				CandidatePods: TargetPods{Names: []string{"candidate"}}, StablePods: TargetPods{Names: []string{"stable"}},
				BaselineTime: req.BaselineTime, Now: req.Now,
			})
			require.Equal(t, tc.want, resp.Checks[0].Result)
			if tc.disabled {
				require.Empty(t, q.calls)
			}
			if tc.want == ResultError {
				require.Contains(t, logs.String(), "msg=\"prometheus query failed\"")
				require.Contains(t, logs.String(), "query_type=current")
				require.Contains(t, logs.String(), "err=boom")
				require.NotContains(t, logs.String(), check.Query)
			}
		})
	}
}

func TestFormatDurationWritesPromQLUnits(t *testing.T) {
	for d, want := range map[time.Duration]string{
		2 * time.Hour:           "2h",
		90 * time.Minute:        "90m",
		3723 * time.Second:      "3723s",
		1500 * time.Millisecond: "1500ms",
		time.Millisecond:        "1ms",
	} {
		require.Equal(t, want, formatDuration(d), d.String())
	}
}
