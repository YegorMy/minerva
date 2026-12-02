package model

import (
	"fmt"
	"sort"
)

// Boundaries cover every possible event ID. Imported IDs are evt_ followed by
// a hex digest. IDs outside that namespace fall into the adjacent edge ranges.
var manifestStarts = func() [4096]string {
	var starts [4096]string
	for i := 1; i < len(starts); i++ {
		starts[i] = fmt.Sprintf("evt_%03x", i)
	}
	return starts
}()

func ManifestBucketFor(eventID string) int {
	return sort.Search(len(manifestStarts), func(i int) bool { return manifestStarts[i] > eventID }) - 1
}

func ManifestBucketBounds(i int) (lower, upper string) {
	if i+1 < len(manifestStarts) {
		upper = manifestStarts[i+1]
	}
	return manifestStarts[i], upper
}

type ManifestBucket struct {
	Bucket int    `json:"bucket"`
	Docs   int64  `json:"docs"`
	SHA256 string `json:"sha256"`
}
