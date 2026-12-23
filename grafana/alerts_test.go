// Copyright (c) 2026 Kristoffer Dalby
// SPDX-License-Identifier: EUPL-1.2

package grafana

import (
	"testing"

	"github.com/kradalby/kra/promrules"
)

func TestAlertsQueryExportedMetrics(t *testing.T) {
	declared := promrules.Declared(t, repoRoot, "tsnixcache_", "../grafana")
	declared["process_start_time_seconds"] = true // client_golang's process collector

	promrules.Check(t, declared, alertRules)
}

func TestAlertsWatchChartedMetrics(t *testing.T) {
	var exprs []string

	for _, p := range dashboardPanels(t) {
		for _, target := range p.Targets {
			exprs = append(exprs, target.Expr)
		}
	}

	// Rose's restart arm reads the process start time, which no panel needs.
	exprs = append(exprs, "process_start_time_seconds")

	promrules.Charted(t, exprs, alertRules)
}
