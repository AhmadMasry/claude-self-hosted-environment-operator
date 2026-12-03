/*
Copyright 2026 Ahmad Masry.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// Package metricstest reads operator metrics for tests. Only test files import
// it, so the manager binary does not link it.
package metricstest

import (
	"maps"

	dto "github.com/prometheus/client_model/go"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
)

// RunnersTotal reads one claude_operator_runners_total series from the
// controller-runtime registry; an absent series reads 0.
func RunnersTotal(namespace, environment, outcome string) float64 {
	if m := series("claude_operator_runners_total", map[string]string{"namespace": namespace, "environment": environment, "outcome": outcome}); m != nil {
		return m.GetCounter().GetValue()
	}
	return 0
}

// SpawnCount reads how many spawn durations claude_operator_runner_spawn_duration_seconds
// holds for one environment; an absent series reads 0.
func SpawnCount(namespace, environment string) uint64 {
	return spawnSeries(namespace, environment).GetSampleCount()
}

// SpawnSum reads the sum, in seconds, of the spawn durations
// claude_operator_runner_spawn_duration_seconds holds for one environment; an
// absent series reads 0.
func SpawnSum(namespace, environment string) float64 {
	return spawnSeries(namespace, environment).GetSampleSum()
}

// spawnSeries returns the spawn histogram of one environment, or nil, whose
// getters read 0.
func spawnSeries(namespace, environment string) *dto.Histogram {
	return series("claude_operator_runner_spawn_duration_seconds", map[string]string{"namespace": namespace, "environment": environment}).GetHistogram()
}

// series returns the metric of family name whose labels are labels, or nil.
func series(name string, labels map[string]string) *dto.Metric {
	families, err := ctrlmetrics.Registry.Gather()
	if err != nil {
		panic(err)
	}
	for _, f := range families {
		if f.GetName() != name {
			continue
		}
		for _, m := range f.GetMetric() {
			got := map[string]string{}
			for _, l := range m.GetLabel() {
				got[l.GetName()] = l.GetValue()
			}
			if maps.Equal(got, labels) {
				return m
			}
		}
	}
	return nil
}
