//go:build cgo

package main

import (
	"swiftdispatch/internal/geo"
	"swiftdispatch/internal/h3index"
)

func h3Indexer() geo.Indexer { return h3index.New() }
