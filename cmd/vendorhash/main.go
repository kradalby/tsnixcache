// Copyright (c) 2026 Kristoffer Dalby
// SPDX-License-Identifier: EUPL-1.2

package main

import (
	"os"

	"github.com/kradalby/tsnixcache/flakehash"
)

func main() { os.Exit(flakehash.Main(os.Args[1:])) }
