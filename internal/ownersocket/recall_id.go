package ownersocket

import "context"

const RecallHeader = "Minerva-Recall-ID"

type recallKey struct{}

func WithRecallID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, recallKey{}, id)
}

// Only opaque 16-byte lowercase hex IDs can reach the owner log.
func ValidRecallID(id string) string {
	if len(id) != 32 {
		return ""
	}
	for _, c := range id {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return ""
		}
	}
	return id
}
