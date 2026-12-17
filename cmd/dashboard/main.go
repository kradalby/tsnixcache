// Copyright (c) 2026 Kristoffer Dalby
// SPDX-License-Identifier: EUPL-1.2

package main

import (
	"flag"
	"io"
	"log/slog"
	"os"

	"github.com/kradalby/tsnixcache/grafana"
)

func main() {
	alerts := flag.String("alerts", "", "print the Prometheus alert rules for this scrape job instead of the dashboard")

	flag.Parse()

	run := grafana.Run
	if *alerts != "" {
		run = func(w io.Writer) error { return grafana.RunAlerts(w, *alerts) }
	}

	err := run(os.Stdout)
	if err != nil {
		slog.Error("generate dashboard", "err", err)
		os.Exit(1)
	}
}
