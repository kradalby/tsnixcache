// Copyright (c) 2026 Kristoffer Dalby
// SPDX-License-Identifier: EUPL-1.2

package grafana

import (
	"io"
	"time"

	"github.com/kradalby/kra/promrules"
)

const job = promrules.Job

var (
	diskUsed  = `tsnixcache_store_disk_used_bytes{` + job + `}`
	diskTotal = `tsnixcache_store_disk_total_bytes{` + job + `}`
	gcErrors  = `tsnixcache_gc_errors_total{` + job + `}`
)

// diskFullPct sits above every --gc-rule high-water mark: past it, GC is
// losing and builds fail once the store fills.
const diskFullPct = "97"

var alertRules = []promrules.Rule{
	{
		Alert: "TsnixcacheDiskFull",
		// The live store gauges the disk tile charts, not the GC's own
		// last-check gauge, so the alert and the tile cannot disagree.
		Expr:   diskUsed + ` / ` + diskTotal + ` * 100 > ` + diskFullPct,
		For:    "1h",
		Labels: promrules.Severity("critical"),
		Annotations: promrules.About("tsnixcache store disk {{ $value | humanize }}% full",
			"GC is not keeping up (or is broken) on {{ $labels.instance }}; builds will start failing when the store fills."),
	},
	{
		Alert:  "TsnixcacheGCErrors",
		Expr:   promrules.Rose(gcErrors, time.Hour),
		Labels: promrules.Severity("warning"),
		Annotations: promrules.About("tsnixcache GC reporting errors",
			"Garbage collection on the nix cache is failing; disk-full follows if this persists."),
	},
}

// RunAlerts writes the Prometheus rules for the fleet's scrape job.
func RunAlerts(out io.Writer, scrapeJob string) error {
	return promrules.Write(out, promrules.Bind("tsnixcache", scrapeJob, alertRules))
}
