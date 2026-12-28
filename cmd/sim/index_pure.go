//go:build !cgo

package main

import (
	"log"
	"swiftdispatch/internal/geo"
)

func h3Indexer() geo.Indexer {
	log.Fatal("H3 requires cgo. Run the offline simulator with -index hexgrid.")
	return nil
}
