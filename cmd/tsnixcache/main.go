// Copyright (c) 2026 Kristoffer Dalby
// SPDX-License-Identifier: EUPL-1.2

package main

import (
	"os"

	"github.com/kradalby/tsnixcache/cli"
)

func main() {
	os.Exit(cli.Main(os.Args[1:]))
}
